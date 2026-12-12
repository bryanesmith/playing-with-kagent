package githubapp

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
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
}

const (
	defaultBaseURL = "https://api.github.com"
	requestTimeout = 30 * time.Second
	issuesPerPage  = 100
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
	return Issue{Number: is.GetNumber(), Title: is.GetTitle(), Body: is.GetBody()}, nil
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
				issues = append(issues, Issue{Number: i.GetNumber(), Title: i.GetTitle(), Body: i.GetBody()})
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
