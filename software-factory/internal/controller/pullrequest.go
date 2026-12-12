package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	factoryv1alpha1 "github.com/bryanesmith/playing-with-kagent/software-factory/api/v1alpha1"
	"github.com/bryanesmith/playing-with-kagent/software-factory/internal/agent"
	"github.com/bryanesmith/playing-with-kagent/software-factory/internal/githubapp"
)

// How often the controller checks on a pull request.
const (
	waitForCI     = 30 * time.Second // AwaitingCI: required checks
	waitForReview = time.Minute      // InReview, NeedsHuman: merged or closed
)

// openPR opens the pull request once the agent reported done, in two steps:
// open it and save its number, then turn on auto-merge and wait for CI.
func (r *FactoryRunReconciler) openPR(ctx context.Context, run *factoryv1alpha1.FactoryRun) (ctrl.Result, error) {
	repo, err := r.repoOf(ctx, run)
	if err != nil {
		return ctrl.Result{}, err
	}
	gh, base := repo.Spec.Repo, repo.Spec.BaseBranch

	if run.Status.PullRequest == 0 {
		ahead, err := r.GitHub.CommitsAhead(ctx, gh, base, run.Status.Branch)
		if err != nil {
			return ctrl.Result{}, err
		}
		if ahead == 0 {
			return ctrl.Result{}, r.giveUp(ctx, run, "The agent reported done, but %s has no new commits", run.Status.Branch)
		}
		// The title and summary are in the agent's reply.
		task, err := r.Agents.Task(ctx, run.Status.SessionID, run.Status.TaskID)
		if err != nil {
			return ctrl.Result{}, err
		}
		result, err := agent.ParseResult(task.Reply)
		if err != nil {
			return ctrl.Result{}, err
		}
		number, err := r.GitHub.OpenPullRequest(ctx, gh, githubapp.NewPullRequest{
			Head: run.Status.Branch, Base: base, Title: result.Title,
			Body: fmt.Sprintf("%s\n\nCloses #%d\n\n---\nOpened by the software factory.", result.Summary, run.Spec.Issue),
		})
		if err != nil {
			return ctrl.Result{}, err
		}
		logf.FromContext(ctx).Info("Opened pull request", "pullRequest", number)
		r.Recorder.Eventf(run, nil, corev1.EventTypeNormal, "PullRequestOpened", "OpenPullRequest",
			"Opened pull request #%d", number)
		n := int32(number) //nolint:gosec // GitHub numbers fit in int32
		return ctrl.Result{}, r.record(ctx, run, func(s *factoryv1alpha1.FactoryRunStatus) { s.PullRequest = n })
	}

	settings, err := r.GitHub.Repository(ctx, gh)
	if err != nil {
		return ctrl.Result{}, err
	}
	if settings.AllowAutoMerge {
		// Not fatal: without auto-merge, a human merges after approving.
		if err := r.GitHub.EnableAutoMerge(ctx, gh, int(run.Status.PullRequest)); err != nil {
			r.Recorder.Eventf(run, nil, corev1.EventTypeWarning, "AutoMergeFailed", "EnableAutoMerge", "%v", err)
		}
	}
	run.Status.Phase = factoryv1alpha1.PhaseAwaitingCI
	return ctrl.Result{RequeueAfter: waitForCI}, r.Status().Update(ctx, run)
}

// awaitCI waits for the pull request's required checks.
func (r *FactoryRunReconciler) awaitCI(ctx context.Context, run *factoryv1alpha1.FactoryRun) (ctrl.Result, error) {
	repo, err := r.repoOf(ctx, run)
	if err != nil {
		return ctrl.Result{}, err
	}
	pr, err := r.GitHub.PullRequest(ctx, repo.Spec.Repo, int(run.Status.PullRequest))
	if err != nil {
		return ctrl.Result{}, err
	}
	if !pr.Open {
		return ctrl.Result{}, r.closed(ctx, run, pr)
	}
	checks, err := r.GitHub.Checks(ctx, repo.Spec.Repo, repo.Spec.BaseBranch, pr.HeadSHA)
	if err != nil {
		return ctrl.Result{}, err
	}
	switch checks.State {
	case githubapp.ChecksFailed:
		return ctrl.Result{}, r.giveUp(ctx, run, "The required check %q failed", checks.Failed)
	case githubapp.ChecksPending:
		return ctrl.Result{RequeueAfter: waitForCI}, nil
	}
	run.Status.Phase = factoryv1alpha1.PhaseInReview
	if err := r.Status().Update(ctx, run); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Eventf(run, nil, corev1.EventTypeNormal, "ChecksPassed", "AwaitCI",
		"Required checks passed on pull request #%d", run.Status.PullRequest)
	return ctrl.Result{RequeueAfter: waitForReview}, nil
}

// awaitMerge waits for an open pull request to be merged or closed.
func (r *FactoryRunReconciler) awaitMerge(ctx context.Context, run *factoryv1alpha1.FactoryRun) (ctrl.Result, error) {
	if run.Status.PullRequest == 0 {
		return ctrl.Result{}, nil // NeedsHuman before a pull request
	}
	repo, err := r.repoOf(ctx, run)
	if err != nil {
		return ctrl.Result{}, err
	}
	pr, err := r.GitHub.PullRequest(ctx, repo.Spec.Repo, int(run.Status.PullRequest))
	if err != nil {
		return ctrl.Result{}, err
	}
	if !pr.Open {
		return ctrl.Result{}, r.closed(ctx, run, pr)
	}
	return ctrl.Result{RequeueAfter: waitForReview}, nil
}

// closed ends the run once its pull request is merged (Done) or closed
// without merging (Cancelled).
func (r *FactoryRunReconciler) closed(ctx context.Context, run *factoryv1alpha1.FactoryRun, pr githubapp.PullRequest) error {
	reason, msg := "Merged", fmt.Sprintf("Pull request #%d merged", run.Status.PullRequest)
	// Only the reason for the end shows in the REASON column: a human may have
	// merged or closed it while the run needed them.
	meta.RemoveStatusCondition(&run.Status.Conditions, factoryv1alpha1.ConditionNeedsHuman)
	if pr.Merged {
		run.Status.Phase = factoryv1alpha1.PhaseDone
	} else {
		reason = factoryv1alpha1.ReasonPullRequestClosed
		msg = fmt.Sprintf("Pull request #%d was closed without merging", run.Status.PullRequest)
		run.Status.Phase = factoryv1alpha1.PhaseCancelled
		meta.RemoveStatusCondition(&run.Status.Conditions, factoryv1alpha1.ConditionAgentDone)
		meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
			Type: factoryv1alpha1.ConditionCancelled, Status: metav1.ConditionTrue, Reason: reason, Message: msg,
		})
	}
	if err := r.Status().Update(ctx, run); err != nil {
		return err
	}
	logf.FromContext(ctx).Info(msg)
	r.Recorder.Eventf(run, nil, corev1.EventTypeNormal, reason, "ClosePullRequest", "%s", msg)
	return nil
}
