package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// FactoryRepoSpec defines a GitHub repo the factory works on.
type FactoryRepoSpec struct {
	// repo is the GitHub repo, as owner/name. It can't be changed.
	// +required
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`
	// +kubebuilder:validation:MaxLength=140
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="repo is immutable"
	Repo string `json:"repo"`

	// baseBranch is the branch pull requests target.
	// +optional
	// +kubebuilder:default=main
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	BaseBranch string `json:"baseBranch,omitempty"`

	// label is the issue label that opts an issue in.
	// +optional
	// +kubebuilder:default=factory
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=50
	Label string `json:"label,omitempty"`

	// maxConcurrentRuns is the most runs in progress at once for this repo.
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	MaxConcurrentRuns int32 `json:"maxConcurrentRuns,omitempty"`
}

// ConditionReady is True when the repo is set up for the factory.
const ConditionReady = "Ready"

// Reasons for the Ready condition.
const (
	ReasonSetUp               = "SetUp"
	ReasonAppNotInstalled     = "AppNotInstalled"
	ReasonBaseBranchNotFound  = "BaseBranchNotFound"
	ReasonLabelMissing        = "LabelMissing"
	ReasonApprovalNotRequired = "ApprovalNotRequired"
	ReasonAuthFailed          = "AuthFailed"
	ReasonGitHubUnavailable   = "GitHubUnavailable"
	ReasonKagentSetupFailed   = "KagentSetupFailed"
)

// FactoryRepoStatus is the observed state of a FactoryRepo.
type FactoryRepoStatus struct {
	// conditions: Ready is True when the repo is set up and polling works.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// lastPollTime is when GitHub was last polled for labeled issues.
	// +optional
	LastPollTime *metav1.Time `json:"lastPollTime,omitempty"`

	// activeRuns is the number of runs in progress.
	// +optional
	ActiveRuns int32 `json:"activeRuns,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=factoryrepos,shortName=frepo,categories=factory
// +kubebuilder:printcolumn:name="Repo",type=string,JSONPath=`.spec.repo`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Active",type=integer,JSONPath=`.status.activeRuns`
// +kubebuilder:printcolumn:name="Last Poll",type=date,JSONPath=`.status.lastPollTime`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// FactoryRepo is a GitHub repo the factory works on. One per repo.
// Its name is a label value on its runs, so it's limited to 63 characters.
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="name must be at most 63 characters"
type FactoryRepo struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec FactoryRepoSpec `json:"spec"`

	// +optional
	Status FactoryRepoStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// FactoryRepoList contains a list of FactoryRepo.
type FactoryRepoList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []FactoryRepo `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &FactoryRepo{}, &FactoryRepoList{})
		return nil
	})
}
