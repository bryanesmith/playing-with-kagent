package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// FactoryRunSpec identifies the issue a run works on. It can't be changed.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type FactoryRunSpec struct {
	// repoRef is the name of the FactoryRepo in the same namespace.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	RepoRef string `json:"repoRef"`

	// issue is the GitHub issue number.
	// +required
	// +kubebuilder:validation:Minimum=1
	Issue int32 `json:"issue"`
}

// Phase is where a run is in its lifecycle.
// +kubebuilder:validation:Enum=Pending;Coding;AwaitingCI;InReview;Done;NeedsHuman;Cancelled
type Phase string

const (
	// PhasePending: waiting for a free slot (maxConcurrentRuns).
	PhasePending Phase = "Pending"
	// PhaseCoding: the agent is working on an attempt.
	PhaseCoding Phase = "Coding"
	// PhaseAwaitingCI: the pull request is open and required checks are running.
	PhaseAwaitingCI Phase = "AwaitingCI"
	// PhaseInReview: checks passed; waiting for a human to approve and merge.
	PhaseInReview Phase = "InReview"
	// PhaseDone: the pull request merged.
	PhaseDone Phase = "Done"
	// PhaseNeedsHuman: the agent asked a question, or the run gave up.
	PhaseNeedsHuman Phase = "NeedsHuman"
	// PhaseCancelled: the label was removed or the pull request was closed.
	PhaseCancelled Phase = "Cancelled"
)

// RetryAnnotation on a NeedsHuman run starts a new attempt in the same
// session and resets the attempt count. The operator removes it.
const RetryAnnotation = "factory.bryanesmith.github.io/retry"

// ConditionCancelled is True when a run is Cancelled; its reason says why.
const ConditionCancelled = "Cancelled"

// ReasonNotLabeled: the issue was closed or lost the label. Labeling it
// again restarts the run.
const ReasonNotLabeled = "NotLabeled"

// ReasonPullRequestClosed: the pull request was closed without merging.
const ReasonPullRequestClosed = "PullRequestClosed"

// ConditionAgentDone is True when the agent finished an attempt and reported
// "done"; the message is the pull request title.
const ConditionAgentDone = "AgentDone"

// ConditionNeedsHuman is True in phase NeedsHuman; its reason says why.
const ConditionNeedsHuman = "NeedsHuman"

// Reasons for the AgentDone and NeedsHuman conditions.
const (
	ReasonDone    = "Done"
	ReasonBlocked = "Blocked" // the agent asked a question (the message)
	ReasonGaveUp  = "GaveUp"  // the attempt failed (the message says how)
)

// FactoryRunStatus is the observed state of a FactoryRun.
type FactoryRunStatus struct {
	// phase is where the run is in its lifecycle.
	// +optional
	Phase Phase `json:"phase,omitempty"`

	// attempt is the current attempt, from 1 up to maxAttempts.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Attempt int32 `json:"attempt,omitempty"`

	// sessionID is the kagent session, for troubleshooting.
	// +optional
	SessionID string `json:"sessionID,omitempty"`

	// taskID is the A2A task of the current attempt's message.
	// +optional
	TaskID string `json:"taskID,omitempty"`

	// attemptStartTime is when the current attempt started; it times out
	// after attemptTimeout.
	// +optional
	AttemptStartTime *metav1.Time `json:"attemptStartTime,omitempty"`

	// branch is the branch the agent pushes to, e.g. factory/42.
	// +optional
	Branch string `json:"branch,omitempty"`

	// commitSHA is the branch's head commit when the agent last reported
	// done; required checks run on it. A retry must push a new one.
	// +optional
	CommitSHA string `json:"commitSHA,omitempty"`

	// pullRequest is the pull request number, once opened.
	// +optional
	PullRequest int32 `json:"pullRequest,omitempty"`

	// conditions give details, e.g. why a run needs a human.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=factoryruns,shortName=frun,categories=factory
// +kubebuilder:printcolumn:name="Repo",type=string,JSONPath=`.spec.repoRef`
// +kubebuilder:printcolumn:name="Issue",type=integer,JSONPath=`.spec.issue`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Attempt",type=integer,JSONPath=`.status.attempt`
// +kubebuilder:printcolumn:name="PR",type=integer,JSONPath=`.status.pullRequest`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.status=="True")].reason`
// +kubebuilder:printcolumn:name="Commit",type=string,JSONPath=`.status.commitSHA`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// FactoryRun is the factory's work on one issue. Created by the operator.
type FactoryRun struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec FactoryRunSpec `json:"spec"`

	// +optional
	Status FactoryRunStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// FactoryRunList contains a list of FactoryRun.
type FactoryRunList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []FactoryRun `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &FactoryRun{}, &FactoryRunList{})
		return nil
	})
}
