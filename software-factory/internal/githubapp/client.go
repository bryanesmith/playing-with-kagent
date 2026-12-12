package githubapp

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bradleyfalzon/ghinstallation/v2"
	ghtoken "github.com/google/go-github/v88/github" // the version ghinstallation uses for token options
	"github.com/google/go-github/v93/github"
	"github.com/google/go-querystring/query"
)

// ErrNotInstalled means the App isn't installed on the repo.
var ErrNotInstalled = errors.New("the GitHub App is not installed on the repo")

// ErrNotModified means the list hasn't changed since the given ETag.
var ErrNotModified = errors.New("not modified")

// ErrAuth means GitHub rejected the App's credentials: a wrong App ID or
// key, or no installation token could be minted for the repo.
var ErrAuth = errors.New("GitHub App authentication failed")

// Client is what the controllers need from GitHub. Repos are "owner/name".
type Client interface {
	// Installed reports whether the App is installed on the repo.
	Installed(ctx context.Context, repo string) (bool, error)
	// Repository returns the repo's settings.
	Repository(ctx context.Context, repo string) (Repository, error)
	// BranchExists reports whether the branch exists.
	BranchExists(ctx context.Context, repo, branch string) (bool, error)
	// RequiredApprovals returns the most approvals any rule on the branch requires.
	RequiredApprovals(ctx context.Context, repo, branch string) (int, error)
	// LabelExists reports whether the label exists.
	LabelExists(ctx context.Context, repo, label string) (bool, error)
	// ListLabeledIssues returns the open issues (not pull requests) with the
	// label, and the ETag to pass next time. If nothing changed since etag,
	// it returns ErrNotModified, which doesn't count against the rate limit.
	ListLabeledIssues(ctx context.Context, repo, label, etag string) ([]Issue, string, error)
	// GitToken mints a token for the agent's git clone and push: this repo
	// only, Contents write only, valid for 1 hour.
	GitToken(ctx context.Context, repo string) (Token, error)
	// Issue returns one issue.
	Issue(ctx context.Context, repo string, number int) (Issue, error)
	// Bot returns the App's bot user, for commit authorship.
	Bot(ctx context.Context, repo string) (Bot, error)
	// CommitsAhead returns how many commits head has that base doesn't; 0 if
	// head doesn't exist.
	CommitsAhead(ctx context.Context, repo, base, head string) (int, error)
	// OpenPullRequest opens a pull request, or returns the open one for the
	// same head branch, so it's safe to retry.
	OpenPullRequest(ctx context.Context, repo string, pr NewPullRequest) (int, error)
	// EnableAutoMerge turns on auto-merge (squash) for the pull request.
	EnableAutoMerge(ctx context.Context, repo string, number int) error
	// PullRequest returns a pull request's state.
	PullRequest(ctx context.Context, repo string, number int) (PullRequest, error)
	// Checks returns the state of the checks the base branch's rules require,
	// on the commit sha.
	Checks(ctx context.Context, repo, base, sha string) (Checks, error)
	// BranchHead returns the branch's head commit; "" if it doesn't exist.
	BranchHead(ctx context.Context, repo, branch string) (string, error)
	// Comment comments on an issue or pull request.
	Comment(ctx context.Context, repo string, number int, body string) error
	// AddLabel adds a label to an issue.
	AddLabel(ctx context.Context, repo string, number int, label string) error
	// RemoveLabel removes a label from an issue; a missing label is fine.
	RemoveLabel(ctx context.Context, repo string, number int, label string) error
}

// NewPullRequest is a pull request to open.
type NewPullRequest struct {
	Head, Base, Title, Body string
}

// PullRequest is a pull request's state.
type PullRequest struct {
	Open    bool
	Merged  bool
	HeadSHA string
}

// CI states of Checks.
const (
	ChecksPending = "pending" // a required check is missing or still running
	ChecksPassed  = "passed"  // every required check passed, or none are required
	ChecksFailed  = "failed"  // a required check failed
)

// Checks is the state of a commit's required checks.
type Checks struct {
	State  string
	Failed string // the first failed check's name, when State is ChecksFailed
	// Details of the failed check: the end of its log for GitHub Actions,
	// otherwise the output or description it published.
	Details string
}

// Bot is the App's bot user: "<slug>[bot]" with its noreply email, so
// commits are attributed to the App.
type Bot struct {
	Name  string
	Email string
}

// Token is an installation token and when it expires.
type Token struct {
	Value     string
	ExpiresAt time.Time
}

// Repository holds the repo settings the factory checks.
type Repository struct {
	AllowAutoMerge bool
}

// Issue is an open issue.
type Issue struct {
	Number int
	Title  string
	Body   string
	Labels []string
}

const (
	defaultBaseURL = "https://api.github.com"
	requestTimeout = 30 * time.Second
	issuesPerPage  = 100
	prOpen         = "open" // a pull request's open state

	// How much of a failed GitHub Actions job's log the agent gets.
	logLines   = 200
	logMaxSize = 20_000           // bytes, after taking the last lines
	logMaxRead = 10 * 1024 * 1024 // bytes read from GitHub
)

// App calls GitHub as a GitHub App. Each repo gets its own installation
// token, limited to that repo; tokens are refreshed before they expire.
type App struct {
	appID   int64
	key     *rsa.PrivateKey
	baseURL string
	apps    *github.Client // authenticated as the App (JWT)

	mu    sync.Mutex
	repos map[string]*github.Client // authenticated with each repo's token
	bot   *Bot                      // cached; it never changes
}

var _ Client = (*App)(nil)

// Option configures an App.
type Option func(*App)

// WithBaseURL sets the GitHub API URL, e.g. for tests.
func WithBaseURL(url string) Option {
	return func(a *App) { a.baseURL = strings.TrimRight(url, "/") }
}

// NewApp returns a client that authenticates as the App with this ID and key.
func NewApp(appID int64, key *rsa.PrivateKey, opts ...Option) (*App, error) {
	a := &App{appID: appID, key: key, baseURL: defaultBaseURL, repos: map[string]*github.Client{}}
	for _, opt := range opts {
		opt(a)
	}
	atr := ghinstallation.NewAppsTransportFromPrivateKey(http.DefaultTransport, appID, key)
	atr.BaseURL = a.baseURL
	apps, err := a.newGitHubClient(atr)
	if err != nil {
		return nil, err
	}
	a.apps = apps
	return a, nil
}

func (a *App) newGitHubClient(tr http.RoundTripper) (*github.Client, error) {
	base := a.baseURL + "/"
	return github.NewClient(
		github.WithHTTPClient(&http.Client{Transport: tr, Timeout: requestTimeout}),
		github.WithURLs(&base, &base),
	)
}

// Installed implements Client.
func (a *App) Installed(ctx context.Context, repo string) (bool, error) {
	_, err := a.installationID(ctx, repo)
	if errors.Is(err, ErrNotInstalled) {
		return false, nil
	}
	return err == nil, err
}

func (a *App) installationID(ctx context.Context, repo string) (int64, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return 0, err
	}
	inst, resp, err := a.apps.Apps.GetRepositoryInstallation(ctx, owner, name)
	if isStatus(resp, http.StatusNotFound) {
		return 0, ErrNotInstalled
	}
	if isStatus(resp, http.StatusUnauthorized) {
		return 0, fmt.Errorf("get installation for %s: %w: %w", repo, ErrAuth, err)
	}
	if err != nil {
		return 0, fmt.Errorf("get installation for %s: %w", repo, err)
	}
	return inst.GetID(), nil
}

// repoClient returns a client that uses the repo's own token.
func (a *App) repoClient(ctx context.Context, repo string) (*github.Client, string, string, error) {
	owner, name, err := splitRepo(repo)
	if err != nil {
		return nil, "", "", err
	}
	a.mu.Lock()
	c, ok := a.repos[repo]
	a.mu.Unlock()
	if ok {
		return c, owner, name, nil
	}

	id, err := a.installationID(ctx, repo)
	if err != nil {
		return nil, "", "", err
	}
	atr := ghinstallation.NewAppsTransportFromPrivateKey(http.DefaultTransport, a.appID, a.key)
	atr.BaseURL = a.baseURL
	itr := ghinstallation.NewFromAppsTransport(atr, id)
	itr.InstallationTokenOptions = &ghtoken.InstallationTokenOptions{Repositories: []string{name}}
	c, err = a.newGitHubClient(itr)
	if err != nil {
		return nil, "", "", err
	}
	a.mu.Lock()
	a.repos[repo] = c
	a.mu.Unlock()
	return c, owner, name, nil
}

// GitToken implements Client. The token is minted fresh on each call; the
// operator's own API calls use a different, cached token.
func (a *App) GitToken(ctx context.Context, repo string) (Token, error) {
	_, name, err := splitRepo(repo)
	if err != nil {
		return Token{}, err
	}
	id, err := a.installationID(ctx, repo)
	if err != nil {
		return Token{}, err
	}
	write := "write"
	t, resp, err := a.apps.Apps.CreateInstallationToken(ctx, id, &github.InstallationTokenOptions{
		Repositories: []string{name},
		Permissions:  &github.InstallationPermissions{Contents: &write},
	})
	if err != nil {
		if resp != nil && resp.StatusCode < http.StatusInternalServerError {
			return Token{}, fmt.Errorf("mint git token for %s: %w: %w", repo, ErrAuth, err)
		}
		return Token{}, fmt.Errorf("mint git token for %s: %w", repo, err)
	}
	return Token{Value: t.GetToken(), ExpiresAt: t.GetExpiresAt().Time}, nil
}

// Issue implements Client.
func (a *App) Issue(ctx context.Context, repo string, number int) (Issue, error) {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return Issue{}, err
	}
	is, _, err := c.Issues.Get(ctx, owner, name, number)
	if err != nil {
		return Issue{}, fmt.Errorf("get issue %s#%d: %w", repo, number, a.forget(repo, err))
	}
	return issueFrom(is), nil
}

// Bot implements Client. The App's slug comes from GET /app (JWT); the bot
// user's ID, needed for the noreply email, from GET /users (repo token).
func (a *App) Bot(ctx context.Context, repo string) (Bot, error) {
	a.mu.Lock()
	cached := a.bot
	a.mu.Unlock()
	if cached != nil {
		return *cached, nil
	}

	app, _, err := a.apps.Apps.Get(ctx, "")
	if err != nil {
		return Bot{}, fmt.Errorf("get app: %w", err)
	}
	c, _, _, err := a.repoClient(ctx, repo)
	if err != nil {
		return Bot{}, err
	}
	login := app.GetSlug() + "[bot]"
	user, _, err := c.Users.Get(ctx, login)
	if err != nil {
		return Bot{}, fmt.Errorf("get user %s: %w", login, a.forget(repo, err))
	}
	bot := Bot{Name: login, Email: fmt.Sprintf("%d+%s@users.noreply.github.com", user.GetID(), login)}
	a.mu.Lock()
	a.bot = &bot
	a.mu.Unlock()
	return bot, nil
}

// CommitsAhead implements Client.
func (a *App) CommitsAhead(ctx context.Context, repo, base, head string) (int, error) {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return 0, err
	}
	cmp, resp, err := c.Repositories.CompareCommits(ctx, owner, name, base, head, &github.ListOptions{PerPage: 1})
	if isStatus(resp, http.StatusNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("compare %s...%s of %s: %w", base, head, repo, a.forget(repo, err))
	}
	return cmp.GetAheadBy(), nil
}

// OpenPullRequest implements Client.
func (a *App) OpenPullRequest(ctx context.Context, repo string, pr NewPullRequest) (int, error) {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return 0, err
	}
	open, _, err := c.PullRequests.List(ctx, owner, name, &github.PullRequestListOptions{
		State: prOpen, Head: owner + ":" + pr.Head, Base: pr.Base})
	if err != nil {
		return 0, fmt.Errorf("list pull requests for %s of %s: %w", pr.Head, repo, a.forget(repo, err))
	}
	if len(open) > 0 {
		return open[0].GetNumber(), nil
	}
	created, _, err := c.PullRequests.Create(ctx, owner, name, github.CreatePullRequest{
		Title: &pr.Title, Head: pr.Head, Base: pr.Base, Body: &pr.Body})
	if err != nil {
		return 0, fmt.Errorf("open pull request for %s of %s: %w", pr.Head, repo, a.forget(repo, err))
	}
	return created.GetNumber(), nil
}

// EnableAutoMerge implements Client. Only GitHub's GraphQL API has it.
func (a *App) EnableAutoMerge(ctx context.Context, repo string, number int) error {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return err
	}
	pr, _, err := c.PullRequests.Get(ctx, owner, name, number)
	if err != nil {
		return fmt.Errorf("get pull request %s#%d: %w", repo, number, a.forget(repo, err))
	}
	gql := map[string]any{
		"query":     `mutation($id: ID!) { enablePullRequestAutoMerge(input: {pullRequestId: $id, mergeMethod: SQUASH}) { clientMutationId } }`,
		"variables": map[string]any{"id": pr.GetNodeID()},
	}
	req, err := c.NewRequest(ctx, http.MethodPost, "graphql", gql)
	if err != nil {
		return err
	}
	var out struct {
		Errors []struct{ Message string } `json:"errors"`
	}
	if _, err := c.Do(req, &out); err != nil {
		return fmt.Errorf("enable auto-merge on %s#%d: %w", repo, number, a.forget(repo, err))
	}
	if len(out.Errors) > 0 { // GraphQL reports errors with status 200
		return fmt.Errorf("enable auto-merge on %s#%d: %s", repo, number, out.Errors[0].Message)
	}
	return nil
}

// PullRequest implements Client.
func (a *App) PullRequest(ctx context.Context, repo string, number int) (PullRequest, error) {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return PullRequest{}, err
	}
	pr, _, err := c.PullRequests.Get(ctx, owner, name, number)
	if err != nil {
		return PullRequest{}, fmt.Errorf("get pull request %s#%d: %w", repo, number, a.forget(repo, err))
	}
	return PullRequest{Open: pr.GetState() == prOpen, Merged: pr.GetMerged(), HeadSHA: pr.GetHead().GetSHA()}, nil
}

// Checks implements Client. A required check is either a check run (e.g. a
// GitHub Actions job) or a commit status with that name.
func (a *App) Checks(ctx context.Context, repo, base, sha string) (Checks, error) {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return Checks{}, err
	}
	rules, _, err := c.Repositories.ListRulesForBranch(ctx, owner, name, base, &github.ListOptions{PerPage: 100})
	if err != nil {
		return Checks{}, fmt.Errorf("get rules for %s of %s: %w", base, repo, a.forget(repo, err))
	}
	var required []string
	if rules != nil {
		for _, r := range rules.RequiredStatusChecks {
			for _, check := range r.Parameters.RequiredStatusChecks {
				required = append(required, check.Context)
			}
		}
	}
	if len(required) == 0 {
		return Checks{State: ChecksPassed}, nil
	}

	states := map[string]string{} // check name → pending, passed or failed
	runs, _, err := c.Checks.ListCheckRunsForRef(ctx, owner, name, sha, &github.ListCheckRunsOptions{
		ListOptions: github.ListOptions{PerPage: 100}})
	if err != nil {
		return Checks{}, fmt.Errorf("list check runs for %s of %s: %w", sha, repo, a.forget(repo, err))
	}
	checkRuns := map[string]*github.CheckRun{}
	for _, run := range runs.CheckRuns {
		states[run.GetName()] = checkRunState(run)
		checkRuns[run.GetName()] = run
	}
	combined, _, err := c.Repositories.GetCombinedStatus(ctx, owner, name, sha, &github.ListOptions{PerPage: 100})
	if err != nil {
		return Checks{}, fmt.Errorf("get statuses for %s of %s: %w", sha, repo, a.forget(repo, err))
	}
	statuses := map[string]*github.RepoStatus{}
	for _, st := range combined.Statuses {
		states[st.GetContext()] = statusState(st.GetState())
		statuses[st.GetContext()] = st
	}

	out := Checks{State: ChecksPassed}
	for _, check := range required {
		switch states[check] {
		case ChecksFailed:
			failed := Checks{State: ChecksFailed, Failed: check}
			if st, ok := statuses[check]; ok {
				failed.Details = strings.TrimSpace(st.GetDescription() + "\n" + st.GetTargetURL())
			} else {
				failed.Details = a.checkRunDetails(ctx, c, owner, name, checkRuns[check])
			}
			return failed, nil
		case ChecksPassed:
		default: // missing or running
			out.State = ChecksPending
		}
	}
	return out, nil
}

// checkRunDetails returns the end of a GitHub Actions job's log, or another
// CI's published output. Errors only lose details, so they're returned as text.
func (a *App) checkRunDetails(ctx context.Context, c *github.Client, owner, name string, run *github.CheckRun) string {
	if run.GetApp().GetSlug() != "github-actions" {
		out := run.GetOutput()
		return strings.TrimSpace(strings.Join([]string{out.GetTitle(), out.GetSummary(), out.GetText()}, "\n\n"))
	}
	// An Actions check run's ID is its job's ID.
	logURL, _, err := c.Actions.GetWorkflowJobLogs(ctx, owner, name, run.GetID(), 3)
	if err != nil {
		return fmt.Sprintf("(couldn't get the job log: %v)", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, logURL.String(), nil)
	if err != nil {
		return fmt.Sprintf("(couldn't get the job log: %v)", err)
	}
	resp, err := (&http.Client{Timeout: requestTimeout}).Do(req) // a signed URL: no token
	if err != nil {
		return fmt.Sprintf("(couldn't get the job log: %v)", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, logMaxRead))
	if err != nil {
		return fmt.Sprintf("(couldn't read the job log: %v)", err)
	}
	return tail(string(body), logLines, logMaxSize)
}

// tail returns the last n lines of s, at most maxSize bytes.
func tail(s string, n, maxSize int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	s = strings.Join(lines[max(0, len(lines)-n):], "\n")
	if len(s) > maxSize {
		s = s[len(s)-maxSize:]
	}
	return s
}

func checkRunState(run *github.CheckRun) string {
	if run.GetStatus() != "completed" {
		return ChecksPending
	}
	switch run.GetConclusion() {
	case "success", "neutral", "skipped":
		return ChecksPassed
	}
	return ChecksFailed
}

func statusState(state string) string {
	switch state {
	case "success":
		return ChecksPassed
	case "failure", "error":
		return ChecksFailed
	}
	return ChecksPending
}

// BranchHead implements Client.
func (a *App) BranchHead(ctx context.Context, repo, branch string) (string, error) {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return "", err
	}
	b, resp, err := c.Repositories.GetBranch(ctx, owner, name, branch, 0)
	if isStatus(resp, http.StatusNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get branch %s of %s: %w", branch, repo, a.forget(repo, err))
	}
	return b.GetCommit().GetSHA(), nil
}

// Comment implements Client.
func (a *App) Comment(ctx context.Context, repo string, number int, body string) error {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return err
	}
	if _, _, err := c.Issues.CreateComment(ctx, owner, name, number, github.IssueCommentRequest{Body: body}); err != nil {
		return fmt.Errorf("comment on %s#%d: %w", repo, number, a.forget(repo, err))
	}
	return nil
}

// AddLabel implements Client.
func (a *App) AddLabel(ctx context.Context, repo string, number int, label string) error {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return err
	}
	if _, _, err := c.Issues.AddLabelsToIssue(ctx, owner, name, number, []string{label}); err != nil {
		return fmt.Errorf("add label %q to %s#%d: %w", label, repo, number, a.forget(repo, err))
	}
	return nil
}

// RemoveLabel implements Client.
func (a *App) RemoveLabel(ctx context.Context, repo string, number int, label string) error {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return err
	}
	resp, err := c.Issues.RemoveLabelForIssue(ctx, owner, name, number, label)
	if isStatus(resp, http.StatusNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("remove label %q from %s#%d: %w", label, repo, number, a.forget(repo, err))
	}
	return nil
}

func issueFrom(i *github.Issue) Issue {
	out := Issue{Number: i.GetNumber(), Title: i.GetTitle(), Body: i.GetBody()}
	for _, l := range i.Labels {
		out.Labels = append(out.Labels, l.GetName())
	}
	return out
}

// forget drops a repo's cached client when its token can't be minted, e.g.
// after the App was uninstalled, and marks the error as ErrAuth.
func (a *App) forget(repo string, err error) error {
	if _, ok := errors.AsType[*ghinstallation.HTTPError](err); ok {
		a.mu.Lock()
		delete(a.repos, repo)
		a.mu.Unlock()
		return fmt.Errorf("%w: %w", ErrAuth, err)
	}
	return err
}

// Repository implements Client.
func (a *App) Repository(ctx context.Context, repo string) (Repository, error) {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return Repository{}, err
	}
	r, _, err := c.Repositories.Get(ctx, owner, name)
	if err != nil {
		return Repository{}, fmt.Errorf("get repo %s: %w", repo, a.forget(repo, err))
	}
	return Repository{AllowAutoMerge: r.GetAllowAutoMerge()}, nil
}

// BranchExists implements Client.
func (a *App) BranchExists(ctx context.Context, repo, branch string) (bool, error) {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return false, err
	}
	_, resp, err := c.Repositories.GetBranch(ctx, owner, name, branch, 0)
	if isStatus(resp, http.StatusNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get branch %s of %s: %w", branch, repo, a.forget(repo, err))
	}
	return true, nil
}

// RequiredApprovals implements Client.
func (a *App) RequiredApprovals(ctx context.Context, repo, branch string) (int, error) {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return 0, err
	}
	rules, _, err := c.Repositories.ListRulesForBranch(ctx, owner, name, branch, &github.ListOptions{PerPage: 100})
	if err != nil {
		return 0, fmt.Errorf("get rules for %s of %s: %w", branch, repo, a.forget(repo, err))
	}
	most := 0
	if rules != nil {
		for _, r := range rules.PullRequest {
			most = max(most, r.Parameters.RequiredApprovingReviewCount)
		}
	}
	return most, nil
}

// LabelExists implements Client.
func (a *App) LabelExists(ctx context.Context, repo, label string) (bool, error) {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return false, err
	}
	_, resp, err := c.Issues.GetLabel(ctx, owner, name, label)
	if isStatus(resp, http.StatusNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get label %q of %s: %w", label, repo, a.forget(repo, err))
	}
	return true, nil
}

// ListLabeledIssues implements Client. The ETag covers the first page only;
// later pages are fetched whenever the first page changes.
func (a *App) ListLabeledIssues(ctx context.Context, repo, label, etag string) ([]Issue, string, error) {
	c, owner, name, err := a.repoClient(ctx, repo)
	if err != nil {
		return nil, "", err
	}
	opts := &github.IssueListByRepoOptions{
		State:       "open",
		Labels:      []string{label},
		ListOptions: github.ListOptions{PerPage: issuesPerPage},
	}
	var issues []Issue
	newETag := ""
	for {
		page, resp, err := a.listIssuesPage(ctx, c, owner, name, opts, etag)
		if isStatus(resp, http.StatusNotModified) {
			return nil, etag, ErrNotModified
		}
		if err != nil {
			return nil, "", fmt.Errorf("list issues of %s: %w", repo, a.forget(repo, err))
		}
		if opts.ListOptions.Page == 0 {
			newETag = resp.Header.Get("ETag")
		}
		for _, i := range page {
			if !i.IsPullRequest() {
				issues = append(issues, issueFrom(i))
			}
		}
		if resp.NextPage == 0 {
			return issues, newETag, nil
		}
		opts.ListOptions.Page = resp.NextPage
		etag = "" // only the first page is conditional
	}
}

func (a *App) listIssuesPage(ctx context.Context, c *github.Client, owner, name string,
	opts *github.IssueListByRepoOptions, etag string) ([]*github.Issue, *github.Response, error) {
	if etag == "" {
		return c.Issues.ListByRepo(ctx, owner, name, opts)
	}
	// go-github has no per-call headers, so build the request by hand.
	u, err := addQuery(fmt.Sprintf("repos/%s/%s/issues", owner, name), opts)
	if err != nil {
		return nil, nil, err
	}
	req, err := c.NewRequest(ctx, http.MethodGet, u, nil, func(r *http.Request) {
		r.Header.Set("If-None-Match", etag)
	})
	if err != nil {
		return nil, nil, err
	}
	var page []*github.Issue
	resp, err := c.Do(req, &page)
	return page, resp, err
}

func splitRepo(repo string) (string, string, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", "", fmt.Errorf("repo %q: want owner/name", repo)
	}
	return owner, name, nil
}

func isStatus(resp *github.Response, code int) bool {
	return resp != nil && resp.StatusCode == code
}

// addQuery adds opts to the path as URL query parameters.
func addQuery(path string, opts any) (string, error) {
	v, err := query.Values(opts)
	if err != nil {
		return "", err
	}
	if len(v) == 0 {
		return path, nil
	}
	return path + "?" + v.Encode(), nil
}
