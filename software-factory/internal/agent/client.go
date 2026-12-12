// Package agent runs the factory's coding agent through kagent: sessions
// through kagent's API, messages and tasks over A2A.
package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/kagent-dev/kagent/go/api/client"
	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/types"
)

// Client is what the FactoryRun controller needs from kagent.
type Client interface {
	// CreateSession starts a conversation with the Agent. requestID makes
	// retries safe: the same ID returns the same session.
	CreateSession(ctx context.Context, agent types.NamespacedName, requestID string) (string, error)
	// Send sends a message in the session without waiting for the reply, and
	// returns the task that tracks it.
	Send(ctx context.Context, sessionID, text string) (string, error)
	// Task returns the task's state, and the agent's reply once it's done.
	Task(ctx context.Context, sessionID, taskID string) (Task, error)
	// Cancel stops a running task, e.g. one that timed out.
	Cancel(ctx context.Context, sessionID, taskID string) error
	// DeleteSession stops and deletes the session. A missing session is not
	// an error.
	DeleteSession(ctx context.Context, sessionID string) error
}

// Task is an A2A task's state.
type Task struct {
	State string // e.g. TASK_STATE_WORKING
	Done  bool   // the agent finished its turn (completed, or waiting for input)
	Ended bool   // the task stopped without finishing (failed, canceled, rejected)
	Reply string // the agent's reply text, once Done
}

// Kagent is a Client for kagent's controller API.
type Kagent struct {
	api *client.APIClientSet
	gw  *client.GatewayClientSet
}

var _ Client = (*Kagent)(nil)

// NewKagent connects to kagent's controller, e.g.
// http://kagent-controller.kagent.svc:8083. userID partitions sessions.
func NewKagent(url, userID string) (*Kagent, error) {
	api, err := client.NewAPI(url, client.WithUserID(userID))
	if err != nil {
		return nil, fmt.Errorf("kagent API client: %w", err)
	}
	gw, err := client.NewGateway(url, client.WithUserID(userID))
	if err != nil {
		return nil, fmt.Errorf("kagent gateway client: %w", err)
	}
	return &Kagent{api: api, gw: gw}, nil
}

// CreateSession implements Client.
func (k *Kagent) CreateSession(ctx context.Context, agent types.NamespacedName, requestID string) (string, error) {
	resp, err := k.api.Session.CreateSession(ctx, &apiv1.CreateSessionRequest{
		Agent:     &apiv1.ResourceReference{Namespace: agent.Namespace, Name: agent.Name},
		RequestId: requestID,
	})
	if err != nil {
		return "", fmt.Errorf("create session for %s: %w", agent, err)
	}
	return resp.GetSession().GetId(), nil
}

// Send implements Client.
func (k *Kagent) Send(ctx context.Context, sessionID, text string) (string, error) {
	c, err := k.gw.A2A.ForSession(ctx, sessionID)
	if err != nil {
		return "", fmt.Errorf("A2A client for session %s: %w", sessionID, err)
	}
	res, err := c.SendMessage(ctx, &a2a.SendMessageRequest{
		Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text)),
		Config:  &a2a.SendMessageConfig{ReturnImmediately: true},
	})
	if err != nil {
		return "", fmt.Errorf("send to session %s: %w", sessionID, err)
	}
	task, ok := res.(*a2a.Task)
	if !ok {
		return "", fmt.Errorf("send to session %s: got %T, want a task", sessionID, res)
	}
	return string(task.ID), nil
}

// Task implements Client.
func (k *Kagent) Task(ctx context.Context, sessionID, taskID string) (Task, error) {
	c, err := k.gw.A2A.ForSession(ctx, sessionID)
	if err != nil {
		return Task{}, fmt.Errorf("A2A client for session %s: %w", sessionID, err)
	}
	t, err := c.GetTask(ctx, &a2a.GetTaskRequest{ID: a2a.TaskID(taskID)})
	if err != nil {
		return Task{}, fmt.Errorf("get task %s: %w", taskID, err)
	}
	return taskFrom(t), nil
}

func taskFrom(t *a2a.Task) Task {
	state := t.Status.State
	out := Task{State: string(state)}
	switch {
	case state == a2a.TaskStateCompleted || state == a2a.TaskStateInputRequired:
		out.Done = true
		out.Reply = replyText(t)
	case state.Terminal():
		out.Ended = true
	}
	return out
}

func replyText(t *a2a.Task) string {
	var b strings.Builder
	for _, art := range t.Artifacts {
		for _, p := range art.Parts {
			b.WriteString(p.Text())
		}
	}
	if b.Len() == 0 && t.Status.Message != nil { // some agents reply in the status message
		for _, p := range t.Status.Message.Parts {
			b.WriteString(p.Text())
		}
	}
	return b.String()
}

// Cancel implements Client.
func (k *Kagent) Cancel(ctx context.Context, sessionID, taskID string) error {
	c, err := k.gw.A2A.ForSession(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("A2A client for session %s: %w", sessionID, err)
	}
	if _, err := c.CancelTask(ctx, &a2a.CancelTaskRequest{ID: a2a.TaskID(taskID)}); err != nil {
		return fmt.Errorf("cancel task %s: %w", taskID, err)
	}
	return nil
}

// DeleteSession implements Client.
func (k *Kagent) DeleteSession(ctx context.Context, sessionID string) error {
	_, err := k.api.Session.DeleteSession(ctx, &apiv1.DeleteSessionRequest{SessionId: sessionID, Force: true})
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete session %s: %w", sessionID, err)
	}
	return nil
}

// Close releases the connections.
func (k *Kagent) Close() error {
	return errors.Join(k.api.Close(), k.gw.Close())
}
