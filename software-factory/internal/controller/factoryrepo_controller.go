package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	factoryv1alpha1 "github.com/bryanesmith/playing-with-kagent/software-factory/api/v1alpha1"
	"github.com/bryanesmith/playing-with-kagent/software-factory/internal/githubapp"
)

// NeedsHumanLabel is the issue label the factory adds when it needs a person.
const NeedsHumanLabel = "needs-human"

// FactoryRepoReconciler checks each FactoryRepo's GitHub setup every
// PollInterval, reports it in the Ready condition, and polls the repo's
// labeled issues.
type FactoryRepoReconciler struct {
	client.Client
	Scheme       *runtime.Scheme
	GitHub       githubapp.Client
	PollInterval time.Duration

	mu    sync.Mutex
	polls map[types.NamespacedName]lastPoll
}

// lastPoll is a repo's last issue list, kept in memory. After a restart the
// first poll fetches the full list.
type lastPoll struct {
	label  string // the label the list is for
	etag   string
	issues []githubapp.Issue
}

// +kubebuilder:rbac:groups=factory.bryanesmith.github.io,resources=factoryrepos,verbs=get;list;watch;create;update;patch;delete,namespace=kagent
// +kubebuilder:rbac:groups=factory.bryanesmith.github.io,resources=factoryrepos/status,verbs=get;update;patch,namespace=kagent
// +kubebuilder:rbac:groups=factory.bryanesmith.github.io,resources=factoryrepos/finalizers,verbs=update,namespace=kagent

// Reconcile runs the setup checks and updates the Ready condition.
func (r *FactoryRepoReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var repo factoryv1alpha1.FactoryRepo
	if err := r.Get(ctx, req.NamespacedName, &repo); err != nil {
		if apierrors.IsNotFound(err) {
			r.forgetPoll(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	before := repo.Status.DeepCopy()

	ready := r.checkSetup(ctx, &repo.Spec)
	if ready.Status == metav1.ConditionTrue {
		issues, err := r.poll(ctx, req.NamespacedName, &repo.Spec)
		if err != nil {
			ready = notReadyFromError(err)
		} else {
			now := metav1.Now()
			repo.Status.LastPollTime = &now
			log.V(1).Info("Polled", "issues", len(issues))
		}
	}
	ready.ObservedGeneration = repo.Generation
	readyChanged := meta.SetStatusCondition(&repo.Status.Conditions, ready)
	if !equality.Semantic.DeepEqual(before, &repo.Status) {
		if err := r.Status().Update(ctx, &repo); err != nil {
			return ctrl.Result{}, err
		}
	}
	if readyChanged {
		log.Info("Ready changed", "status", ready.Status, "reason", ready.Reason, "message", ready.Message)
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

func (r *FactoryRepoReconciler) forgetPoll(key types.NamespacedName) {
	r.mu.Lock()
	delete(r.polls, key)
	r.mu.Unlock()
}

func notReady(reason, format string, args ...any) metav1.Condition {
	return metav1.Condition{Type: factoryv1alpha1.ConditionReady, Status: metav1.ConditionFalse,
		Reason: reason, Message: fmt.Sprintf(format, args...)}
}

// notReadyFromError turns a GitHub error into a Ready=False condition.
func notReadyFromError(err error) metav1.Condition {
	if errors.Is(err, githubapp.ErrAuth) {
		return notReady(factoryv1alpha1.ReasonAuthFailed, "%v", err)
	}
	return notReady(factoryv1alpha1.ReasonGitHubUnavailable, "%v", err)
}

// SetupWithManager sets up the controller with the Manager. Status updates
// don't trigger a reconcile; spec changes and the PollInterval timer do.
func (r *FactoryRepoReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&factoryv1alpha1.FactoryRepo{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("factoryrepo").
		Complete(r)
}
