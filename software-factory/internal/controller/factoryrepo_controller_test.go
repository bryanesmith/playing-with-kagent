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
	"k8s.io/apimachinery/pkg/types"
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
}

var _ githubapp.Client = (*fakeGitHub)(nil)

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
	})

	reconcileWith := func(gh *fakeGitHub) (reconcile.Result, *metav1.Condition) {
		r := &FactoryRepoReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), GitHub: gh, PollInterval: time.Minute}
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
		Entry("factory label missing", &fakeGitHub{noLabels: map[string]bool{"factory": true}},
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
			r := &FactoryRepoReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), GitHub: gh}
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

	It("ignores a deleted FactoryRepo", func() {
		r := &FactoryRepoReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), GitHub: &fakeGitHub{}}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: "missing"}})
		Expect(err).NotTo(HaveOccurred())
	})
})
