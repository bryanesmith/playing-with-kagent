package agent

import (
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

func TestTaskFrom(t *testing.T) {
	reply := &a2a.Artifact{Parts: a2a.ContentParts{a2a.NewTextPart("part 1, "), a2a.NewTextPart("part 2")}}
	tests := []struct {
		name string
		task *a2a.Task
		want Task
	}{
		{"working", &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateWorking}},
			Task{State: "TASK_STATE_WORKING"}},
		{"completed", &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}, Artifacts: []*a2a.Artifact{reply}},
			Task{State: "TASK_STATE_COMPLETED", Done: true, Reply: "part 1, part 2"}},
		{"waiting for input", &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateInputRequired,
			Message: a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("which one?"))}},
			Task{State: "TASK_STATE_INPUT_REQUIRED", Done: true, Reply: "which one?"}},
		{"failed", &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateFailed}},
			Task{State: "TASK_STATE_FAILED", Ended: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := taskFrom(tt.task); got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}
