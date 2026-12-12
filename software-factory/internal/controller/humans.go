package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	factoryv1alpha1 "github.com/bryanesmith/playing-with-kagent/software-factory/api/v1alpha1"
)

// endWithResult ends every retry message: the agent must finish its reply
// with the JSON result line (see the system prompt).
const endWithResult = "then end your reply with the JSON result line."

// fail handles a failed attempt: below maxAttempts, the agent gets retry in
// the same session, so it remembers what it tried; after that, the run needs
// a human. why is for people: events, conditions and the issue comment.
func (r *FactoryRunReconciler) fail(ctx context.Context, run *factoryv1alpha1.FactoryRun, why, retry string) error {
	if run.Status.Attempt >= r.MaxAttempts {
		return r.needsHuman(ctx, run, factoryv1alpha1.ReasonGaveUp, why)
	}
	failed := run.Status.Attempt
	if err := r.nextAttempt(ctx, run, failed+1, retry); err != nil {
		return err
	}
	logf.FromContext(ctx).Info("Attempt failed; retrying", "attempt", failed, "why", why)
	r.Recorder.Eventf(run, nil, corev1.EventTypeWarning, "Retrying", "Retry",
		"Attempt %d failed: %s. Starting attempt %d", failed, why, run.Status.Attempt)
	return nil
}

// nextAttempt sends msg in the run's session and starts attempt n on it.
// It patches, so a concurrent change can't make it send msg twice; if the
// run was cancelled meanwhile, the FactoryRepo controller cancels it again.
func (r *FactoryRunReconciler) nextAttempt(ctx context.Context, run *factoryv1alpha1.FactoryRun, n int32, msg string) error {
	id, err := r.Agents.Send(ctx, run.Status.SessionID, msg)
	if err != nil {
		return err
	}
	orig := run.DeepCopy()
	now := metav1.Now()
	run.Status.Phase = factoryv1alpha1.PhaseCoding
	run.Status.Attempt = n
	run.Status.TaskID = id
	run.Status.AttemptStartTime = &now
	meta.RemoveStatusCondition(&run.Status.Conditions, factoryv1alpha1.ConditionAgentDone)
	meta.RemoveStatusCondition(&run.Status.Conditions, factoryv1alpha1.ConditionNeedsHuman)
	return r.Status().Patch(ctx, run, client.MergeFrom(orig))
}

// needsHuman labels the issue needs-human, comments why, and moves the run
// to NeedsHuman. The session stays, so the agent remembers its work if the
// run continues.
func (r *FactoryRunReconciler) needsHuman(ctx context.Context, run *factoryv1alpha1.FactoryRun, reason, message string) error {
	repo, err := r.repoOf(ctx, run)
	if err != nil {
		return err
	}
	issue := int(run.Spec.Issue)
	// GitHub first: if the status update then fails, the retry adds the label
	// again (a no-op) and comments again (rare).
	if err := r.GitHub.AddLabel(ctx, repo.Spec.Repo, issue, NeedsHumanLabel); err != nil {
		return err
	}
	if err := r.GitHub.Comment(ctx, repo.Spec.Repo, issue, r.needsHumanComment(run, reason, message)); err != nil {
		return err
	}
	run.Status.Phase = factoryv1alpha1.PhaseNeedsHuman
	// The run's REASON column shows only why it needs a human.
	meta.RemoveStatusCondition(&run.Status.Conditions, factoryv1alpha1.ConditionAgentDone)
	meta.SetStatusCondition(&run.Status.Conditions, metav1.Condition{
		Type: factoryv1alpha1.ConditionNeedsHuman, Status: metav1.ConditionTrue, Reason: reason, Message: message,
	})
	if err := r.Status().Update(ctx, run); err != nil {
		return err
	}
	logf.FromContext(ctx).Info("Needs a human", "reason", reason, "message", message)
	r.Recorder.Eventf(run, nil, corev1.EventTypeWarning, reason, "NeedsHuman", "%s", message)
	return nil
}

func (r *FactoryRunReconciler) needsHumanComment(run *factoryv1alpha1.FactoryRun, reason, message string) string {
	quoted := "> " + strings.ReplaceAll(message, "\n", "\n> ")
	if reason == factoryv1alpha1.ReasonBlocked {
		return fmt.Sprintf("The agent has a question:\n\n%s\n\n"+
			"To answer, edit the issue description, then remove the `%s` label.", quoted, NeedsHumanLabel)
	}
	next := "Finish the change yourself, or remove the `factory` label."
	if run.Status.PullRequest != 0 {
		next = fmt.Sprintf("Pull request #%d stays open: finish it yourself, or close it.", run.Status.PullRequest)
	}
	return fmt.Sprintf("The factory gave up after %d attempts. The last one failed:\n\n%s\n\n%s",
		run.Status.Attempt, quoted, next)
}

// awaitHuman waits in NeedsHuman for the pull request to be merged or
// closed, or, for a question, for the needs-human label to be removed.
func (r *FactoryRunReconciler) awaitHuman(ctx context.Context, run *factoryv1alpha1.FactoryRun) (ctrl.Result, error) {
	if run.Status.PullRequest != 0 {
		if res, done, err := r.checkMerged(ctx, run); done || err != nil {
			return res, err
		}
	}
	c := meta.FindStatusCondition(run.Status.Conditions, factoryv1alpha1.ConditionNeedsHuman)
	if c == nil || c.Reason != factoryv1alpha1.ReasonBlocked {
		return ctrl.Result{RequeueAfter: waitForReview}, nil
	}
	repo, err := r.repoOf(ctx, run)
	if err != nil {
		return ctrl.Result{}, err
	}
	issue, err := r.GitHub.Issue(ctx, repo.Spec.Repo, int(run.Spec.Issue))
	if err != nil {
		return ctrl.Result{}, err
	}
	if slices.Contains(issue.Labels, NeedsHumanLabel) {
		return ctrl.Result{RequeueAfter: waitForReview}, nil
	}
	return ctrl.Result{}, r.resume(ctx, run, run.Status.Attempt, "Answered", "The needs-human label was removed")
}

// resume sends the agent the issue again, as a human updated it to answer
// the agent's question, and starts attempt n.
func (r *FactoryRunReconciler) resume(ctx context.Context, run *factoryv1alpha1.FactoryRun, n int32, reason, why string) error {
	issue, err := r.message(ctx, run)
	if err != nil {
		return err
	}
	msg := "A human answered your question by updating the issue. Here it is again:\n\n" + issue
	if err := r.nextAttempt(ctx, run, n, msg); err != nil {
		return err
	}
	r.Recorder.Eventf(run, nil, corev1.EventTypeNormal, reason, "Resume",
		"%s; sent the updated issue to the agent (attempt %d)", why, n)
	return nil
}

// retryRequested handles the retry annotation: a NeedsHuman run starts a new
// attempt in the same session, with the attempt count reset. In other phases
// the annotation is ignored. Either way it's removed.
func (r *FactoryRunReconciler) retryRequested(ctx context.Context, run *factoryv1alpha1.FactoryRun) (ctrl.Result, error) {
	c := meta.FindStatusCondition(run.Status.Conditions, factoryv1alpha1.ConditionNeedsHuman)
	switch {
	case run.Status.Phase != factoryv1alpha1.PhaseNeedsHuman || c == nil:
		r.Recorder.Eventf(run, nil, corev1.EventTypeWarning, "RetryIgnored", "Retry",
			"Only NeedsHuman runs can be retried; this one is %s", run.Status.Phase)
	case c.Reason == factoryv1alpha1.ReasonBlocked:
		if err := r.removeNeedsHuman(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.resume(ctx, run, 1, "Retried", "Retry requested"); err != nil {
			return ctrl.Result{}, err
		}
	default:
		if err := r.removeNeedsHuman(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
		msg := fmt.Sprintf("A maintainer asked you to try again. Your last attempt failed:\n\n%s\n\n"+
			"Continue, push your fix to %s, %s", c.Message, run.Status.Branch, endWithResult)
		if err := r.nextAttempt(ctx, run, 1, msg); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Eventf(run, nil, corev1.EventTypeNormal, "Retried", "Retry",
			"Retry requested; starting attempt 1 in the same session")
	}
	// After the status change: if this fails, the next reconcile sees the
	// annotation on a Coding run and only removes it.
	delete(run.Annotations, factoryv1alpha1.RetryAnnotation)
	return ctrl.Result{}, r.Update(ctx, run)
}

func (r *FactoryRunReconciler) removeNeedsHuman(ctx context.Context, run *factoryv1alpha1.FactoryRun) error {
	repo, err := r.repoOf(ctx, run)
	if err != nil {
		return err
	}
	return r.GitHub.RemoveLabel(ctx, repo.Spec.Repo, int(run.Spec.Issue), NeedsHumanLabel)
}
