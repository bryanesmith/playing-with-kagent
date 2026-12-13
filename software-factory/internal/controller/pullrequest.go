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

// openPR runs once the agent reported done: it opens the pull request (or
// reuses the open one, on later attempts), turns on auto-merge, and waits for
// CI on the branch's new head.
func (r *FactoryRunReconciler) openPR(ctx context.Context, run *factoryv1alpha1.FactoryRun) (ctrl.Result, error) {
	repo, err := r.repoOf(ctx, run)
	if err != nil {
		return ctrl.Result{}, err
	}
	gh, base, branch := repo.Spec.Repo, repo.Spec.BaseBranch, run.Status.Branch

	if run.Status.PullRequest == 0 {
		// GitHub can't open a pull request for a branch that's missing or has
		// nothing new; without this, the run would be stuck here.
		ahead, err := r.GitHub.CommitsAhead(ctx, gh, base, branch)
		if err != nil {
			return ctrl.Result{}, err
		}
		if ahead == 0 {
			return ctrl.Result{}, r.fail(ctx, run,
				fmt.Sprintf("The agent reported done, but %s has no commits ahead of %s", branch, base),
				fmt.Sprintf("You reported done, but %s has no commits ahead of %s. Commit your changes, push them to %s, %s",
					branch, base, branch, endWithResult))
		}
	}

	if run.Status.PullRequest == 0 {
		// The title and summary are in the agent's reply.
		task, err := r.Agents.Task(ctx, run.Status.SessionID, run.Status.TaskID)
		if err != nil {
			return ctrl.Result{}, err
		}
		result, err := agent.ParseResult(task.Reply)
		if err != nil {
			return ctrl.Result{}, err
		}
		// Safe to repeat if the status update below fails: it finds the open PR.
		number, err := r.GitHub.OpenPullRequest(ctx, gh, githubapp.NewPullRequest{
			Head: branch, Base: base, Title: result.Title,
			Body: fmt.Sprintf("%s\n\nCloses #%d\n\n---\nOpened by the software factory.", result.Summary, run.Spec.Issue),
		})
		if err != nil {
			return ctrl.Result{}, err
		}
		logf.FromContext(ctx).Info("Opened pull request", "pullRequest", number)
		r.Recorder.Eventf(run, nil, corev1.EventTypeNormal, "PullRequestOpened", "OpenPullRequest",
			"Opened pull request #%d", number)
		run.Status.PullRequest = int32(number) //nolint:gosec // GitHub numbers fit in int32

		settings, err := r.GitHub.Repository(ctx, gh)
		if err != nil {
			return ctrl.Result{}, err
		}
		if settings.AllowAutoMerge {
			// Not fatal: without auto-merge, a human merges after approving.
			if err := r.GitHub.EnableAutoMerge(ctx, gh, number); err != nil {
				r.Recorder.Eventf(run, nil, corev1.EventTypeWarning, "AutoMergeFailed", "EnableAutoMerge", "%v", err)
			}
		}
	}
	run.Status.Phase = factoryv1alpha1.PhaseAwaitingCI
	return ctrl.Result{RequeueAfter: waitForCI}, r.Status().Update(ctx, run)
}

// awaitCI waits for the required checks on the pull request's head commit,
// whoever pushed it. The commit is logged, and named in events.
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
	short := pr.HeadSHA[:min(7, len(pr.HeadSHA))]
	switch checks.State {
	case githubapp.ChecksFailed:
		logf.FromContext(ctx).Info("Required check failed", "check", checks.Failed, "commit", pr.HeadSHA)
		return ctrl.Result{}, r.fail(ctx, run,
			fmt.Sprintf("The required check %q failed on %s", checks.Failed, short),
			fmt.Sprintf("The required check %q failed on your last push (%s):\n\n```\n%s\n```\n\nFix it, push to %s, %s",
				checks.Failed, short, checks.Details, run.Status.Branch, endWithResult))
	case githubapp.ChecksPending:
		return ctrl.Result{RequeueAfter: waitForCI}, nil
	}
	run.Status.Phase = factoryv1alpha1.PhaseInReview
	if err := r.Status().Update(ctx, run); err != nil {
		return ctrl.Result{}, err
	}
	logf.FromContext(ctx).Info("Required checks passed", "commit", pr.HeadSHA)
	r.Recorder.Eventf(run, nil, corev1.EventTypeNormal, "ChecksPassed", "AwaitCI",
		"Required checks passed on pull request #%d (%s)", run.Status.PullRequest, short)
	return ctrl.Result{RequeueAfter: waitForReview}, nil
}

// awaitMerge waits in InReview for the pull request to be merged or closed.
func (r *FactoryRunReconciler) awaitMerge(ctx context.Context, run *factoryv1alpha1.FactoryRun) (ctrl.Result, error) {
	res, _, err := r.checkMerged(ctx, run)
	return res, err
}

// checkMerged ends the run if its pull request was merged or closed; done
// says whether it did.
func (r *FactoryRunReconciler) checkMerged(ctx context.Context, run *factoryv1alpha1.FactoryRun) (ctrl.Result, bool, error) {
	repo, err := r.repoOf(ctx, run)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	pr, err := r.GitHub.PullRequest(ctx, repo.Spec.Repo, int(run.Status.PullRequest))
	if err != nil {
		return ctrl.Result{}, false, err
	}
	if !pr.Open {
		return ctrl.Result{}, true, r.closed(ctx, run, pr)
	}
	return ctrl.Result{RequeueAfter: waitForReview}, false, nil
}

// closed ends the run once its pull request is merged (Done) or closed
// without merging (Cancelled).
func (r *FactoryRunReconciler) closed(ctx context.Context, run *factoryv1alpha1.FactoryRun, pr githubapp.PullRequest) error {
	reason, msg := "Merged", fmt.Sprintf("Pull request #%d merged", run.Status.PullRequest)
	// Only the reason for the end shows in the REASON column: a human may have
	// merged or closed it while the run needed them.
	if meta.FindStatusCondition(run.Status.Conditions, factoryv1alpha1.ConditionNeedsHuman) != nil {
		if err := r.removeNeedsHuman(ctx, run); err != nil { // the issue no longer needs anyone
			r.Recorder.Eventf(run, nil, corev1.EventTypeWarning, "LabelFailed", "RemoveLabel", "%v", err)
		}
	}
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
