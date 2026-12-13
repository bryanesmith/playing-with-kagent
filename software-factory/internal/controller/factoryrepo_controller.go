package controller

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	factoryv1alpha1 "github.com/bryanesmith/playing-with-kagent/software-factory/api/v1alpha1"
	"github.com/bryanesmith/playing-with-kagent/software-factory/internal/githubapp"
)

// NeedsHumanLabel is the issue label the factory adds when it needs a person.
const NeedsHumanLabel = "needs-human"

// RepoLabel is the FactoryRun label that names its FactoryRepo.
const RepoLabel = "factory.bryanesmith.github.io/repo"

// FactoryRepoReconciler checks each FactoryRepo's GitHub setup every
// PollInterval, reports it in the Ready condition, polls the repo's labeled
// issues and creates a FactoryRun for each new one.
type FactoryRepoReconciler struct {
	client.Client
	Scheme       *runtime.Scheme
	Recorder     events.EventRecorder
	GitHub       githubapp.Client
	PollInterval time.Duration

	mu          sync.Mutex
	polls       map[types.NamespacedName]lastPoll
	tokenExpiry map[types.NamespacedName]time.Time // when each repo's git token expires
}

// lastPoll is a repo's last issue list, kept in memory. After a restart the
// first poll fetches the full list.
type lastPoll struct {
	label  string // the label the list is for
	etag   string
	issues []githubapp.Issue
}

// Only what the code uses. finalizers: setting blockOwnerDeletion on a run's
// owner reference needs update on the owner's finalizers.
// +kubebuilder:rbac:groups=factory.bryanesmith.github.io,resources=factoryrepos,verbs=get;list;watch,namespace=kagent
// +kubebuilder:rbac:groups=factory.bryanesmith.github.io,resources=factoryrepos/status,verbs=update,namespace=kagent
// +kubebuilder:rbac:groups=factory.bryanesmith.github.io,resources=factoryrepos/finalizers,verbs=update,namespace=kagent
// +kubebuilder:rbac:groups=factory.bryanesmith.github.io,resources=factoryruns,verbs=get;list;watch;create,namespace=kagent
// +kubebuilder:rbac:groups=factory.bryanesmith.github.io,resources=factoryruns/status,verbs=update,namespace=kagent
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch,namespace=kagent

// Reconcile runs the setup checks, keeps the repo's kagent resources and git
// token current, polls labeled issues, creates runs for new ones, and updates
// the status.
func (r *FactoryRepoReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var repo factoryv1alpha1.FactoryRepo
	if err := r.Get(ctx, req.NamespacedName, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			r.forgetPoll(req.NamespacedName)
			r.forgetToken(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := repo.Status.DeepCopy()

	var issues []githubapp.Issue
	polled := false
	ready := r.checkSetup(ctx, &repo.Spec)
	if ready.Status == metav1.ConditionTrue {
		if err := r.syncKagent(ctx, &repo); err != nil {
			ready = notReadyFromError(err)
		}
	}
	if ready.Status == metav1.ConditionTrue {
		var err error
		issues, err = r.poll(ctx, req.NamespacedName, &repo.Spec)
		if err != nil {
			ready = notReadyFromError(err)
		} else {
			polled = true
			now := metav1.Now()
			repo.Status.LastPollTime = &now
			log.V(1).Info("Polled", "issues", len(issues))
		}
	}
	active, err := r.syncRuns(ctx, &repo, issues, polled)
	if err != nil {
		return ctrl.Result{}, err
	}
	repo.Status.ActiveRuns = active
	ready.ObservedGeneration = repo.Generation
	readyChanged := meta.SetStatusCondition(&repo.Status.Conditions, ready)
	if !equality.Semantic.DeepEqual(before, &repo.Status) {
		if err := r.Status().Update(ctx, &repo); err != nil {
			return ctrl.Result{}, err
		}
	}
	if readyChanged {
		log.Info("Ready changed", "status", ready.Status, "reason", ready.Reason, "message", ready.Message)
		eventType := corev1.EventTypeNormal
		if ready.Status != metav1.ConditionTrue {
			eventType = corev1.EventTypeWarning
		}
		r.Recorder.Eventf(&repo, nil, eventType, ready.Reason, "CheckSetup", "%s", ready.Message)
	}
	return ctrl.Result{RequeueAfter: r.PollInterval}, nil
}

// checkSetup returns the Ready condition: True, or False with the first
// problem found.
func (r *FactoryRepoReconciler) checkSetup(ctx context.Context, spec *factoryv1alpha1.FactoryRepoSpec) metav1.Condition {
	installed, err := r.GitHub.Installed(ctx, spec.Repo)
	if err != nil {
		return notReadyFromError(err)
	}
	if !installed {
		return notReady(factoryv1alpha1.ReasonAppNotInstalled, "The GitHub App is not installed on %s", spec.Repo)
	}

	ok, err := r.GitHub.BranchExists(ctx, spec.Repo, spec.BaseBranch)
	if err != nil {
		return notReadyFromError(err)
	}
	if !ok {
		return notReady(factoryv1alpha1.ReasonBaseBranchNotFound, "Branch %q not found", spec.BaseBranch)
	}

	for _, label := range []string{spec.Label, NeedsHumanLabel} {
		ok, err := r.GitHub.LabelExists(ctx, spec.Repo, label)
		if err != nil {
			return notReadyFromError(err)
		}
		if !ok {
			return notReady(factoryv1alpha1.ReasonLabelMissing, "Label %q not found", label)
		}
	}

	settings, err := r.GitHub.Repository(ctx, spec.Repo)
	if err != nil {
		return notReadyFromError(err)
	}
	if settings.AllowAutoMerge {
		approvals, err := r.GitHub.RequiredApprovals(ctx, spec.Repo, spec.BaseBranch)
		if err != nil {
			return notReadyFromError(err)
		}
		if approvals < 1 {
			return notReady(factoryv1alpha1.ReasonApprovalNotRequired,
				"Auto-merge is allowed, but no rule on %q requires an approval", spec.BaseBranch)
		}
	}

	return metav1.Condition{Type: factoryv1alpha1.ConditionReady, Status: metav1.ConditionTrue,
		Reason: factoryv1alpha1.ReasonSetUp, Message: "The repo is set up"}
}

// poll returns the repo's open issues with its label. It sends the last
// ETag, so an unchanged list costs no rate limit and reuses the last result.
func (r *FactoryRepoReconciler) poll(ctx context.Context, key types.NamespacedName,
	spec *factoryv1alpha1.FactoryRepoSpec) ([]githubapp.Issue, error) {
	r.mu.Lock()
	last, ok := r.polls[key]
	r.mu.Unlock()
	if !ok || last.label != spec.Label {
		last = lastPoll{label: spec.Label}
	}

	issues, etag, err := r.GitHub.ListLabeledIssues(ctx, spec.Repo, spec.Label, last.etag)
	if errors.Is(err, githubapp.ErrNotModified) {
		return last.issues, nil
	}
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	if r.polls == nil {
		r.polls = map[types.NamespacedName]lastPoll{}
	}
	r.polls[key] = lastPoll{label: spec.Label, etag: etag, issues: issues}
	r.mu.Unlock()
	return issues, nil
}

// syncRuns matches the repo's runs to its labeled issues, and returns how many
// runs hold a slot. If polled is false, issues is unknown, so it only counts.
//   - An issue without a run gets a new Pending run.
//   - A run whose issue is no longer labeled (or is closed) is cancelled,
//     except in InReview: the pull request decides those.
//   - A run cancelled that way restarts when its issue is labeled again. A run
//     cancelled for another reason (its pull request was closed) counts as
//     cancelled that way once its issue loses the label, so removing and
//     re-adding the label always starts over.
func (r *FactoryRepoReconciler) syncRuns(ctx context.Context, repo *factoryv1alpha1.FactoryRepo,
	issues []githubapp.Issue, polled bool) (int32, error) {
	log := logf.FromContext(ctx)

	var runs factoryv1alpha1.FactoryRunList
	if err := r.List(ctx, &runs, client.InNamespace(repo.Namespace),
		client.MatchingLabels{RepoLabel: repo.Name}); err != nil {
		return 0, fmt.Errorf("list runs: %w", err)
	}

	labeled := map[int32]bool{}
	for _, issue := range issues {
		if issue.Number >= 1 && issue.Number <= math.MaxInt32 {
			labeled[int32(issue.Number)] = true
		}
	}

	hasRun := map[int32]bool{}
	var active int32
	for i := range runs.Items {
		run := &runs.Items[i]
		hasRun[run.Spec.Issue] = true
		var err error
		switch {
		case run.Status.Phase == "":
			err = r.setPending(ctx, run)
		case polled && !labeled[run.Spec.Issue] && cancellable(run.Status.Phase):
			if err = r.cancel(ctx, run); err == nil {
				log.Info("Cancelled run", "run", run.Name, "issue", run.Spec.Issue)
				r.Recorder.Eventf(run, repo, corev1.EventTypeNormal, factoryv1alpha1.ReasonNotLabeled, "Cancel",
					"Cancelled: issue #%d is closed or no longer labeled", run.Spec.Issue)
			}
		case polled && !labeled[run.Spec.Issue] && run.Status.Phase == factoryv1alpha1.PhaseCancelled &&
			!cancelledUnlabeled(run):
			if err = r.cancel(ctx, run); err == nil {
				log.Info("Run's issue lost the label; it restarts when labeled again", "run", run.Name)
			}
		case polled && labeled[run.Spec.Issue] && cancelledUnlabeled(run):
			if err = r.setPending(ctx, run); err == nil {
				log.Info("Restarted run", "run", run.Name, "issue", run.Spec.Issue)
				r.Recorder.Eventf(run, repo, corev1.EventTypeNormal, "Restarted", "Restart",
					"Restarted: issue #%d is labeled again", run.Spec.Issue)
			}
		}
		if err != nil {
			return 0, err
		}
		if holdsSlot(run.Status.Phase) {
			active++
		}
	}

	for number := range labeled {
		if hasRun[number] {
			continue
		}
		run := &factoryv1alpha1.FactoryRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("%s-%d", repo.Name, number),
				Namespace: repo.Namespace,
				Labels:    map[string]string{RepoLabel: repo.Name},
			},
			Spec: factoryv1alpha1.FactoryRunSpec{RepoRef: repo.Name, Issue: number},
		}
		if err := controllerutil.SetControllerReference(repo, run, r.Scheme); err != nil {
			return 0, err
		}
		if err := r.Create(ctx, run); err != nil {
			if apierrors.IsAlreadyExists(err) {
				continue // the cache hadn't seen it yet
			}
			return 0, fmt.Errorf("create run for issue #%d: %w", number, err)
		}
		if err := r.setPending(ctx, run); err != nil {
			return 0, err
		}
		log.Info("Created run", "run", run.Name, "issue", number)
		r.Recorder.Eventf(repo, run, corev1.EventTypeNormal, "RunCreated", "CreateRun",
			"Created run %s for issue #%d", run.Name, number)
	}
	return active, nil
}

// setPending starts a run over: its status becomes just phase Pending.
// Status can't be set on create.
func (r *FactoryRepoReconciler) setPending(ctx context.Context, run *factoryv1alpha1.FactoryRun) error {
	run.Status = factoryv1alpha1.FactoryRunStatus{Phase: factoryv1alpha1.PhasePending}
	if err := r.Status().Update(ctx, run); err != nil {
		return fmt.Errorf("set run %s Pending: %w", run.Name, err)
	}
	return nil
}

// cancel moves a run to Cancelled because its issue lost the label or closed.
func (r *FactoryRepoReconciler) cancel(ctx context.Context, run *factoryv1alpha1.FactoryRun) error {
	run.Status.Phase = factoryv1alpha1.PhaseCancelled
	// Only the cancel reason should show; a question or an earlier result no
	// longer applies.
	meta.RemoveStatusCondition(&run.Status.Conditions, factoryv1alpha1.ConditionNeedsHuman)
	meta.RemoveStatusCondition(&run.Status.Conditions, factoryv1alpha1.ConditionAgentDone)
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type: factoryv1alpha1.ConditionCancelled, Status: metav1.ConditionTrue,
		Reason:  factoryv1alpha1.ReasonNotLabeled,
		Message: fmt.Sprintf("Issue #%d is closed or no longer labeled", run.Spec.Issue),
	})
	if err := r.Status().Update(ctx, run); err != nil {
		return fmt.Errorf("cancel run %s: %w", run.Name, err)
	}
	return nil
}

// cancellable reports whether losing the label cancels a run in this phase.
func cancellable(phase factoryv1alpha1.Phase) bool {
	switch phase {
	case factoryv1alpha1.PhasePending, factoryv1alpha1.PhaseCoding,
		factoryv1alpha1.PhaseAwaitingCI, factoryv1alpha1.PhaseNeedsHuman:
		return true
	}
	return false
}

// cancelledUnlabeled reports whether a run was cancelled because its issue
// lost the label. Only those restart when it's labeled again; a run cancelled
// for another reason (e.g. its pull request was closed) stays cancelled while
// its issue keeps the label.
func cancelledUnlabeled(run *factoryv1alpha1.FactoryRun) bool {
	c := meta.FindStatusCondition(run.Status.Conditions, factoryv1alpha1.ConditionCancelled)
	return run.Status.Phase == factoryv1alpha1.PhaseCancelled && c != nil &&
		c.Reason == factoryv1alpha1.ReasonNotLabeled
}

// holdsSlot reports whether a run in this phase counts toward
// maxConcurrentRuns: the agent or CI is working on it.
func holdsSlot(phase factoryv1alpha1.Phase) bool {
	return phase == factoryv1alpha1.PhaseCoding || phase == factoryv1alpha1.PhaseAwaitingCI
}

func (r *FactoryRepoReconciler) forgetPoll(key types.NamespacedName) {
	r.mu.Lock()
	delete(r.polls, key)
	r.mu.Unlock()
}

func notReady(reason, format string, args ...any) metav1.Condition {
	return metav1.Condition{Type: factoryv1alpha1.ConditionReady, Status: metav1.ConditionFalse,
		Reason: reason, Message: fmt.Sprintf(format, args...)}
}

// notReadyFromError turns a GitHub or kagent error into a Ready=False condition.
func notReadyFromError(err error) metav1.Condition {
	if errors.Is(err, errKagent) {
		return notReady(factoryv1alpha1.ReasonKagentSetupFailed, "%v", err)
	}
	if errors.Is(err, githubapp.ErrAuth) {
		return notReady(factoryv1alpha1.ReasonAuthFailed, "%v", err)
	}
	return notReady(factoryv1alpha1.ReasonGitHubUnavailable, "%v", err)
}

// SetupWithManager sets up the controller with the Manager. A reconcile
// runs on spec changes, on the PollInterval timer, and when one of the
// repo's runs changes phase (to keep activeRuns current). Status-only
// changes to the FactoryRepo itself don't trigger one.
func (r *FactoryRepoReconciler) SetupWithManager(mgr ctrl.Manager) error {
	phaseChanged := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldRun, okOld := e.ObjectOld.(*factoryv1alpha1.FactoryRun)
			newRun, okNew := e.ObjectNew.(*factoryv1alpha1.FactoryRun)
			return okOld && okNew && oldRun.Status.Phase != newRun.Status.Phase
		},
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&factoryv1alpha1.FactoryRepo{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&factoryv1alpha1.FactoryRun{}, builder.WithPredicates(phaseChanged)).
		Named("factoryrepo").
		Complete(r)
}
