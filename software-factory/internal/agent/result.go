package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// The agent's result, from the last line of its reply (see the system prompt).
const (
	StatusDone    = "done"
	StatusBlocked = "blocked"
)

// Result is the JSON line the agent ends its reply with.
type Result struct {
	Status   string `json:"status"`
	Title    string `json:"title,omitempty"`    // done: the pull request title
	Summary  string `json:"summary,omitempty"`  // done: what changed and why
	Question string `json:"question,omitempty"` // blocked: what the agent needs to know
}

// ErrNoResult means the reply doesn't end with a valid result line.
var ErrNoResult = errors.New("the reply doesn't end with a valid JSON result")

// ParseResult reads the result from the last non-empty line of the reply.
func ParseResult(reply string) (Result, error) {
	lines := strings.Split(strings.TrimSpace(reply), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	last = strings.Trim(last, "`") // tolerate a line wrapped in backticks

	var r Result
	if err := json.Unmarshal([]byte(last), &r); err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrNoResult, err)
	}
	switch {
	case r.Status == StatusDone && r.Title != "" && r.Summary != "":
	case r.Status == StatusBlocked && r.Question != "":
	default:
		return Result{}, fmt.Errorf("%w: got %q", ErrNoResult, last)
	}
	return r, nil
}
