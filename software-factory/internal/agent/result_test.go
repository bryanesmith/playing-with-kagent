package agent

import (
	"errors"
	"testing"
)

func TestParseResult(t *testing.T) {
	tests := []struct {
		name  string
		reply string
		want  Result
		ok    bool
	}{
		{"done", "I made the change.\n\n" + `{"status": "done", "title": "Add a flag", "summary": "- Adds it"}` + "\n",
			Result{Status: StatusDone, Title: "Add a flag", Summary: "- Adds it"}, true},
		{"blocked", `{"status": "blocked", "question": "Which flag name?"}`,
			Result{Status: StatusBlocked, Question: "Which flag name?"}, true},
		{"in backticks", "Done.\n" + "`" + `{"status": "blocked", "question": "Q?"}` + "`",
			Result{Status: StatusBlocked, Question: "Q?"}, true},
		{"no JSON", "I made the change.", Result{}, false},
		{"JSON not last", `{"status": "blocked", "question": "Q?"}` + "\nThanks!", Result{}, false},
		{"unknown status", `{"status": "pushed"}`, Result{}, false},
		{"done without title", `{"status": "done", "summary": "x"}`, Result{}, false},
		{"blocked without question", `{"status": "blocked"}`, Result{}, false},
		{"empty", "", Result{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseResult(tt.reply)
			if !tt.ok {
				if !errors.Is(err, ErrNoResult) {
					t.Fatalf("want ErrNoResult, got %v (%+v)", err, got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}
