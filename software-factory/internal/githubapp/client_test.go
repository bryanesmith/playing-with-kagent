package githubapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
)

// fakeGitHub serves the endpoints the client uses for owner/app.
type fakeGitHub struct {
	t           *testing.T
	installed   bool
	tokenFails  bool
	jwtFails    bool
	mu          sync.Mutex
	tokenBodies []string // bodies of token requests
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

	// Repo endpoints: authenticated with the repo's token.
	case auth != "token "+testToken:
		f.t.Errorf("%s: want the installation token, got %q", r.URL.Path, auth)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	case r.URL.Path == repoPath:
		respond(w, `{"allow_auto_merge": true}`)
	case r.URL.Path == repoPath+"/branches/main":
		respond(w, `{"name": "main"}`)
	case r.URL.Path == repoPath+"/rules/branches/main":
		respond(w, `[
			{"type": "pull_request", "parameters": {"required_approving_review_count": 1}},
			{"type": "pull_request", "parameters": {"required_approving_review_count": 2}},
			{"type": "non_fast_forward"}
		]`)
	case r.URL.Path == repoPath+"/rules/branches/dev":
		respond(w, `[]`)
	case r.URL.Path == repoPath+"/labels/"+labelFactory:
		respond(w, `{"name": "factory"}`)
	case r.URL.Path == "/users/my-factory[bot]":
		respond(w, `{"id": 12345, "login": "my-factory[bot]"}`)
	case r.URL.Path == repoPath+"/issues/7":
		respond(w, `{"number": 7, "title": "Add a flag", "body": "Details"}`)
	case r.URL.Path == repoPath+"/issues":
		f.serveIssues(w, r)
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
	if is != (Issue{Number: 7, Title: "Add a flag", Body: "Details"}) {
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
