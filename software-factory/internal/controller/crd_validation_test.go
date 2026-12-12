package controller

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	factoryv1alpha1 "github.com/bryanesmith/playing-with-kagent/software-factory/api/v1alpha1"
)

// These tests check the CRD schemas generated from the API markers:
// defaults, validation and immutability, enforced by the API server.
var _ = Describe("CRD validation", func() {
	ctx := context.Background()

	newRepo := func(name, repo string) *factoryv1alpha1.FactoryRepo {
		return &factoryv1alpha1.FactoryRepo{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       factoryv1alpha1.FactoryRepoSpec{Repo: repo},
		}
	}
	newRun := func(name string, issue int32) *factoryv1alpha1.FactoryRun {
		return &factoryv1alpha1.FactoryRun{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       factoryv1alpha1.FactoryRunSpec{RepoRef: "my-app", Issue: issue},
		}
	}
	cleanup := func(obj client.Object) {
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed()) })
	}

	Context("FactoryRepo", func() {
		It("fills in defaults", func() {
			repo := newRepo("defaults", "owner/my-app")
			Expect(k8sClient.Create(ctx, repo)).To(Succeed())
			cleanup(repo)

			Expect(repo.Spec.BaseBranch).To(Equal("main"))
			Expect(repo.Spec.Label).To(Equal("factory"))
			Expect(repo.Spec.MaxConcurrentRuns).To(Equal(int32(1)))
		})

		DescribeTable("rejects an invalid repo",
			func(repo string) {
				Expect(k8sClient.Create(ctx, newRepo("bad-repo", repo))).NotTo(Succeed())
			},
			Entry("empty", ""),
			Entry("no owner", "my-app"),
			Entry("extra segment", "owner/my-app/extra"),
			Entry("URL", "https://github.com/owner/my-app"),
		)

		It("rejects a name over 63 characters", func() {
			Expect(k8sClient.Create(ctx, newRepo(strings.Repeat("a", 64), "owner/my-app"))).
				To(MatchError(ContainSubstring("at most 63 characters")))
		})

		It("rejects maxConcurrentRuns out of range", func() {
			repo := newRepo("bad-max", "owner/my-app")
			repo.Spec.MaxConcurrentRuns = 11
			Expect(k8sClient.Create(ctx, repo)).NotTo(Succeed())
		})

		It("doesn't allow changing repo", func() {
			repo := newRepo("immutable", "owner/my-app")
			Expect(k8sClient.Create(ctx, repo)).To(Succeed())
			cleanup(repo)

			repo.Spec.Repo = "owner/other"
			Expect(k8sClient.Update(ctx, repo)).To(MatchError(ContainSubstring("repo is immutable")))
		})

		It("allows changing other fields", func() {
			repo := newRepo("mutable", "owner/my-app")
			Expect(k8sClient.Create(ctx, repo)).To(Succeed())
			cleanup(repo)

			repo.Spec.MaxConcurrentRuns = 2
			Expect(k8sClient.Update(ctx, repo)).To(Succeed())
		})
	})

	Context("FactoryRun", func() {
		It("rejects issue 0", func() {
			Expect(k8sClient.Create(ctx, newRun("bad-issue", 0))).NotTo(Succeed())
		})

		It("doesn't allow changing the spec", func() {
			run := newRun("immutable", 42)
			Expect(k8sClient.Create(ctx, run)).To(Succeed())
			cleanup(run)

			run.Spec.Issue = 43
			Expect(k8sClient.Update(ctx, run)).To(MatchError(ContainSubstring("spec is immutable")))
		})

		It("accepts only known phases", func() {
			run := newRun("phase", 42)
			Expect(k8sClient.Create(ctx, run)).To(Succeed())
			cleanup(run)

			run.Status.Phase = factoryv1alpha1.PhaseCoding
			Expect(k8sClient.Status().Update(ctx, run)).To(Succeed())

			run.Status.Phase = "Merged"
			Expect(k8sClient.Status().Update(ctx, run)).NotTo(Succeed())
		})
	})
})
