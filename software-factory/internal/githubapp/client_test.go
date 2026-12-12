package githubapp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testAppID    = 1
	testInstall  = 99
	testToken    = "ghs_test"
	testRepo     = "owner/app"
	testRepoName = "app"
	repoPath     = "/repos/owner/app"
	issuesETag   = `"etag-1"`
	labelFactory = "factory"
	testBase     = "main"
)

// fakeGitHub serves the endpoints the client uses for owner/app.
type fakeGitHub struct {
	t           *testing.T
	installed   bool
	tokenFails  bool
	jwtFails    bool
	mu          sync.Mutex
	tokenBodies []string // bodies of token requests

	openPRs   string   // JSON list of open pull requests for the head branch
	created   []string // bodies of pull request creations
	graphql   []string // bodies of GraphQL requests
	gqlErrors bool     // GraphQL answers with errors
	checkRuns string   // JSON check runs on commit abc
	statuses  string   // JSON commit statuses on commit abc
	comments  []string // bodies of comments on issue 7
	labels    []string // bodies of label additions to issue 7
	unlabeled []string // labels removed from issue 7
}

func (f *fakeGitHub) record(list *[]string, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	*list = append(*list, string(body))
	f.mu.Unlock()
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	switch {
	// App endpoints: authenticated with the App's JWT.
	case r.URL.Path == repoPath+"/installation":
		if !strings.HasPrefix(auth, "Bearer ") {
			f.t.Errorf("installation lookup: want a JWT, got %q", auth)
		}
		if f.jwtFails {
			http.Error(w, `{"message":"A JSON web token could not be decoded"}`, http.StatusUnauthorized)
			return
		}
		if !f.installed {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		respond(w, `{"id": %d}`, testInstall)
	case r.URL.Path == "/app":
		respond(w, `{"slug": "my-factory"}`)
	case r.URL.Path == fmt.Sprintf("/app/installations/%d/access_tokens", testInstall):
		if f.tokenFails {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.tokenBodies = append(f.tokenBodies, string(body))
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		respond(w, `{"token": %q, "expires_at": %q}`, testToken, time.Now().Add(time.Hour).Format(time.RFC3339))

	// A job log's signed download URL: no token.
	case r.URL.Path == "/logs/55":
		var b strings.Builder
		for i := 1; i <= 300; i++ {
			fmt.Fprintf(&b, "line %d\n", i)
		}
		respond(w, "%s", b.String())

	// Repo endpoints: authenticated with the repo's token.
	case auth != "token "+testToken:
		f.t.Errorf("%s: want the installation token, got %q", r.URL.Path, auth)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	default:
		f.serveRepo(w, r)
	}
}

// serveRepo serves the repo endpoints.
func (f *fakeGitHub) serveRepo(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == repoPath:
		respond(w, `{"allow_auto_merge": true}`)
	case r.URL.Path == repoPath+"/branches/main":
		respond(w, `{"name": "main"}`)
	case r.URL.Path == repoPath+"/rules/branches/main":
		respond(w, `[
			{"type": "pull_request", "parameters": {"required_approving_review_count": 1}},
			{"type": "pull_request", "parameters": {"required_approving_review_count": 2}},
			{"type": "non_fast_forward"},
			{"type": "required_status_checks", "parameters": {"required_status_checks": [{"context": "test"}, {"context": "lint"}]}}
		]`)
	case r.URL.Path == repoPath+"/rules/branches/dev":
		respond(w, `[]`)
	case r.URL.Path == repoPath+"/labels/"+labelFactory:
		respond(w, `{"name": "factory"}`)
	case r.URL.Path == "/users/my-factory[bot]":
		respond(w, `{"id": 12345, "login": "my-factory[bot]"}`)
	case r.URL.Path == repoPath+"/issues/7":
		respond(w, `{"number": 7, "title": "Add a flag", "body": "Details", "labels": [{"name": "factory"}, {"name": "needs-human"}]}`)
	case r.URL.Path == repoPath+"/issues/7/comments":
		f.record(&f.comments, r)
		w.WriteHeader(http.StatusCreated)
		respond(w, `{"id": 1}`)
	case r.URL.Path == repoPath+"/issues/7/labels":
		f.record(&f.labels, r)
		respond(w, `[]`)
	case r.URL.Path == repoPath+"/issues/7/labels/needs-human" && r.Method == http.MethodDelete:
		f.unlabeled = append(f.unlabeled, "needs-human")
		respond(w, `[]`)
	case r.URL.Path == repoPath+"/branches/factory/7":
		respond(w, `{"name": "factory/7", "commit": {"sha": "abc"}}`)
	case r.URL.Path == repoPath+"/actions/jobs/55/logs":
		w.Header().Set("Location", fmt.Sprintf("http://%s/logs/55", r.Host))
		w.WriteHeader(http.StatusFound)
	case r.URL.Path == repoPath+"/issues":
		f.serveIssues(w, r)
	case r.URL.Path == repoPath+"/compare/main...factory/7":
		respond(w, `{"ahead_by": 2}`)
	case r.URL.Path == repoPath+"/pulls" && r.Method == http.MethodGet:
		if r.URL.Query().Get("head") != "owner:factory/7" {
			f.t.Errorf("pulls query: got %q", r.URL.RawQuery)
		}
		respond(w, "%s", cmp.Or(f.openPRs, "[]"))
	case r.URL.Path == repoPath+"/pulls" && r.Method == http.MethodPost:
		f.record(&f.created, r)
		w.WriteHeader(http.StatusCreated)
		respond(w, `{"number": 12}`)
	case r.URL.Path == repoPath+"/pulls/12":
		respond(w, `{"number": 12, "state": "closed", "merged": true, "node_id": "PR_12", "head": {"sha": "abc"}}`)
	case r.URL.Path == "/graphql":
		f.record(&f.graphql, r)
		if f.gqlErrors {
			respond(w, `{"errors": [{"message": "Auto merge is not allowed"}]}`)
			return
		}
		respond(w, `{"data": {}}`)
	case r.URL.Path == repoPath+"/commits/abc/check-runs":
		respond(w, `{"check_runs": %s}`, cmp.Or(f.checkRuns, "[]"))
	case r.URL.Path == repoPath+"/commits/abc/status":
		respond(w, `{"statuses": %s}`, cmp.Or(f.statuses, "[]"))
	default:
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	}
}

// serveIssues serves two pages of issues; page 1 also lists a pull request.
func (f *fakeGitHub) serveIssues(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("labels") != labelFactory || q.Get("state") != "open" {
		f.t.Errorf("issues query: got %q", r.URL.RawQuery)
	}
	if q.Get("page") == "2" {
		respond(w, `[{"number": 3, "title": "Third"}]`)
		return
	}
	if r.Header.Get("If-None-Match") == issuesETag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", issuesETag)
	w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?page=2>; rel="next"`, r.Host, r.URL.Path))
	respond(w, `[
		{"number": 1, "title": "First", "body": "Do it"},
		{"number": 2, "title": "A PR", "pull_request": {"url": "x"}}
	]`)
}

func newTestApp(t *testing.T, installed bool) (*App, *fakeGitHub) {
	t.Helper()
	return newTestAppWith(t, &fakeGitHub{t: t, installed: installed})
}

func newTestAppWith(t *testing.T, fake *fakeGitHub) (*App, *fakeGitHub) {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	app, err := NewApp(testAppID, newRSAKey(t), WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	return app, fake
}

func TestInstalled(t *testing.T) {
	ctx := context.Background()
	for _, installed := range []bool{true, false} {
		app, _ := newTestApp(t, installed)
		got, err := app.Installed(ctx, testRepo)
		if err != nil {
			t.Fatal(err)
		}
		if got != installed {
			t.Errorf("Installed = %v, want %v", got, installed)
		}
	}
}

func TestNotInstalled(t *testing.T) {
	app, _ := newTestApp(t, false)
	if _, err := app.Repository(context.Background(), testRepo); !errors.Is(err, ErrNotInstalled) {
		t.Errorf("Repository: want ErrNotInstalled, got %v", err)
	}
}

func TestRepoChecks(t *testing.T) {
	ctx := context.Background()
	app, fake := newTestApp(t, true)

	repo, err := app.Repository(ctx, testRepo)
	if err != nil || !repo.AllowAutoMerge {
		t.Errorf("Repository = %+v, %v; want AllowAutoMerge", repo, err)
	}

	for branch, want := range map[string]bool{"main": true, "nope": false} {
		got, err := app.BranchExists(ctx, testRepo, branch)
		if err != nil || got != want {
			t.Errorf("BranchExists(%s) = %v, %v; want %v", branch, got, err, want)
		}
	}

	for branch, want := range map[string]int{"main": 2, "dev": 0} {
		got, err := app.RequiredApprovals(ctx, testRepo, branch)
		if err != nil || got != want {
			t.Errorf("RequiredApprovals(%s) = %v, %v; want %v", branch, got, err, want)
		}
	}

	for label, want := range map[string]bool{labelFactory: true, "nope": false} {
		got, err := app.LabelExists(ctx, testRepo, label)
		if err != nil || got != want {
			t.Errorf("LabelExists(%s) = %v, %v; want %v", label, got, err, want)
		}
	}

	// One token for all calls, limited to the repo.
	if len(fake.tokenBodies) != 1 {
		t.Fatalf("token requests = %d, want 1", len(fake.tokenBodies))
	}
	var body struct{ Repositories []string }
	if err := json.Unmarshal([]byte(fake.tokenBodies[0]), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Repositories) != 1 || body.Repositories[0] != testRepoName {
		t.Errorf("token repositories = %v, want [app]", body.Repositories)
	}
}

func TestListLabeledIssues(t *testing.T) {
	ctx := context.Background()
	app, _ := newTestApp(t, true)

	issues, etag, err := app.ListLabeledIssues(ctx, testRepo, labelFactory, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []Issue{{Number: 1, Title: "First", Body: "Do it"}, {Number: 3, Title: "Third"}}
	if fmt.Sprint(issues) != fmt.Sprint(want) {
		t.Errorf("issues = %+v, want %+v (both pages, no pull requests)", issues, want)
	}
	if etag != issuesETag {
		t.Errorf("etag = %q, want %q", etag, issuesETag)
	}

	_, etag2, err := app.ListLabeledIssues(ctx, testRepo, labelFactory, etag)
	if !errors.Is(err, ErrNotModified) {
		t.Errorf("second call: want ErrNotModified, got %v", err)
	}
	if etag2 != etag {
		t.Errorf("second call: etag = %q, want %q", etag2, etag)
	}
}

func TestBadRepoName(t *testing.T) {
	app, _ := newTestApp(t, true)
	for _, repo := range []string{"", testRepoName, "/app", "owner/", "a/b/c"} {
		if _, err := app.Installed(context.Background(), repo); err == nil {
			t.Errorf("Installed(%q): want an error", repo)
		}
	}
}

// respond writes a response body; write errors only matter to the client.
func respond(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

func TestGitToken(t *testing.T) {
	ctx := context.Background()
	app, fake := newTestApp(t, true)

	tok, err := app.GitToken(ctx, testRepo)
	if err != nil {
		t.Fatal(err)
	}
	if tok.Value != testToken || time.Until(tok.ExpiresAt) < 50*time.Minute {
		t.Errorf("GitToken = %+v, want %s expiring in ~1h", tok, testToken)
	}
	var body struct {
		Repositories []string          `json:"repositories"`
		Permissions  map[string]string `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(fake.tokenBodies[0]), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Repositories) != 1 || body.Repositories[0] != testRepoName ||
		len(body.Permissions) != 1 || body.Permissions["contents"] != "write" {
		t.Errorf("token request = %s, want repo app with contents:write only", fake.tokenBodies[0])
	}

	app, _ = newTestAppWith(t, &fakeGitHub{t: t, installed: true, tokenFails: true})
	if _, err := app.GitToken(ctx, testRepo); !errors.Is(err, ErrAuth) {
		t.Errorf("no token: want ErrAuth, got %v", err)
	}
}

func TestIssueAndBot(t *testing.T) {
	ctx := context.Background()
	app, _ := newTestApp(t, true)

	is, err := app.Issue(ctx, testRepo, 7)
	if err != nil {
		t.Fatal(err)
	}
	if is.Number != 7 || is.Title != "Add a flag" || is.Body != "Details" ||
		!slices.Equal(is.Labels, []string{"factory", "needs-human"}) {
		t.Errorf("Issue = %+v", is)
	}

	bot, err := app.Bot(ctx, testRepo)
	if err != nil {
		t.Fatal(err)
	}
	want := Bot{Name: "my-factory[bot]", Email: "12345+my-factory[bot]@users.noreply.github.com"}
	if bot != want {
		t.Errorf("Bot = %+v, want %+v", bot, want)
	}
}

func TestPullRequests(t *testing.T) {
	ctx := context.Background()
	app, fake := newTestApp(t, true)

	ahead, err := app.CommitsAhead(ctx, testRepo, testBase, "factory/7")
	if err != nil || ahead != 2 {
		t.Errorf("CommitsAhead = %d, %v; want 2", ahead, err)
	}
	ahead, err = app.CommitsAhead(ctx, testRepo, testBase, "factory/9") // no such branch
	if err != nil || ahead != 0 {
		t.Errorf("CommitsAhead (missing branch) = %d, %v; want 0", ahead, err)
	}

	pr := NewPullRequest{Head: "factory/7", Base: testBase, Title: "Add a flag", Body: "Closes #7"}
	n, err := app.OpenPullRequest(ctx, testRepo, pr)
	if err != nil || n != 12 {
		t.Fatalf("OpenPullRequest = %d, %v; want 12", n, err)
	}
	if len(fake.created) != 1 || !strings.Contains(fake.created[0], `"title":"Add a flag"`) {
		t.Errorf("created = %v", fake.created)
	}
	fake.openPRs = `[{"number": 12}]`
	if n, err := app.OpenPullRequest(ctx, testRepo, pr); err != nil || n != 12 || len(fake.created) != 1 {
		t.Errorf("OpenPullRequest again = %d, %v, %d creations; want the open one, no new PR", n, err, len(fake.created))
	}

	if err := app.EnableAutoMerge(ctx, testRepo, 12); err != nil {
		t.Fatal(err)
	}
	if len(fake.graphql) != 1 || !strings.Contains(fake.graphql[0], `"id":"PR_12"`) ||
		!strings.Contains(fake.graphql[0], "mergeMethod: SQUASH") {
		t.Errorf("graphql = %v", fake.graphql)
	}
	fake.gqlErrors = true
	if err := app.EnableAutoMerge(ctx, testRepo, 12); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("EnableAutoMerge with GraphQL errors = %v", err)
	}

	got, err := app.PullRequest(ctx, testRepo, 12)
	if err != nil || got != (PullRequest{Merged: true, HeadSHA: "abc"}) {
		t.Errorf("PullRequest = %+v, %v", got, err)
	}
}

func TestChecks(t *testing.T) {
	const (
		testOK      = `{"name": "test", "status": "completed", "conclusion": "success"}`
		testBad     = `{"name": "test", "status": "completed", "conclusion": "failure"}`
		testRunning = `{"name": "test", "status": "in_progress"}`
		lintOK      = `{"context": "lint", "state": "success"}`
		lintBad     = `{"context": "lint", "state": "error"}`
	)
	tests := []struct {
		name, base, runs, statuses string
		want                       Checks
	}{
		{"none required", "dev", "", "", Checks{State: ChecksPassed}},
		{"all passed", testBase, "[" + testOK + "]", "[" + lintOK + "]", Checks{State: ChecksPassed}},
		{"one missing", testBase, "[" + testOK + "]", "", Checks{State: ChecksPending}},
		{"one running", testBase, "[" + testRunning + "]", "[" + lintOK + "]", Checks{State: ChecksPending}},
		{"check run failed", testBase, "[" + testBad + "]", "[" + lintOK + "]", Checks{State: ChecksFailed, Failed: "test"}},
		{"status failed", testBase, "[" + testRunning + "]", "[" + lintBad + "]", Checks{State: ChecksFailed, Failed: "lint"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, fake := newTestApp(t, true)
			fake.checkRuns, fake.statuses = tt.runs, tt.statuses
			got, err := app.Checks(context.Background(), testRepo, tt.base, "abc")
			if err != nil || got != tt.want {
				t.Errorf("Checks = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

func TestIssueUpdates(t *testing.T) {
	ctx := context.Background()
	app, fake := newTestApp(t, true)

	head, err := app.BranchHead(ctx, testRepo, "factory/7")
	if err != nil || head != "abc" {
		t.Errorf("BranchHead = %q, %v; want abc", head, err)
	}
	head, err = app.BranchHead(ctx, testRepo, "factory/9")
	if err != nil || head != "" {
		t.Errorf("BranchHead (missing) = %q, %v; want empty", head, err)
	}
	if err := app.Comment(ctx, testRepo, 7, "Hello"); err != nil {
		t.Fatal(err)
	}
	if err := app.AddLabel(ctx, testRepo, 7, "needs-human"); err != nil {
		t.Fatal(err)
	}
	if err := app.RemoveLabel(ctx, testRepo, 7, "needs-human"); err != nil {
		t.Fatal(err)
	}
	if err := app.RemoveLabel(ctx, testRepo, 7, "missing"); err != nil {
		t.Errorf("RemoveLabel of a missing label: %v", err)
	}
	if !slices.Equal(fake.comments, []string{`{"body":"Hello"}` + "\n"}) ||
		!slices.Equal(fake.labels, []string{`["needs-human"]` + "\n"}) ||
		!slices.Equal(fake.unlabeled, []string{"needs-human"}) {
		t.Errorf("comments %q, labels %q, unlabeled %q", fake.comments, fake.labels, fake.unlabeled)
	}
}

func TestCheckDetails(t *testing.T) {
	tests := []struct {
		name, runs, statuses, want string
	}{
		{"Actions: the log's last 200 lines",
			`[{"id": 55, "name": "test", "status": "completed", "conclusion": "failure", "app": {"slug": "github-actions"}}]`,
			`[{"context": "lint", "state": "success"}]`, "line 101\n"},
		{"other CI: its output",
			`[{"id": 56, "name": "test", "status": "completed", "conclusion": "failure", "app": {"slug": "circleci"},
			   "output": {"title": "2 tests failed", "summary": "TestA, TestB"}}]`,
			`[{"context": "lint", "state": "success"}]`, "2 tests failed\n\nTestA, TestB"},
		{"a commit status: its description and link",
			`[{"name": "test", "status": "completed", "conclusion": "success"}]`,
			`[{"context": "lint", "state": "failure", "description": "3 issues", "target_url": "https://ci.example/1"}]`,
			"3 issues\nhttps://ci.example/1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app, fake := newTestApp(t, true)
			fake.checkRuns, fake.statuses = tt.runs, tt.statuses
			got, err := app.Checks(context.Background(), testRepo, testBase, "abc")
			if err != nil || got.State != ChecksFailed || !strings.HasPrefix(got.Details, tt.want) {
				t.Errorf("Checks = %+v, %v; want details starting %q", got, err, tt.want)
			}
		})
	}
}

func TestTail(t *testing.T) {
	if got := tail("a\nb\nc\n", 2, 100); got != "b\nc" {
		t.Errorf("tail lines = %q", got)
	}
	if got := tail("abcdef", 10, 3); got != "def" {
		t.Errorf("tail bytes = %q", got)
	}
}

func TestAuthErrors(t *testing.T) {
	ctx := context.Background()

	app, _ := newTestAppWith(t, &fakeGitHub{t: t, jwtFails: true})
	if _, err := app.Installed(ctx, testRepo); !errors.Is(err, ErrAuth) {
		t.Errorf("bad JWT: want ErrAuth, got %v", err)
	}

	app, _ = newTestAppWith(t, &fakeGitHub{t: t, installed: true, tokenFails: true})
	if _, err := app.Repository(ctx, testRepo); !errors.Is(err, ErrAuth) {
		t.Errorf("no token: want ErrAuth, got %v", err)
	}
}
