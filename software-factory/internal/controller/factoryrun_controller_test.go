package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	factoryv1alpha1 "github.com/bryanesmith/playing-with-kagent/software-factory/api/v1alpha1"
	"github.com/bryanesmith/playing-with-kagent/software-factory/internal/agent"
	"github.com/bryanesmith/playing-with-kagent/software-factory/internal/githubapp"
)

// fakeAgents is an agent.Client with one session at most.
type fakeAgents struct {
	sendErr   error
	task      agent.Task
	sessions  int      // sessions created
	requests  []string // request IDs of session creations
	sent      []string // messages sent
	cancelled []string // tasks cancelled
	deleted   []string // sessions deleted
}

func (f *fakeAgents) Cancel(_ context.Context, _, taskID string) error {
	f.cancelled = append(f.cancelled, taskID)
	return nil
}

var _ agent.Client = (*fakeAgents)(nil)

func (f *fakeAgents) CreateSession(_ context.Context, _ types.NamespacedName, requestID string) (string, error) {
	f.requests = append(f.requests, requestID)
	f.sessions++
	return fmt.Sprintf("session-%d", f.sessions), nil
}

func (f *fakeAgents) Send(_ context.Context, _, text string) (string, error) {
	if f.sendErr != nil {
		return "", f.sendErr
	}
	f.sent = append(f.sent, text)
	return fmt.Sprintf("task-%d", len(f.sent)), nil
}

func (f *fakeAgents) Task(context.Context, string, string) (agent.Task, error) { return f.task, nil }

func (f *fakeAgents) DeleteSession(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return nil
}

// Test values shared by several specs.
const (
	testCheck   = "test" // a required check
	testCommit  = "abc"  // the branch's head commit
	testWorking = "TASK_STATE_WORKING"
	testLabel   = "factory" // the repo's factory label
)

// testSession is the first session fakeAgents creates.
const testSession = "session-1"

func doneTask(reply string) agent.Task {
	return agent.Task{State: "TASK_STATE_COMPLETED", Done: true, Reply: reply}
}

var _ = Describe("FactoryRun Controller", func() {
	const namespace = "default"
	var (
		repoName string
		agents   *fakeAgents
		gh       *fakeGitHub
		r        *FactoryRunReconciler
	)

	runKey := func(issue int32) types.NamespacedName {
		return types.NamespacedName{Namespace: namespace, Name: fmt.Sprintf("%s-%d", repoName, issue)}
	}
	getRun := func(issue int32) *factoryv1alpha1.FactoryRun {
		run := &factoryv1alpha1.FactoryRun{}
		Expect(k8sClient.Get(ctx, runKey(issue), run)).To(Succeed())
		return run
	}
	reconcileRun := func(issue int32) reconcile.Result {
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: runKey(issue)})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	// addRun creates a run with the given status.
	addRun := func(issue int32, status factoryv1alpha1.FactoryRunStatus) *factoryv1alpha1.FactoryRun {
		run := &factoryv1alpha1.FactoryRun{
			ObjectMeta: metav1.ObjectMeta{Name: runKey(issue).Name, Namespace: namespace,
				Labels: map[string]string{RepoLabel: repoName}},
			Spec: factoryv1alpha1.FactoryRunSpec{RepoRef: repoName, Issue: issue},
		}
		Expect(k8sClient.Create(ctx, run)).To(Succeed())
		run.Status = status
		Expect(k8sClient.Status().Update(ctx, run)).To(Succeed())
		return run
	}
	pending := factoryv1alpha1.FactoryRunStatus{Phase: factoryv1alpha1.PhasePending}
	// coding is an attempt in progress at the given step.
	coding := func(sessionID, taskID string, started time.Time) factoryv1alpha1.FactoryRunStatus {
		return factoryv1alpha1.FactoryRunStatus{Phase: factoryv1alpha1.PhaseCoding, Attempt: 1, Branch: "factory/7",
			SessionID: sessionID, TaskID: taskID, AttemptStartTime: &metav1.Time{Time: started}}
	}
	setAgentReady := func(ready metav1.ConditionStatus) {
		a := kagentObject("Agent")
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: agentName(repoName)}, a)).To(Succeed())
		Expect(unstructured.SetNestedSlice(a.Object, []any{map[string]any{
			"type": "Ready", "status": string(ready), "reason": "Test", "message": "test",
			"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
		}}, "status", "conditions")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, a)).To(Succeed())
	}
	needsHuman := func(run *factoryv1alpha1.FactoryRun) *metav1.Condition {
		Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhaseNeedsHuman))
		return meta.FindStatusCondition(run.Status.Conditions, factoryv1alpha1.ConditionNeedsHuman)
	}

	BeforeEach(func() {
		repoName = fmt.Sprintf("run-%d", time.Now().UnixNano())
		repo := &factoryv1alpha1.FactoryRepo{
			ObjectMeta: metav1.ObjectMeta{Name: repoName, Namespace: namespace},
			Spec:       factoryv1alpha1.FactoryRepoSpec{Repo: "owner/my-app"},
		}
		Expect(k8sClient.Create(ctx, repo)).To(Succeed())
		meta.SetStatusCondition(&repo.Status.Conditions, metav1.Condition{Type: factoryv1alpha1.ConditionReady,
			Status: metav1.ConditionTrue, Reason: factoryv1alpha1.ReasonSetUp, Message: "set up"})
		Expect(k8sClient.Status().Update(ctx, repo)).To(Succeed())

		a := newKagentObject("Agent", agentName(repoName), repo)
		a.Object["spec"] = map[string]any{"template": map[string]any{"ref": nameRef(AgentTemplateName)},
			"harnessRef": nameRef(HarnessName)}
		Expect(k8sClient.Create(ctx, a)).To(Succeed())
		setAgentReady(metav1.ConditionTrue)

		agents = &fakeAgents{}
		gh = &fakeGitHub{}
		r = &FactoryRunReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: events.NewFakeRecorder(100),
			APIReader: k8sClient, GitHub: gh, Agents: agents, AttemptTimeout: 30 * time.Minute, MaxAttempts: 3}
	})

	AfterEach(func() {
		var runs factoryv1alpha1.FactoryRunList
		Expect(k8sClient.List(ctx, &runs, client.MatchingLabels{RepoLabel: repoName})).To(Succeed())
		for i := range runs.Items {
			run := &runs.Items[i]
			if controllerutil.RemoveFinalizer(run, SessionFinalizer) {
				Expect(k8sClient.Update(ctx, run)).To(Succeed())
			}
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, run))).To(Succeed())
		}
		Expect(k8sClient.DeleteAllOf(ctx, kagentObject("Agent"), client.InNamespace(namespace),
			client.MatchingLabels{RepoLabel: repoName})).To(Succeed())
		Expect(k8sClient.Delete(ctx, &factoryv1alpha1.FactoryRepo{
			ObjectMeta: metav1.ObjectMeta{Name: repoName, Namespace: namespace}})).To(Succeed())
	})

	Describe("starting an attempt", func() {
		It("moves a Pending run to Coding", func() {
			addRun(7, pending)
			reconcileRun(7)

			run := getRun(7)
			Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhaseCoding))
			Expect(run.Status.Attempt).To(Equal(int32(1)))
			Expect(run.Status.Branch).To(Equal("factory/7"))
			Expect(run.Status.AttemptStartTime).NotTo(BeNil())
			Expect(run.Finalizers).To(ContainElement(SessionFinalizer))
		})

		It("waits for the Agent to be Ready", func() {
			setAgentReady(metav1.ConditionFalse)
			addRun(7, pending)
			Expect(reconcileRun(7).RequeueAfter).To(Equal(waitForSlot))
			Expect(getRun(7).Status.Phase).To(Equal(factoryv1alpha1.PhasePending))
		})

		It("waits for a free slot, oldest first", func() {
			addRun(1, coding("s", "t", time.Now())) // holds the only slot
			addRun(2, pending)
			addRun(3, pending)
			reconcileRun(3)
			Expect(getRun(3).Status.Phase).To(Equal(factoryv1alpha1.PhasePending))

			By("freeing the slot")
			done := getRun(1)
			done.Status.Phase = factoryv1alpha1.PhaseDone
			Expect(k8sClient.Status().Update(ctx, done)).To(Succeed())
			reconcileRun(3)
			Expect(getRun(3).Status.Phase).To(Equal(factoryv1alpha1.PhasePending)) // run 2 is older
			reconcileRun(2)
			Expect(getRun(2).Status.Phase).To(Equal(factoryv1alpha1.PhaseCoding))
		})
	})

	Describe("an attempt", func() {
		It("creates a session, then sends the issue", func() {
			addRun(7, coding("", "", time.Now()))
			reconcileRun(7)
			Expect(getRun(7).Status.SessionID).To(Equal(testSession))

			reconcileRun(7)
			Expect(getRun(7).Status.TaskID).To(Equal("task-1"))
			Expect(agents.sent).To(HaveLen(1))
			msg := agents.sent[0]
			for _, want := range []string{"Repo: https://github.com/owner/my-app (base branch: main)",
				"Branch: factory/7", "Git author: factory[bot] <1+factory[bot]@users.noreply.github.com>",
				"Issue #7: Add a flag", "Details"} {
				Expect(msg).To(ContainSubstring(want))
			}
		})

		It("uses a new session request ID when the run restarts", func() {
			addRun(7, coding("", "", time.Now().Add(-time.Minute)))
			reconcileRun(7)

			By("restarting: a new start, no session")
			run := getRun(7)
			run.Status.SessionID = ""
			run.Status.AttemptStartTime = &metav1.Time{Time: time.Now()}
			Expect(k8sClient.Status().Update(ctx, run)).To(Succeed())
			reconcileRun(7)

			Expect(agents.requests).To(HaveLen(2))
			Expect(agents.requests[0]).NotTo(Equal(agents.requests[1]))
			Expect(agents.requests[1]).To(HavePrefix(string(run.UID) + "-"))
		})

		It("gives up when no session starts before the timeout", func() {
			addRun(7, coding("", "", time.Now().Add(-time.Hour)))
			reconcileRun(7)
			Expect(needsHuman(getRun(7)).Message).To(ContainSubstring("Couldn't start a kagent session"))
			Expect(agents.sessions).To(BeZero())
		})

		It("retries sending while the sandbox starts", func() {
			agents.sendErr = errors.New("unavailable")
			addRun(7, coding(testSession, "", time.Now()))
			Expect(reconcileRun(7).RequeueAfter).To(Equal(waitToSend))
			Expect(getRun(7).Status.TaskID).To(BeEmpty())
		})

		It("waits while the agent works", func() {
			agents.task = agent.Task{State: testWorking}
			addRun(7, coding(testSession, "task-0", time.Now()))
			Expect(reconcileRun(7).RequeueAfter).To(Equal(waitForAgent))
			Expect(getRun(7).Status.Phase).To(Equal(factoryv1alpha1.PhaseCoding))
		})

		It("records done", func() {
			agents.task = doneTask("Pushed.\n" + `{"status": "done", "title": "Add a flag", "summary": "- Adds it"}`)
			addRun(7, coding(testSession, "task-0", time.Now()))
			Expect(reconcileRun(7).RequeueAfter).To(BeZero())

			run := getRun(7)
			Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhaseCoding)) // phase 3 opens the PR
			c := meta.FindStatusCondition(run.Status.Conditions, factoryv1alpha1.ConditionAgentDone)
			Expect(c).NotTo(BeNil())
			Expect(c.Message).To(Equal("Add a flag"))
		})

		It("records blocked as NeedsHuman, with a label and a comment", func() {
			agents.task = doneTask(`{"status": "blocked", "question": "Which flag name?"}`)
			addRun(7, coding(testSession, "task-0", time.Now()))
			reconcileRun(7)
			c := needsHuman(getRun(7))
			Expect(c.Reason).To(Equal(factoryv1alpha1.ReasonBlocked))
			Expect(c.Message).To(Equal("Which flag name?"))
			Expect(gh.labeled).To(Equal([]string{NeedsHumanLabel}))
			Expect(gh.comments).To(HaveLen(1))
			Expect(gh.comments[0]).To(ContainSubstring("> Which flag name?"))
			Expect(gh.comments[0]).To(ContainSubstring("remove the `needs-human` label"))
		})

		DescribeTable("retries a failed attempt in the same session",
			func(task agent.Task, started time.Time, want string) {
				agents.task = task
				addRun(7, coding(testSession, "task-0", started))
				reconcileRun(7)
				run := getRun(7)
				Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhaseCoding))
				Expect(run.Status.Attempt).To(Equal(int32(2)))
				Expect(run.Status.TaskID).To(Equal("task-1"))
				Expect(run.Status.AttemptStartTime.Time).To(BeTemporally("~", time.Now(), 5*time.Second))
				Expect(agents.sent).To(HaveLen(1))
				Expect(agents.sent[0]).To(ContainSubstring(want))
				Expect(gh.comments).To(BeEmpty())
			},
			Entry("no JSON result", doneTask("I changed it."), time.Now(), "didn't end with the JSON result line"),
			Entry("the task failed", agent.Task{State: "TASK_STATE_FAILED", Ended: true}, time.Now(),
				"ended in state TASK_STATE_FAILED"),
			Entry("timed out", agent.Task{State: testWorking}, time.Now().Add(-time.Hour), "timed out after 30m0s"),
		)

		It("cancels a timed-out task", func() {
			agents.task = agent.Task{State: testWorking}
			addRun(7, coding(testSession, "task-0", time.Now().Add(-time.Hour)))
			reconcileRun(7)
			Expect(agents.cancelled).To(Equal([]string{"task-0"}))
		})

		It("gives up after maxAttempts, with a label and a comment", func() {
			agents.task = doneTask("I changed it.")
			status := coding(testSession, "task-0", time.Now())
			status.Attempt = 3
			addRun(7, status)
			reconcileRun(7)
			c := needsHuman(getRun(7))
			Expect(c.Reason).To(Equal(factoryv1alpha1.ReasonGaveUp))
			Expect(agents.sent).To(BeEmpty())
			Expect(gh.labeled).To(Equal([]string{NeedsHumanLabel}))
			Expect(gh.comments[0]).To(ContainSubstring("gave up after 3 attempts"))
			Expect(gh.comments[0]).To(ContainSubstring("remove the `factory` label")) // no PR yet
		})
	})

	It("saves a new session ID even if the run was cancelled meanwhile", func() {
		stale := addRun(7, coding("", "", time.Now()))
		cancelled := getRun(7)
		cancelled.Status.Phase = factoryv1alpha1.PhaseCancelled
		Expect(k8sClient.Status().Update(ctx, cancelled)).To(Succeed())

		Expect(r.record(ctx, stale, func(s *factoryv1alpha1.FactoryRunStatus) { s.SessionID = testSession })).To(Succeed())
		run := getRun(7)
		Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhaseCancelled)) // kept
		Expect(run.Status.SessionID).To(Equal(testSession))                // so it can be deleted
	})

	Describe("the pull request", func() {
		const reply = "Pushed.\n" + `{"status": "done", "title": "` + testTitle + `", "summary": "- Adds it"}`
		agentDone := func() factoryv1alpha1.FactoryRunStatus {
			s := coding(testSession, "task-0", time.Now())
			s.Conditions = []metav1.Condition{{Type: factoryv1alpha1.ConditionAgentDone, Status: metav1.ConditionTrue,
				Reason: factoryv1alpha1.ReasonDone, Message: testTitle, LastTransitionTime: metav1.Now()}}
			return s
		}
		withPR := func(phase factoryv1alpha1.Phase) factoryv1alpha1.FactoryRunStatus {
			s := agentDone()
			s.Phase, s.PullRequest = phase, 12
			return s
		}
		BeforeEach(func() {
			agents.task = doneTask(reply)
			gh.ahead = 1
			gh.pr = githubapp.PullRequest{Open: true, HeadSHA: testCommit}
		})

		It("opens it, turns on auto-merge and waits for CI", func() {
			gh.autoMerge = true
			addRun(7, agentDone())
			Expect(reconcileRun(7).RequeueAfter).To(Equal(waitForCI))
			run := getRun(7)
			Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhaseAwaitingCI))
			Expect(run.Status.PullRequest).To(Equal(int32(12)))
			Expect(gh.openedPRs).To(Equal([]githubapp.NewPullRequest{{Head: "factory/7", Base: "main", Title: testTitle,
				Body: "- Adds it\n\nCloses #7\n\n---\nOpened by the software factory."}}))
			Expect(gh.autoMerged).To(Equal([]int{12}))
		})

		It("waits for CI even if auto-merge fails", func() {
			gh.autoMerge, gh.autoMergeErr = true, errors.New("not allowed")
			addRun(7, agentDone())
			reconcileRun(7)
			Expect(getRun(7).Status.Phase).To(Equal(factoryv1alpha1.PhaseAwaitingCI))
		})

		It("skips auto-merge when the repo doesn't allow it", func() {
			addRun(7, agentDone())
			reconcileRun(7)
			Expect(gh.autoMerged).To(BeEmpty())
		})

		It("gives up on a done attempt with only the NeedsHuman reason", func() {
			gh.ahead = 0
			status := agentDone()
			status.Attempt = 3
			addRun(7, status)
			reconcileRun(7)
			run := getRun(7)
			Expect(needsHuman(run).Reason).To(Equal(factoryv1alpha1.ReasonGaveUp))
			Expect(meta.FindStatusCondition(run.Status.Conditions, factoryv1alpha1.ConditionAgentDone)).To(BeNil())
		})

		It("retries when the branch has no new commits", func() {
			gh.ahead = 0
			addRun(7, agentDone())
			reconcileRun(7)
			run := getRun(7)
			Expect(run.Status.Attempt).To(Equal(int32(2)))
			Expect(agents.sent[0]).To(ContainSubstring("factory/7 has no commits ahead of main"))
			Expect(gh.openedPRs).To(BeEmpty())
		})

		It("on a later attempt, reuses the pull request and re-reads CI", func() {
			gh.ahead = 0                                  // only checked before the pull request exists
			status := withPR(factoryv1alpha1.PhaseCoding) // a retry the agent reported done
			status.Attempt = 2
			addRun(7, status)
			reconcileRun(7)
			run := getRun(7)
			Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhaseAwaitingCI))
			Expect(run.Status.Attempt).To(Equal(int32(2)))
			Expect(gh.openedPRs).To(BeEmpty())
		})

		DescribeTable("CI",
			func(checks githubapp.Checks, want factoryv1alpha1.Phase, requeue time.Duration) {
				gh.checks = checks
				addRun(7, withPR(factoryv1alpha1.PhaseAwaitingCI))
				Expect(reconcileRun(7).RequeueAfter).To(Equal(requeue))
				Expect(getRun(7).Status.Phase).To(Equal(want))
			},
			Entry("pending", githubapp.Checks{State: githubapp.ChecksPending}, factoryv1alpha1.PhaseAwaitingCI, waitForCI),
			Entry("passed", githubapp.Checks{State: githubapp.ChecksPassed}, factoryv1alpha1.PhaseInReview, waitForReview),
			Entry("failed: retry", githubapp.Checks{State: githubapp.ChecksFailed, Failed: testCheck},
				factoryv1alpha1.PhaseCoding, time.Duration(0)),
		)

		It("sends the failed check's details to the agent", func() {
			gh.checks = githubapp.Checks{State: githubapp.ChecksFailed, Failed: testCheck, Details: "--- FAIL: TestFlag"}
			addRun(7, withPR(factoryv1alpha1.PhaseAwaitingCI))
			reconcileRun(7)
			Expect(agents.sent[0]).To(ContainSubstring(`The required check "test" failed on your last push (` + testCommit + `)`))
			Expect(agents.sent[0]).To(ContainSubstring("--- FAIL: TestFlag"))
		})

		It("is Done when merged", func() {
			gh.pr = githubapp.PullRequest{Merged: true}
			addRun(7, withPR(factoryv1alpha1.PhaseInReview))
			reconcileRun(7)
			Expect(getRun(7).Status.Phase).To(Equal(factoryv1alpha1.PhaseDone))
		})

		It("is Cancelled when closed without merging", func() {
			gh.pr = githubapp.PullRequest{}
			addRun(7, withPR(factoryv1alpha1.PhaseAwaitingCI))
			reconcileRun(7)
			run := getRun(7)
			Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhaseCancelled))
			c := meta.FindStatusCondition(run.Status.Conditions, factoryv1alpha1.ConditionCancelled)
			Expect(c.Reason).To(Equal(factoryv1alpha1.ReasonPullRequestClosed))
			Expect(meta.FindStatusCondition(run.Status.Conditions, factoryv1alpha1.ConditionAgentDone)).To(BeNil())
		})

		It("is Done when a human merged it while the run needed them", func() {
			gh.pr = githubapp.PullRequest{Merged: true}
			status := withPR(factoryv1alpha1.PhaseNeedsHuman)
			meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: factoryv1alpha1.ConditionNeedsHuman,
				Status: metav1.ConditionTrue, Reason: factoryv1alpha1.ReasonGaveUp, Message: "failed"})
			addRun(7, status)
			reconcileRun(7)
			run := getRun(7)
			Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhaseDone))
			Expect(meta.FindStatusCondition(run.Status.Conditions, factoryv1alpha1.ConditionNeedsHuman)).To(BeNil())
			Expect(gh.unlabeled).To(Equal([]string{NeedsHumanLabel}))
		})
	})

	Describe("a run that needs a human", func() {
		waiting := func(reason, message string) factoryv1alpha1.FactoryRunStatus {
			s := coding(testSession, "task-0", time.Now())
			s.Phase = factoryv1alpha1.PhaseNeedsHuman
			s.Attempt = 3
			s.Conditions = []metav1.Condition{{Type: factoryv1alpha1.ConditionNeedsHuman, Status: metav1.ConditionTrue,
				Reason: reason, Message: message, LastTransitionTime: metav1.Now()}}
			return s
		}
		annotateRetry := func() {
			run := getRun(7)
			run.Annotations = map[string]string{factoryv1alpha1.RetryAnnotation: "now"}
			Expect(k8sClient.Update(ctx, run)).To(Succeed())
		}

		It("waits while a question is labeled needs-human", func() {
			gh.issueLabels = []string{testLabel, NeedsHumanLabel}
			addRun(7, waiting(factoryv1alpha1.ReasonBlocked, "Which flag name?"))
			Expect(reconcileRun(7).RequeueAfter).To(Equal(waitForReview))
			Expect(getRun(7).Status.Phase).To(Equal(factoryv1alpha1.PhaseNeedsHuman))
		})

		It("sends the updated issue once needs-human is removed", func() {
			gh.issueLabels = []string{testLabel}
			addRun(7, waiting(factoryv1alpha1.ReasonBlocked, "Which flag name?"))
			reconcileRun(7)
			run := getRun(7)
			Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhaseCoding))
			Expect(run.Status.Attempt).To(Equal(int32(3))) // a question isn't a failure
			Expect(meta.FindStatusCondition(run.Status.Conditions, factoryv1alpha1.ConditionNeedsHuman)).To(BeNil())
			Expect(agents.sent[0]).To(ContainSubstring("A human answered your question"))
			Expect(agents.sent[0]).To(ContainSubstring("Issue #7: " + testTitle))
		})

		It("ignores label removal after giving up", func() {
			gh.issueLabels = []string{testLabel}
			addRun(7, waiting(factoryv1alpha1.ReasonGaveUp, "check failed"))
			reconcileRun(7)
			Expect(getRun(7).Status.Phase).To(Equal(factoryv1alpha1.PhaseNeedsHuman))
			Expect(agents.sent).To(BeEmpty())
		})

		It("retries on the annotation, with the count reset", func() {
			addRun(7, waiting(factoryv1alpha1.ReasonGaveUp, `The required check "test" failed on `+testCommit))
			annotateRetry()
			reconcileRun(7)
			run := getRun(7)
			Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhaseCoding))
			Expect(run.Status.Attempt).To(Equal(int32(1)))
			Expect(run.Annotations).NotTo(HaveKey(factoryv1alpha1.RetryAnnotation))
			Expect(gh.unlabeled).To(Equal([]string{NeedsHumanLabel}))
			Expect(agents.sent[0]).To(ContainSubstring("asked you to try again"))
			Expect(agents.sent[0]).To(ContainSubstring(`The required check "test" failed on ` + testCommit))
		})

		It("resumes a question on the annotation", func() {
			addRun(7, waiting(factoryv1alpha1.ReasonBlocked, "Which flag name?"))
			annotateRetry()
			reconcileRun(7)
			Expect(getRun(7).Status.Attempt).To(Equal(int32(1)))
			Expect(agents.sent[0]).To(ContainSubstring("A human answered your question"))
		})

		It("ignores the annotation on a run that doesn't need a human", func() {
			addRun(7, coding(testSession, "task-0", time.Now()))
			annotateRetry()
			reconcileRun(7)
			run := getRun(7)
			Expect(run.Annotations).NotTo(HaveKey(factoryv1alpha1.RetryAnnotation))
			Expect(run.Status.Attempt).To(Equal(int32(1)))
			Expect(agents.sent).To(BeEmpty())
		})
	})

	Describe("ending a run", func() {
		It("deletes the session of a cancelled run", func() {
			run := addRun(7, coding(testSession, "task-1", time.Now()))
			controllerutil.AddFinalizer(run, SessionFinalizer)
			Expect(k8sClient.Update(ctx, run)).To(Succeed())
			run.Status.Phase = factoryv1alpha1.PhaseCancelled
			Expect(k8sClient.Status().Update(ctx, run)).To(Succeed())

			reconcileRun(7)
			Expect(agents.deleted).To(Equal([]string{testSession}))
			run = getRun(7)
			Expect(run.Status.SessionID).To(BeEmpty())
			Expect(run.Finalizers).NotTo(ContainElement(SessionFinalizer))
		})

		It("deletes the session before a deleted run goes", func() {
			run := addRun(7, coding(testSession, "task-1", time.Now()))
			controllerutil.AddFinalizer(run, SessionFinalizer)
			Expect(k8sClient.Update(ctx, run)).To(Succeed())
			Expect(k8sClient.Delete(ctx, run)).To(Succeed())

			reconcileRun(7)
			Expect(agents.deleted).To(Equal([]string{testSession}))
			err := k8sClient.Get(ctx, runKey(7), &factoryv1alpha1.FactoryRun{})
			Expect(err).To(MatchError(ContainSubstring("not found")))
		})
	})
})
