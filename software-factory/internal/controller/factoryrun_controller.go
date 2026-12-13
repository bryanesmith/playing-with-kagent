package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	factoryv1alpha1 "github.com/bryanesmith/playing-with-kagent/software-factory/api/v1alpha1"
	"github.com/bryanesmith/playing-with-kagent/software-factory/internal/agent"
	"github.com/bryanesmith/playing-with-kagent/software-factory/internal/githubapp"
)

// SessionFinalizer keeps a run until its kagent session is deleted.
const SessionFinalizer = "factory.bryanesmith.github.io/session"

// How often the controller checks on a run.
const (
	waitForSlot  = 30 * time.Second // Pending: a slot, the repo or its Agent
	waitForAgent = 20 * time.Second // Coding: the agent's reply
	waitToSend   = 10 * time.Second // Coding: the session's sandbox is starting
)

// FactoryRunReconciler moves each run through its phases: it starts an
// attempt when the repo has a free slot, sends the issue to the repo's
// Agent, and records the agent's result.
type FactoryRunReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	// APIReader reads directly from the API server. Slots are counted with
	// it, so two runs can't both see the same free slot in a stale cache.
	APIReader      client.Reader
	GitHub         githubapp.Client
	Agents         agent.Client
	AttemptTimeout time.Duration
	MaxAttempts    int32
}

// +kubebuilder:rbac:groups=factory.bryanesmith.github.io,resources=factoryruns,verbs=get;list;watch;update,namespace=kagent
// +kubebuilder:rbac:groups=factory.bryanesmith.github.io,resources=factoryruns/status,verbs=update;patch,namespace=kagent
// +kubebuilder:rbac:groups=factory.bryanesmith.github.io,resources=factoryrepos,verbs=get;list;watch,namespace=kagent
// +kubebuilder:rbac:groups=api.kagent.dev,resources=agents,verbs=get;list;watch,namespace=kagent
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch,namespace=kagent

// Reconcile acts on the run's phase. Each call does one step and saves it,
// so a crash or restart picks up where it left off.
func (r *FactoryRunReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var run factoryv1alpha1.FactoryRun
	if err := r.Get(ctx, req.NamespacedName, &run); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !run.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.endSession(ctx, &run)
	}
	if _, ok := run.Annotations[factoryv1alpha1.RetryAnnotation]; ok {
		return r.retryRequested(ctx, &run)
	}

	switch run.Status.Phase {
	case factoryv1alpha1.PhasePending:
		return r.start(ctx, &run)
	case factoryv1alpha1.PhaseCoding:
		return r.code(ctx, &run)
	case factoryv1alpha1.PhaseAwaitingCI:
		return r.awaitCI(ctx, &run)
	case factoryv1alpha1.PhaseInReview:
		return r.awaitMerge(ctx, &run)
	case factoryv1alpha1.PhaseNeedsHuman:
		return r.awaitHuman(ctx, &run)
	case factoryv1alpha1.PhaseDone, factoryv1alpha1.PhaseCancelled:
		return ctrl.Result{}, r.endSession(ctx, &run)
	}
	return ctrl.Result{}, nil
}

// start moves a Pending run to Coding once its repo and Agent are ready and
// the repo has a free slot. The oldest Pending runs go first.
func (r *FactoryRunReconciler) start(ctx context.Context, run *factoryv1alpha1.FactoryRun) (ctrl.Result, error) {
	var repo factoryv1alpha1.FactoryRepo
	if err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.RepoRef}, &repo); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err) // deleted: the run goes with it
	}
	if !meta.IsStatusConditionTrue(repo.Status.Conditions, factoryv1alpha1.ConditionReady) {
		return ctrl.Result{RequeueAfter: waitForSlot}, nil
	}
	ready, err := r.agentReady(ctx, run.Namespace, agentName(repo.Name))
	if err != nil || !ready {
		return ctrl.Result{RequeueAfter: waitForSlot}, err
	}
	free, err := r.slotFree(ctx, run, repo.Spec.MaxConcurrentRuns)
	if err != nil || !free {
		return ctrl.Result{RequeueAfter: waitForSlot}, err
	}

	if controllerutil.AddFinalizer(run, SessionFinalizer) {
		if err := r.Update(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
	}
	now := metav1.Now()
	run.Status = factoryv1alpha1.FactoryRunStatus{
		Phase:            factoryv1alpha1.PhaseCoding,
		Attempt:          1,
		Branch:           fmt.Sprintf("factory/%d", run.Spec.Issue),
		AttemptStartTime: &now,
	}
	if err := r.Status().Update(ctx, run); err != nil {
		return ctrl.Result{}, err
	}
	logf.FromContext(ctx).Info("Started attempt", "attempt", 1, "branch", run.Status.Branch)
	r.Recorder.Eventf(run, nil, corev1.EventTypeNormal, "Started", "StartAttempt",
		"Attempt 1 started on branch %s", run.Status.Branch)
	// Not fatal: the comment only tells people the factory is on it.
	comment := fmt.Sprintf("The factory picked up this issue. An agent is working on it on branch `%s`.", run.Status.Branch)
	if err := r.GitHub.Comment(ctx, repo.Spec.Repo, int(run.Spec.Issue), comment); err != nil {
		r.Recorder.Eventf(run, nil, corev1.EventTypeWarning, "CommentFailed", "Comment", "%v", err)
	}
	return ctrl.Result{}, nil
}

// agentReady reports whether the repo's kagent Agent has its Ready condition.
func (r *FactoryRunReconciler) agentReady(ctx context.Context, namespace, name string) (bool, error) {
	a := &unstructured.Unstructured{}
	a.SetAPIVersion(kagentAPIVersion)
	a.SetKind("Agent")
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, a); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	conds, _, _ := unstructured.NestedSlice(a.Object, "status", "conditions")
	for _, c := range conds {
		if m, ok := c.(map[string]any); ok && m["type"] == "Ready" {
			return m["status"] == string(metav1.ConditionTrue), nil
		}
	}
	return false, nil
}

// slotFree reports whether run is among the oldest Pending runs that fit in
// the repo's free slots.
func (r *FactoryRunReconciler) slotFree(ctx context.Context, run *factoryv1alpha1.FactoryRun, maxRuns int32) (bool, error) {
	var runs factoryv1alpha1.FactoryRunList
	if err := r.APIReader.List(ctx, &runs, client.InNamespace(run.Namespace),
		client.MatchingLabels{RepoLabel: run.Spec.RepoRef}); err != nil {
		return false, fmt.Errorf("list runs: %w", err)
	}
	var active int32
	var pending []factoryv1alpha1.FactoryRun
	for _, other := range runs.Items {
		switch {
		case holdsSlot(other.Status.Phase):
			active++
		case other.Status.Phase == factoryv1alpha1.PhasePending:
			pending = append(pending, other)
		}
	}
	slices.SortFunc(pending, func(a, b factoryv1alpha1.FactoryRun) int {
		if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	place := slices.IndexFunc(pending, func(p factoryv1alpha1.FactoryRun) bool { return p.Name == run.Name })
	return place >= 0 && place < int(maxRuns-active), nil
}

// code runs one attempt, one step per call: create the session, send the
// issue, then wait for the agent's reply and record its result.
func (r *FactoryRunReconciler) code(ctx context.Context, run *factoryv1alpha1.FactoryRun) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	if meta.IsStatusConditionTrue(run.Status.Conditions, factoryv1alpha1.ConditionAgentDone) {
		return r.openPR(ctx, run)
	}
	if started := run.Status.AttemptStartTime; started != nil && time.Since(started.Time) > r.AttemptTimeout {
		if run.Status.SessionID == "" { // there's no agent to retry with
			return ctrl.Result{}, r.needsHuman(ctx, run, factoryv1alpha1.ReasonGaveUp, fmt.Sprintf(
				"Couldn't start a kagent session within %s; see the operator logs", r.AttemptTimeout))
		}
		if run.Status.TaskID != "" {
			if err := r.Agents.Cancel(ctx, run.Status.SessionID, run.Status.TaskID); err != nil {
				log.Info("Couldn't cancel the timed-out task", "error", err.Error()) // it may have ended
			}
		}
		return ctrl.Result{}, r.fail(ctx, run, fmt.Sprintf("The attempt timed out after %s", r.AttemptTimeout),
			fmt.Sprintf("Your last attempt timed out after %s and was stopped. Continue where you left off, push to %s, %s",
				r.AttemptTimeout, run.Status.Branch, endWithResult))
	}

	switch {
	case run.Status.SessionID == "":
		// The request ID makes a retry return the same session. The start
		// time is saved before this step, and is new when the run restarts:
		// kagent refuses the ID of a deleted session.
		requestID := sessionRequestID(run)
		agentKey := types.NamespacedName{Namespace: run.Namespace, Name: agentName(run.Spec.RepoRef)}
		id, err := r.Agents.CreateSession(ctx, agentKey, requestID)
		if err != nil {
			return ctrl.Result{}, err
		}
		log.Info("Created session", "session", id)
		return ctrl.Result{}, r.record(ctx, run, func(s *factoryv1alpha1.FactoryRunStatus) { s.SessionID = id })

	case run.Status.TaskID == "":
		msg, err := r.message(ctx, run)
		if err != nil {
			return ctrl.Result{}, err
		}
		id, err := r.Agents.Send(ctx, run.Status.SessionID, msg)
		if err != nil {
			// Usual while the session's sandbox starts; retry until the timeout.
			log.Info("Couldn't send the issue yet; retrying", "error", err.Error())
			return ctrl.Result{RequeueAfter: waitToSend}, nil
		}
		log.Info("Sent the issue to the agent", "task", id)
		if err := r.record(ctx, run, func(s *factoryv1alpha1.FactoryRunStatus) { s.TaskID = id }); err != nil {
			return ctrl.Result{}, err
		}
		if run.Status.TaskID == "" { // dropped by an old CRD: stop, or every retry sends again
			return ctrl.Result{}, r.needsHuman(ctx, run, factoryv1alpha1.ReasonGaveUp,
				"status.taskID wasn't saved; update the CRDs (make install)")
		}
		return ctrl.Result{RequeueAfter: waitForAgent}, nil
	}

	task, err := r.Agents.Task(ctx, run.Status.SessionID, run.Status.TaskID)
	switch {
	case err != nil:
		return ctrl.Result{}, err
	case task.Ended:
		return ctrl.Result{}, r.fail(ctx, run, fmt.Sprintf("The agent's task ended in state %s", task.State),
			fmt.Sprintf("Your last turn ended in state %s. Continue where you left off, push to %s, %s",
				task.State, run.Status.Branch, endWithResult))
	case !task.Done:
		return ctrl.Result{RequeueAfter: waitForAgent}, nil
	}

	result, err := agent.ParseResult(task.Reply)
	switch {
	case err != nil:
		return ctrl.Result{}, r.fail(ctx, run, err.Error(),
			"Your last reply didn't end with the JSON result line. If you've finished, end your reply with one line: "+
				`{"status": "done", "title": "...", "summary": "..."}, or {"status": "blocked", "question": "..."} `+
				"if you need a human.")
	case result.Status == agent.StatusBlocked:
		return ctrl.Result{}, r.needsHuman(ctx, run, factoryv1alpha1.ReasonBlocked, result.Question)
	}
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type: factoryv1alpha1.ConditionAgentDone, Status: metav1.ConditionTrue,
		Reason: factoryv1alpha1.ReasonDone, Message: result.Title,
	})
	if err := r.Status().Update(ctx, run); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("Agent done", "title", result.Title)
	r.Recorder.Eventf(run, nil, corev1.EventTypeNormal, factoryv1alpha1.ReasonDone, "Code",
		"The agent pushed %s: %s", run.Status.Branch, result.Title)
	return ctrl.Result{}, nil
}

// sessionRequestID identifies the session of a run's current start.
func sessionRequestID(run *factoryv1alpha1.FactoryRun) string {
	var started int64
	if run.Status.AttemptStartTime != nil {
		started = run.Status.AttemptStartTime.Unix()
	}
	return fmt.Sprintf("%s-%d", run.UID, started)
}

// record saves an ID of something just created in kagent. It patches
// instead of updating, so it can't fail on a conflict: if the run changed
// meanwhile (e.g. it was cancelled), the ID is still saved and the session
// can be cleaned up.
func (r *FactoryRunReconciler) record(ctx context.Context, run *factoryv1alpha1.FactoryRun,
	set func(*factoryv1alpha1.FactoryRunStatus)) error {
	orig := run.DeepCopy()
	set(&run.Status)
	return r.Status().Patch(ctx, run, client.MergeFrom(orig))
}

// repoOf returns the run's FactoryRepo.
func (r *FactoryRunReconciler) repoOf(ctx context.Context, run *factoryv1alpha1.FactoryRun) (*factoryv1alpha1.FactoryRepo, error) {
	var repo factoryv1alpha1.FactoryRepo
	err := r.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.RepoRef}, &repo)
	return &repo, err
}

// message is what the agent gets for an attempt. The system prompt holds
// the fixed rules; this holds the task.
func (r *FactoryRunReconciler) message(ctx context.Context, run *factoryv1alpha1.FactoryRun) (string, error) {
	repo, err := r.repoOf(ctx, run)
	if err != nil {
		return "", err
	}
	issue, err := r.GitHub.Issue(ctx, repo.Spec.Repo, int(run.Spec.Issue))
	if err != nil {
		return "", err
	}
	bot, err := r.GitHub.Bot(ctx, repo.Spec.Repo)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Repo: https://github.com/%s (base branch: %s)\nBranch: %s\nGit author: %s <%s>\n\nIssue #%d: %s\n\n%s\n",
		repo.Spec.Repo, repo.Spec.BaseBranch, run.Status.Branch, bot.Name, bot.Email,
		issue.Number, issue.Title, issue.Body), nil
}

// endSession deletes a finished or deleted run's kagent session, then lets
// the run go.
func (r *FactoryRunReconciler) endSession(ctx context.Context, run *factoryv1alpha1.FactoryRun) error {
	if id := run.Status.SessionID; id != "" {
		if err := r.Agents.DeleteSession(ctx, id); err != nil {
			return err
		}
		logf.FromContext(ctx).Info("Deleted session", "session", id)
		if run.DeletionTimestamp.IsZero() {
			run.Status.SessionID, run.Status.TaskID = "", ""
			if err := r.Status().Update(ctx, run); err != nil {
				return err
			}
		}
	}
	if controllerutil.RemoveFinalizer(run, SessionFinalizer) {
		if err := r.Update(ctx, run); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// errNotSetUp is returned when the controller is missing a dependency.
var errNotSetUp = errors.New("FactoryRunReconciler: GitHub and Agents are required")

// SetupWithManager sets up the controller with the Manager. It reacts to
// every change to a run, including status changes by the FactoryRepo
// controller (new runs, cancels).
func (r *FactoryRunReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.GitHub == nil || r.Agents == nil {
		return errNotSetUp
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&factoryv1alpha1.FactoryRun{}).
		Named("factoryrun").
		Complete(r)
}
