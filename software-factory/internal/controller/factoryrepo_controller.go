package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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
// PollInterval and reports it in the Ready condition.
type FactoryRepoReconciler struct {
	client.Client
	Scheme       *runtime.Scheme
	GitHub       githubapp.Client
	PollInterval time.Duration
}

// +kubebuilder:rbac:groups=factory.bryanesmith.github.io,resources=factoryrepos,verbs=get;list;watch;create;update;patch;delete,namespace=kagent
// +kubebuilder:rbac:groups=factory.bryanesmith.github.io,resources=factoryrepos/status,verbs=get;update;patch,namespace=kagent
// +kubebuilder:rbac:groups=factory.bryanesmith.github.io,resources=factoryrepos/finalizers,verbs=update,namespace=kagent

// Reconcile runs the setup checks and updates the Ready condition.
func (r *FactoryRepoReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var repo factoryv1alpha1.FactoryRepo
	if err := r.Get(ctx, req.NamespacedName, &repo); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	ready := r.checkSetup(ctx, &repo.Spec)
	ready.ObservedGeneration = repo.Generation

	before := repo.Status.DeepCopy()
	meta.SetStatusCondition(&repo.Status.Conditions, ready)
	if !equality.Semantic.DeepEqual(before, &repo.Status) {
		if err := r.Status().Update(ctx, &repo); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("Ready changed", "status", ready.Status, "reason", ready.Reason, "message", ready.Message)
	}
	return ctrl.Result{RequeueAfter: r.PollInterval}, nil
}

// checkSetup returns the Ready condition: True, or False with the first
// problem found.
func (r *FactoryRepoReconciler) checkSetup(ctx context.Context, spec *factoryv1alpha1.FactoryRepoSpec) metav1.Condition {
	notReady := func(reason, format string, args ...any) metav1.Condition {
		return metav1.Condition{Type: factoryv1alpha1.ConditionReady, Status: metav1.ConditionFalse,
			Reason: reason, Message: fmt.Sprintf(format, args...)}
	}
	failed := func(err error) metav1.Condition {
		if errors.Is(err, githubapp.ErrAuth) {
			return notReady(factoryv1alpha1.ReasonAuthFailed, "%v", err)
		}
		return notReady(factoryv1alpha1.ReasonGitHubUnavailable, "%v", err)
	}

	installed, err := r.GitHub.Installed(ctx, spec.Repo)
	if err != nil {
		return failed(err)
	}
	if !installed {
		return notReady(factoryv1alpha1.ReasonAppNotInstalled, "The GitHub App is not installed on %s", spec.Repo)
	}

	ok, err := r.GitHub.BranchExists(ctx, spec.Repo, spec.BaseBranch)
	if err != nil {
		return failed(err)
	}
	if !ok {
		return notReady(factoryv1alpha1.ReasonBaseBranchNotFound, "Branch %q not found", spec.BaseBranch)
	}

	for _, label := range []string{spec.Label, NeedsHumanLabel} {
		ok, err := r.GitHub.LabelExists(ctx, spec.Repo, label)
		if err != nil {
			return failed(err)
		}
		if !ok {
			return notReady(factoryv1alpha1.ReasonLabelMissing, "Label %q not found", label)
		}
	}

	settings, err := r.GitHub.Repository(ctx, spec.Repo)
	if err != nil {
		return failed(err)
	}
	if settings.AllowAutoMerge {
		approvals, err := r.GitHub.RequiredApprovals(ctx, spec.Repo, spec.BaseBranch)
		if err != nil {
			return failed(err)
		}
		if approvals < 1 {
			return notReady(factoryv1alpha1.ReasonApprovalNotRequired,
				"Auto-merge is allowed, but no rule on %q requires an approval", spec.BaseBranch)
		}
	}

	return metav1.Condition{Type: factoryv1alpha1.ConditionReady, Status: metav1.ConditionTrue,
		Reason: factoryv1alpha1.ReasonSetUp, Message: "The repo is set up"}
}

// SetupWithManager sets up the controller with the Manager. Status updates
// don't trigger a reconcile; spec changes and the PollInterval timer do.
func (r *FactoryRepoReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&factoryv1alpha1.FactoryRepo{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("factoryrepo").
		Complete(r)
}
