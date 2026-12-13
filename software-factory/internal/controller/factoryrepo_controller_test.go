package controller

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	factoryv1alpha1 "github.com/bryanesmith/playing-with-kagent/software-factory/api/v1alpha1"
	"github.com/bryanesmith/playing-with-kagent/software-factory/internal/githubapp"
)

// fakeGitHub is a githubapp.Client for one repo, set up correctly by default.
type fakeGitHub struct {
	notInstalled bool
	noBranch     bool
	noLabels     map[string]bool
	autoMerge    bool
	approvals    int
	err          error // returned by every call

	issues    []githubapp.Issue
	etag      string // served with the issue list; empty: no ETag
	listErr   error
	sentETags []string // ETags the client sent, one per list call

	tokenTTL  time.Duration // how long minted git tokens last; 0 means 1 hour
	gitTokens int           // git tokens minted

	ahead        int // commits on the run's branch
	openedPRs    []githubapp.NewPullRequest
	autoMerged   []int                 // pull requests auto-merge was turned on for
	autoMergeErr error                 // returned by EnableAutoMerge
	pr           githubapp.PullRequest // returned by PullRequest
	checks       githubapp.Checks      // returned by Checks
	issueLabels  []string              // labels of the issue returned by Issue
	comments     []string              // comments posted
	labeled      []string              // labels added
	unlabeled    []string              // labels removed
}

func (f *fakeGitHub) Comment(_ context.Context, _ string, _ int, body string) error {
	f.comments = append(f.comments, body)
	return f.err
}

func (f *fakeGitHub) AddLabel(_ context.Context, _ string, _ int, label string) error {
	f.labeled = append(f.labeled, label)
	return f.err
}

func (f *fakeGitHub) RemoveLabel(_ context.Context, _ string, _ int, label string) error {
	f.unlabeled = append(f.unlabeled, label)
	return f.err
}

func (f *fakeGitHub) CommitsAhead(context.Context, string, string, string) (int, error) {
	return f.ahead, f.err
}

func (f *fakeGitHub) OpenPullRequest(_ context.Context, _ string, pr githubapp.NewPullRequest) (int, error) {
	f.openedPRs = append(f.openedPRs, pr)
	return 12, f.err
}

func (f *fakeGitHub) EnableAutoMerge(_ context.Context, _ string, number int) error {
	f.autoMerged = append(f.autoMerged, number)
	return f.autoMergeErr
}

func (f *fakeGitHub) PullRequest(context.Context, string, int) (githubapp.PullRequest, error) {
	return f.pr, f.err
}

func (f *fakeGitHub) Checks(context.Context, string, string, string) (githubapp.Checks, error) {
	return f.checks, f.err
}

var _ githubapp.Client = (*fakeGitHub)(nil)

// testTitle is the fake issue's title, which the fake agent reuses for its PR.
const testTitle = "Add a flag"

// kagentObject returns an empty kagent object of the kind, for Get and DeleteAllOf.
func kagentObject(kind string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(kagentAPIVersion)
	u.SetKind(kind)
	return u
}

func (f *fakeGitHub) Installed(context.Context, string) (bool, error) {
	return !f.notInstalled, f.err
}

func (f *fakeGitHub) Repository(context.Context, string) (githubapp.Repository, error) {
	return githubapp.Repository{AllowAutoMerge: f.autoMerge}, f.err
}

func (f *fakeGitHub) BranchExists(context.Context, string, string) (bool, error) {
	return !f.noBranch, f.err
}

func (f *fakeGitHub) RequiredApprovals(context.Context, string, string) (int, error) {
	return f.approvals, f.err
}

func (f *fakeGitHub) LabelExists(_ context.Context, _, label string) (bool, error) {
	return !f.noLabels[label], f.err
}

func (f *fakeGitHub) GitToken(context.Context, string) (githubapp.Token, error) {
	if f.err != nil {
		return githubapp.Token{}, f.err
	}
	f.gitTokens++
	ttl := f.tokenTTL
	if ttl == 0 {
		ttl = time.Hour
	}
	return githubapp.Token{Value: fmt.Sprintf("ghs_%d", f.gitTokens), ExpiresAt: time.Now().Add(ttl)}, nil
}

func (f *fakeGitHub) Issue(_ context.Context, _ string, number int) (githubapp.Issue, error) {
	return githubapp.Issue{Number: number, Title: testTitle, Body: "Details", Labels: f.issueLabels}, f.err
}

func (f *fakeGitHub) Bot(context.Context, string) (githubapp.Bot, error) {
	return githubapp.Bot{Name: "factory[bot]", Email: "1+factory[bot]@users.noreply.github.com"}, f.err
}

func (f *fakeGitHub) ListLabeledIssues(_ context.Context, _, _, etag string) ([]githubapp.Issue, string, error) {
	f.sentETags = append(f.sentETags, etag)
	if f.err != nil || f.listErr != nil {
		return nil, "", errors.Join(f.err, f.listErr)
	}
	if etag != "" && etag == f.etag {
		return nil, etag, githubapp.ErrNotModified
	}
	return f.issues, f.etag, nil
}

var _ = Describe("FactoryRepo Controller", func() {
	const namespace = "default"
	var name types.NamespacedName
	var recorder *events.FakeRecorder // the last reconcile's events

	newReconciler := func(gh *fakeGitHub) *FactoryRepoReconciler {
		recorder = events.NewFakeRecorder(100)
		return &FactoryRepoReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: recorder,
			GitHub: gh, PollInterval: time.Minute}
	}
	// recorded returns the events recorded since the last reconcile started.
	recorded := func() []string {
		var got []string
		for len(recorder.Events) > 0 {
			got = append(got, <-recorder.Events)
		}
		return got
	}

	BeforeEach(func() {
		name = types.NamespacedName{Namespace: namespace, Name: fmt.Sprintf("repo-%d", time.Now().UnixNano())}
		Expect(k8sClient.Create(ctx, &factoryv1alpha1.FactoryRepo{
			ObjectMeta: metav1.ObjectMeta{Name: name.Name, Namespace: namespace},
			Spec:       factoryv1alpha1.FactoryRepoSpec{Repo: "owner/my-app"},
		})).To(Succeed())
	})

	AfterEach(func() {
		repo := &factoryv1alpha1.FactoryRepo{}
		Expect(k8sClient.Get(ctx, name, repo)).To(Succeed())
		Expect(k8sClient.Delete(ctx, repo)).To(Succeed())
		// envtest has no garbage collector, so delete the repo's children too.
		for _, child := range []client.Object{&factoryv1alpha1.FactoryRun{}, &corev1.Secret{},
			kagentObject("Agent"), kagentObject("EgressPolicy")} {
			Expect(k8sClient.DeleteAllOf(ctx, child, client.InNamespace(namespace),
				client.MatchingLabels{RepoLabel: name.Name})).To(Succeed())
		}
	})

	reconcileWith := func(gh *fakeGitHub) (reconcile.Result, *metav1.Condition) {
		r := newReconciler(gh)
		result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: name})
		Expect(err).NotTo(HaveOccurred())
		repo := &factoryv1alpha1.FactoryRepo{}
		Expect(k8sClient.Get(ctx, name, repo)).To(Succeed())
		return result, meta.FindStatusCondition(repo.Status.Conditions, factoryv1alpha1.ConditionReady)
	}

	DescribeTable("sets Ready from the setup checks",
		func(gh *fakeGitHub, status metav1.ConditionStatus, reason string) {
			result, ready := reconcileWith(gh)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(status))
			Expect(ready.Reason).To(Equal(reason))
			Expect(ready.Message).NotTo(BeEmpty())
			Expect(result.RequeueAfter).To(Equal(time.Minute))
		},
		Entry("all set up", &fakeGitHub{}, metav1.ConditionTrue, factoryv1alpha1.ReasonSetUp),
		Entry("auto-merge with a required approval", &fakeGitHub{autoMerge: true, approvals: 1},
			metav1.ConditionTrue, factoryv1alpha1.ReasonSetUp),
		Entry("App not installed", &fakeGitHub{notInstalled: true},
			metav1.ConditionFalse, factoryv1alpha1.ReasonAppNotInstalled),
		Entry("base branch missing", &fakeGitHub{noBranch: true},
			metav1.ConditionFalse, factoryv1alpha1.ReasonBaseBranchNotFound),
		Entry("factory label missing", &fakeGitHub{noLabels: map[string]bool{testLabel: true}},
			metav1.ConditionFalse, factoryv1alpha1.ReasonLabelMissing),
		Entry("needs-human label missing", &fakeGitHub{noLabels: map[string]bool{NeedsHumanLabel: true}},
			metav1.ConditionFalse, factoryv1alpha1.ReasonLabelMissing),
		Entry("auto-merge without a required approval", &fakeGitHub{autoMerge: true},
			metav1.ConditionFalse, factoryv1alpha1.ReasonApprovalNotRequired),
		Entry("auth fails", &fakeGitHub{err: fmt.Errorf("mint token: %w", githubapp.ErrAuth)},
			metav1.ConditionFalse, factoryv1alpha1.ReasonAuthFailed),
		Entry("GitHub is down", &fakeGitHub{err: errors.New("502 Bad Gateway")},
			metav1.ConditionFalse, factoryv1alpha1.ReasonGitHubUnavailable),
	)

	It("records the generation it checked and recovers once fixed", func() {
		_, ready := reconcileWith(&fakeGitHub{notInstalled: true})
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.ObservedGeneration).To(Equal(int64(1)))

		_, ready = reconcileWith(&fakeGitHub{})
		Expect(ready.Status).To(Equal(metav1.ConditionTrue))
	})

	It("records an event only when Ready changes", func() {
		reconcileWith(&fakeGitHub{notInstalled: true})
		Expect(recorded()).To(ConsistOf(HavePrefix("Warning AppNotInstalled ")))
		reconcileWith(&fakeGitHub{notInstalled: true})
		Expect(recorded()).To(BeEmpty())
		reconcileWith(&fakeGitHub{})
		Expect(recorded()).To(ConsistOf("Normal SetUp The repo is set up"))
	})

	Describe("polling", func() {
		getRepo := func() *factoryv1alpha1.FactoryRepo {
			repo := &factoryv1alpha1.FactoryRepo{}
			Expect(k8sClient.Get(ctx, name, repo)).To(Succeed())
			return repo
		}

		It("polls a Ready repo and sets lastPollTime", func() {
			gh := &fakeGitHub{}
			_, ready := reconcileWith(gh)
			Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			Expect(gh.sentETags).To(HaveLen(1))
			Expect(getRepo().Status.LastPollTime).NotTo(BeNil())
		})

		It("doesn't poll a repo that isn't Ready", func() {
			gh := &fakeGitHub{notInstalled: true}
			reconcileWith(gh)
			Expect(gh.sentETags).To(BeEmpty())
			Expect(getRepo().Status.LastPollTime).To(BeNil())
		})

		It("reports a failed poll as not Ready", func() {
			_, ready := reconcileWith(&fakeGitHub{listErr: errors.New("502 Bad Gateway")})
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(factoryv1alpha1.ReasonGitHubUnavailable))
			Expect(getRepo().Status.LastPollTime).To(BeNil())
		})

		It("sends the last ETag and reuses the last list when unchanged", func() {
			issues := []githubapp.Issue{{Number: 7, Title: "Add a flag"}}
			gh := &fakeGitHub{issues: issues, etag: `"v1"`}
			r := newReconciler(gh)
			spec := &getRepo().Spec

			got, err := r.poll(ctx, name, spec)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(issues))

			got, err = r.poll(ctx, name, spec)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(issues))
			Expect(gh.sentETags).To(Equal([]string{"", `"v1"`}))

			By("starting over when the label changes")
			spec.Label = "other"
			_, err = r.poll(ctx, name, spec)
			Expect(err).NotTo(HaveOccurred())
			Expect(gh.sentETags[2]).To(BeEmpty())

			By("forgetting a deleted repo")
			r.forgetPoll(name)
			_, err = r.poll(ctx, name, spec)
			Expect(err).NotTo(HaveOccurred())
			Expect(gh.sentETags[3]).To(BeEmpty())
		})
	})

	Describe("runs", func() {
		listRuns := func() []factoryv1alpha1.FactoryRun {
			var runs factoryv1alpha1.FactoryRunList
			Expect(k8sClient.List(ctx, &runs, client.InNamespace(namespace),
				client.MatchingLabels{RepoLabel: name.Name})).To(Succeed())
			return runs.Items
		}
		activeRuns := func() int32 {
			repo := &factoryv1alpha1.FactoryRepo{}
			Expect(k8sClient.Get(ctx, name, repo)).To(Succeed())
			return repo.Status.ActiveRuns
		}
		runName := func(issue int32) string { return fmt.Sprintf("%s-%d", name.Name, issue) }
		getRun := func(issue int32) *factoryv1alpha1.FactoryRun {
			run := &factoryv1alpha1.FactoryRun{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: runName(issue)}, run)).To(Succeed())
			return run
		}
		// addRunWith creates a run for the repo with the given status.
		addRunWith := func(issue int32, status factoryv1alpha1.FactoryRunStatus) {
			run := &factoryv1alpha1.FactoryRun{
				ObjectMeta: metav1.ObjectMeta{Name: runName(issue), Namespace: namespace,
					Labels: map[string]string{RepoLabel: name.Name}},
				Spec: factoryv1alpha1.FactoryRunSpec{RepoRef: name.Name, Issue: issue},
			}
			Expect(k8sClient.Create(ctx, run)).To(Succeed())
			if status.Phase != "" {
				run.Status = status
				Expect(k8sClient.Status().Update(ctx, run)).To(Succeed())
			}
		}
		addRun := func(issue int32, phase factoryv1alpha1.Phase) {
			addRunWith(issue, factoryv1alpha1.FactoryRunStatus{Phase: phase})
		}
		cancelled := func(reason string) factoryv1alpha1.FactoryRunStatus {
			return factoryv1alpha1.FactoryRunStatus{Phase: factoryv1alpha1.PhaseCancelled, Attempt: 2,
				Conditions: []metav1.Condition{{Type: factoryv1alpha1.ConditionCancelled, Status: metav1.ConditionTrue,
					Reason: reason, Message: "cancelled", LastTransitionTime: metav1.Now()}}}
		}

		It("creates a Pending run for each labeled issue", func() {
			reconcileWith(&fakeGitHub{issues: []githubapp.Issue{{Number: 7}, {Number: 9}}})
			Expect(recorded()).To(ContainElements(
				"Normal RunCreated Created run "+runName(7)+" for issue #7",
				"Normal RunCreated Created run "+runName(9)+" for issue #9"))

			runs := listRuns()
			Expect(runs).To(HaveLen(2))
			for _, run := range runs {
				Expect(run.Name).To(Equal(fmt.Sprintf("%s-%d", name.Name, run.Spec.Issue)))
				Expect(run.Spec.RepoRef).To(Equal(name.Name))
				Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhasePending))
				Expect(run.OwnerReferences).To(HaveLen(1))
				Expect(run.OwnerReferences[0].Name).To(Equal(name.Name))
				Expect(*run.OwnerReferences[0].Controller).To(BeTrue())
			}
			Expect(activeRuns()).To(BeZero())
		})

		It("doesn't create a second run for an issue", func() {
			addRun(7, factoryv1alpha1.PhaseDone)
			reconcileWith(&fakeGitHub{issues: []githubapp.Issue{{Number: 7}}})
			runs := listRuns()
			Expect(runs).To(HaveLen(1))
			Expect(runs[0].Status.Phase).To(Equal(factoryv1alpha1.PhaseDone))
		})

		It("doesn't create runs for a repo that isn't Ready", func() {
			reconcileWith(&fakeGitHub{noBranch: true, issues: []githubapp.Issue{{Number: 7}}})
			Expect(listRuns()).To(BeEmpty())
		})

		It("sets Pending on a run without a phase", func() {
			addRun(7, "")
			reconcileWith(&fakeGitHub{})
			Expect(listRuns()[0].Status.Phase).To(Equal(factoryv1alpha1.PhasePending))
		})

		It("cancels runs whose issue is no longer labeled, except InReview", func() {
			addRun(1, factoryv1alpha1.PhasePending)
			addRun(2, factoryv1alpha1.PhaseCoding)
			addRun(3, factoryv1alpha1.PhaseAwaitingCI)
			addRun(4, factoryv1alpha1.PhaseNeedsHuman)
			addRun(5, factoryv1alpha1.PhaseInReview)
			addRun(6, factoryv1alpha1.PhaseDone)
			addRun(7, factoryv1alpha1.PhaseCoding) // still labeled

			reconcileWith(&fakeGitHub{issues: []githubapp.Issue{{Number: 7}}})

			for _, issue := range []int32{1, 2, 3, 4} {
				run := getRun(issue)
				Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhaseCancelled), "issue %d", issue)
				c := meta.FindStatusCondition(run.Status.Conditions, factoryv1alpha1.ConditionCancelled)
				Expect(c).NotTo(BeNil())
				Expect(c.Reason).To(Equal(factoryv1alpha1.ReasonNotLabeled))
			}
			Expect(recorded()).To(ContainElement("Normal NotLabeled Cancelled: issue #1 is closed or no longer labeled"))
			Expect(getRun(5).Status.Phase).To(Equal(factoryv1alpha1.PhaseInReview))
			Expect(getRun(6).Status.Phase).To(Equal(factoryv1alpha1.PhaseDone))
			Expect(getRun(7).Status.Phase).To(Equal(factoryv1alpha1.PhaseCoding))
			Expect(activeRuns()).To(Equal(int32(1)))
		})

		It("clears a question when it cancels a run", func() {
			addRunWith(4, factoryv1alpha1.FactoryRunStatus{
				Phase: factoryv1alpha1.PhaseNeedsHuman,
				Conditions: []metav1.Condition{{
					Type: factoryv1alpha1.ConditionNeedsHuman, Status: metav1.ConditionTrue,
					Reason: factoryv1alpha1.ReasonBlocked, Message: "Which color?",
					LastTransitionTime: metav1.Now(),
				}},
			})

			reconcileWith(&fakeGitHub{})

			run := getRun(4)
			Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhaseCancelled))
			Expect(meta.FindStatusCondition(run.Status.Conditions, factoryv1alpha1.ConditionNeedsHuman)).To(BeNil())
		})

		It("doesn't cancel runs when the poll fails", func() {
			addRun(1, factoryv1alpha1.PhaseCoding)
			reconcileWith(&fakeGitHub{listErr: errors.New("502 Bad Gateway")})
			Expect(getRun(1).Status.Phase).To(Equal(factoryv1alpha1.PhaseCoding))
		})

		It("restarts a run cancelled as NotLabeled when its issue is labeled again", func() {
			addRunWith(1, cancelled(factoryv1alpha1.ReasonNotLabeled))
			reconcileWith(&fakeGitHub{issues: []githubapp.Issue{{Number: 1}}})
			Expect(recorded()).To(ContainElement("Normal Restarted Restarted: issue #1 is labeled again"))
			run := getRun(1)
			Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhasePending))
			Expect(run.Status.Attempt).To(BeZero())
			Expect(run.Status.Conditions).To(BeEmpty())
		})

		It("doesn't restart a run cancelled for another reason while its issue keeps the label", func() {
			addRunWith(1, cancelled(factoryv1alpha1.ReasonPullRequestClosed))
			reconcileWith(&fakeGitHub{issues: []githubapp.Issue{{Number: 1}}})
			Expect(getRun(1).Status.Phase).To(Equal(factoryv1alpha1.PhaseCancelled))
		})

		It("restarts a run cancelled for another reason once its label is removed and re-added", func() {
			addRunWith(1, cancelled(factoryv1alpha1.ReasonPullRequestClosed))
			By("removing the label")
			reconcileWith(&fakeGitHub{})
			run := getRun(1)
			Expect(run.Status.Phase).To(Equal(factoryv1alpha1.PhaseCancelled))
			c := meta.FindStatusCondition(run.Status.Conditions, factoryv1alpha1.ConditionCancelled)
			Expect(c.Reason).To(Equal(factoryv1alpha1.ReasonNotLabeled))

			By("adding it again")
			reconcileWith(&fakeGitHub{issues: []githubapp.Issue{{Number: 1}}})
			Expect(getRun(1).Status.Phase).To(Equal(factoryv1alpha1.PhasePending))
		})

		It("counts runs that hold a slot in activeRuns", func() {
			addRun(1, factoryv1alpha1.PhaseCoding)
			addRun(2, factoryv1alpha1.PhaseAwaitingCI)
			addRun(3, factoryv1alpha1.PhaseInReview)
			addRun(4, factoryv1alpha1.PhaseNeedsHuman)
			addRun(5, factoryv1alpha1.PhaseDone)
			addRun(6, factoryv1alpha1.PhaseCancelled)
			addRun(7, factoryv1alpha1.PhasePending)

			By("even when the repo isn't Ready")
			reconcileWith(&fakeGitHub{notInstalled: true})
			Expect(activeRuns()).To(Equal(int32(2)))
		})
	})

	Describe("kagent resources", func() {
		get := func(obj client.Object, objName string) client.Object {
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: objName}, obj)).To(Succeed())
			return obj
		}
		expectOwned := func(obj client.Object) {
			Expect(obj.GetOwnerReferences()).To(HaveLen(1))
			Expect(obj.GetOwnerReferences()[0].Name).To(Equal(name.Name))
			Expect(obj.GetLabels()).To(HaveKeyWithValue(RepoLabel, name.Name))
		}

		It("creates the token Secret, EgressPolicy and Agent for a Ready repo", func() {
			_, ready := reconcileWith(&fakeGitHub{})
			Expect(ready.Status).To(Equal(metav1.ConditionTrue))

			secret := get(&corev1.Secret{}, "factory-"+name.Name+"-token").(*corev1.Secret)
			expectOwned(secret)
			// The gateway sends "Basic <credential>", where credential is base64 of user:token.
			Expect(secret.Data["credential"]).To(Equal(
				[]byte(base64.StdEncoding.EncodeToString([]byte("x-access-token:ghs_1")))))

			policy := get(kagentObject("EgressPolicy"), "factory-"+name.Name).(*unstructured.Unstructured)
			expectOwned(policy)
			dest, _, _ := unstructured.NestedSlice(policy.Object, "spec", "destinations")
			Expect(dest).To(HaveLen(1))
			Expect(dest[0]).To(HaveKeyWithValue("origin", "https://github.com"))

			agent := get(kagentObject("Agent"), "factory-"+name.Name).(*unstructured.Unstructured)
			expectOwned(agent)
			tmpl, _, _ := unstructured.NestedString(agent.Object, "spec", "template", "ref", "name")
			Expect(tmpl).To(Equal(AgentTemplateName))
			harness, _, _ := unstructured.NestedString(agent.Object, "spec", "harnessRef", "name")
			Expect(harness).To(Equal(HarnessName))
		})

		It("refreshes the git token only when it's about to expire", func() {
			gh := &fakeGitHub{}
			r := newReconciler(gh)
			for range 2 {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: name})
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(gh.gitTokens).To(Equal(1))

			gh.tokenTTL = 10 * time.Minute // within refreshBefore
			r.forgetToken(name)
			for range 2 {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: name})
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(gh.gitTokens).To(Equal(3))
			secret := get(&corev1.Secret{}, "factory-"+name.Name+"-token").(*corev1.Secret)
			Expect(secret.Data["credential"]).To(Equal(
				[]byte(base64.StdEncoding.EncodeToString([]byte("x-access-token:ghs_3")))))
		})

		It("creates nothing for a repo that isn't Ready", func() {
			gh := &fakeGitHub{noBranch: true}
			reconcileWith(gh)
			Expect(gh.gitTokens).To(BeZero())
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "factory-" + name.Name},
				kagentObject("Agent"))
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("reports a kagent failure as KagentSetupFailed", func() {
			ready := notReadyFromError(fmt.Errorf("%w: apply Agent x: boom", errKagent))
			Expect(ready.Reason).To(Equal(factoryv1alpha1.ReasonKagentSetupFailed))
		})
	})

	It("ignores a deleted FactoryRepo", func() {
		r := newReconciler(&fakeGitHub{})
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: "missing"}})
		Expect(err).NotTo(HaveOccurred())
	})
})
