package controller

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	factoryv1alpha1 "github.com/bryanesmith/playing-with-kagent/software-factory/api/v1alpha1"
)

// Shared kagent resources, installed by the Helm chart.
const (
	AgentTemplateName = "factory-coder"
	HarnessName       = "claude-default"
	kagentAPIVersion  = "api.kagent.dev/v1alpha3"
	fieldOwner        = client.FieldOwner("factory-operator")
)

// errKagent marks a failure to write the repo's kagent resources.
var errKagent = errors.New("couldn't set up the repo's agent")

// refreshBefore is how long before expiry the git token is replaced.
// Tokens last 1 hour, so each is used for about 45 minutes.
const refreshBefore = 15 * time.Minute

// Names of a repo's kagent resources. All start with "factory-": the
// admission policy rejects anything else.
func agentName(repo string) string  { return "factory-" + repo }
func secretName(repo string) string { return "factory-" + repo + "-token" }

// +kubebuilder:rbac:groups="",resources=secrets,verbs=create;patch,namespace=kagent
// +kubebuilder:rbac:groups=api.kagent.dev,resources=agents;egresspolicies,verbs=create;patch,namespace=kagent

// syncKagent creates or updates the repo's token Secret, EgressPolicy and
// Agent. They're owned by the FactoryRepo, so they're deleted with it.
// Writes use server-side apply, which needs no read: the operator can't
// read Secrets.
func (r *FactoryRepoReconciler) syncKagent(ctx context.Context, repo *factoryv1alpha1.FactoryRepo) error {
	if err := r.syncToken(ctx, repo); err != nil {
		return err
	}

	policy := newKagentObject("EgressPolicy", agentName(repo.Name), repo)
	policy.Object["spec"] = map[string]any{
		"destinations": []any{map[string]any{
			"origin": "https://github.com",
			"authentication": map[string]any{
				"header":       "Authorization",
				"prefix":       "Basic ",
				"secretKeyRef": map[string]any{nameKey: secretName(repo.Name), "key": "credential"},
			},
		}},
	}
	if err := r.apply(ctx, repo, policy); err != nil {
		return err
	}

	agent := newKagentObject("Agent", agentName(repo.Name), repo)
	agent.Object["spec"] = map[string]any{
		"template":         map[string]any{"ref": nameRef(AgentTemplateName)},
		"harnessRef":       nameRef(HarnessName),
		"egressPolicyRefs": []any{nameRef(agentName(repo.Name))},
	}
	return r.apply(ctx, repo, agent)
}

// syncToken writes a new git token to the repo's Secret when the current one
// is missing or expires within refreshBefore. Expiry times are kept in
// memory, so after a restart each repo gets a new token.
func (r *FactoryRepoReconciler) syncToken(ctx context.Context, repo *factoryv1alpha1.FactoryRepo) error {
	key := client.ObjectKeyFromObject(repo)
	r.mu.Lock()
	expires, ok := r.tokenExpiry[key]
	r.mu.Unlock()
	if ok && time.Until(expires) > refreshBefore {
		return nil
	}

	tok, err := r.GitHub.GitToken(ctx, repo.Spec.Repo)
	if err != nil {
		return err
	}
	// The egress gateway sends "Basic <credential>" to github.com.
	credential := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok.Value))
	secret := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   childMetadata(secretName(repo.Name), repo),
		"type":       "Opaque",
		"data":       map[string]any{"credential": base64.StdEncoding.EncodeToString([]byte(credential))},
	}}
	if err := r.apply(ctx, repo, secret); err != nil {
		return err
	}

	r.mu.Lock()
	if r.tokenExpiry == nil {
		r.tokenExpiry = map[client.ObjectKey]time.Time{}
	}
	r.tokenExpiry[key] = tok.ExpiresAt
	r.mu.Unlock()
	logf.FromContext(ctx).Info("Refreshed git token", "secret", secretName(repo.Name), "expires", tok.ExpiresAt)
	return nil
}

// apply makes obj a child of repo and server-side applies it.
func (r *FactoryRepoReconciler) apply(ctx context.Context, repo *factoryv1alpha1.FactoryRepo,
	obj *unstructured.Unstructured) error {
	if err := controllerutil.SetControllerReference(repo, obj, r.Scheme); err != nil {
		return err
	}
	if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj), fieldOwner, client.ForceOwnership); err != nil {
		return fmt.Errorf("%w: apply %s %s: %w", errKagent, obj.GetKind(), obj.GetName(), err)
	}
	return nil
}

func newKagentObject(kind, name string, repo *factoryv1alpha1.FactoryRepo) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": kagentAPIVersion,
		"kind":       kind,
		"metadata":   childMetadata(name, repo),
	}}
}

// nameKey is the field that names a referenced or new object.
const nameKey = "name"

func nameRef(name string) map[string]any { return map[string]any{nameKey: name} }

func childMetadata(name string, repo *factoryv1alpha1.FactoryRepo) map[string]any {
	return map[string]any{
		nameKey:     name,
		"namespace": repo.Namespace,
		"labels":    map[string]any{RepoLabel: repo.Name},
	}
}

func (r *FactoryRepoReconciler) forgetToken(key client.ObjectKey) {
	r.mu.Lock()
	delete(r.tokenExpiry, key)
	r.mu.Unlock()
}
