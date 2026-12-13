# User guide

The software factory turns GitHub issues into pull requests. You work only
in GitHub.

## How it works
1. **Open an issue** that describes the change and its acceptance criteria,
   then add the `factory` label.
2. **The factory picks it up** and comments on the issue.
3. **An agent makes the change** on the branch `factory/<issue>`, and the
   factory opens a pull request that closes the issue.
4. **Required checks run,** if the repo's `main` ruleset has any. If they
   fail, the agent gets the CI output and tries again, up to 3 attempts in
   total: it fixes its change, re-runs CI if the failure isn't its own (a
   flaky test), or asks you.
   If they still fail, the factory labels the issue `needs-human` and
   comments. The pull request stays open for you to finish or close.
5. **You review the pull request.**
6. **The pull request is merged:**
   - **Auto-merge allowed on the repo:** approve it. The factory has turned
     on auto-merge, so GitHub merges it once checks pass.
   - **Otherwise:** approve and merge it yourself.

   Nothing merges without a human approval.
7. **The issue closes** when the pull request merges.

To stop the factory working on an issue, remove the `factory` label or
close the issue; an open pull request stays open, so close it too if you
don't want it. Once the pull request is waiting for review, close the pull
request instead. To start over with a fresh agent, remove the label, wait a
minute for the factory to notice, then add it again. The agent continues from
the `factory/<issue>` branch if it still exists; delete the branch first for
a clean start.

## Labels
| Label | Set by | Means |
|---|---|---|
| `factory` | You | The factory should work on this issue |
| `needs-human` | The factory | The factory needs you: it has a question, or it gave up. Its comment says which |

## Writing a good factory issue
- **One small change per issue:** a bug fix, a test, a doc update or a small
  refactor.
- **Say what to change and where,** e.g. the file, function or command.
- **List acceptance criteria** the agent can check, e.g. "`go test ./...`
  passes" or "`--help` shows the new flag".

## What the agent sees
- **The issue's title and body,** as they were when the factory picked it
  up, or when you last removed `needs-human`. Comments are ignored.
- **The repo,** including its `CLAUDE.md` if there is one (see
  [Best practices](#best-practices)).
- **CI output** of failed required checks, when it tries again: the end of
  the job log for GitHub Actions; for other CI, only the summary it
  publishes to GitHub.

The agent can't run the repo's tests itself. Required checks are the only
verification before your review.

## When the factory needs you
| Situation | The factory | You |
|---|---|---|
| The agent has a question | Comments the question, adds `needs-human` | Edit the issue body to answer, then remove `needs-human`. The agent continues with the updated body |
| Checks still fail after 3 attempts | Comments the last failure, adds `needs-human`; the PR stays open | Finish the PR yourself, or close it |
| You requested changes on the PR | Nothing: review comments aren't sent to the agent | Push the fix yourself, or close the PR |

## Merging
| Repo setting | The factory | You | Merged by |
|---|---|---|---|
| Auto-merge allowed | Opens the PR and turns on auto-merge (squash) | Approve | The factory, once checks pass |
| Auto-merge not allowed | Opens the PR | Approve and merge | You |

Commits on factory branches are authored by the factory's GitHub App bot.

## Best practices
For repo owners.

**Settings → General → Pull Requests:**

| Setting | Why |
|---|---|
| Allow auto-merge | Approving is the last step; the factory's PR merges once checks pass |
| Allow squash merging | One commit per issue |
| Automatically delete head branches | Removes `factory/*` branches after merge |

**A ruleset on `main` (Settings → Rules → Rulesets):**

| Rule | Why |
|---|---|
| Require a pull request, with at least 1 approval | Nothing merges without a human. Required when auto-merge is allowed |
| Dismiss stale approvals when new commits are pushed | A new push from the agent needs a new review |
| Require status checks to pass | CI must pass before merge. The factory waits only for required checks |
| Block force pushes | Protects history |
| No bypass list | The factory gets no exceptions |

GitHub doesn't let you approve your own pull requests. Factory PRs are fine,
since the App opens them, but on a repo with a single maintainer your own
PRs need a bypass or a second reviewer.

**CI with GitHub Actions.** The agent can't run tests, so CI is what catches
its mistakes. Commit a workflow, let it run once, then add its job (`test`
below) as a required status check in the `main` ruleset. For a Go app,
`.github/workflows/ci.yml`:

```yaml
name: CI
on:
  pull_request:
  push:
    branches: [main]
permissions:
  contents: read
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: actions/setup-go@v7
        with:
          go-version-file: go.mod
      - run: go vet ./...
      - run: go build ./...
      - run: go test -race ./...
```

The factory can't change files under `.github/workflows/`.

**A `CLAUDE.md` at the repo root** with your conventions: where code goes,
how to test, what to avoid. The agent reads it before making changes. Keep
user-facing material in the README.

## FAQ
**How long does an issue take?** For a small issue, the agent takes a few
minutes, then CI runs. After that it waits for your review.

**Who can start the factory?** Anyone who can add labels to issues, which
needs triage access or more. Comments from anyone else never reach the agent.

**Can I push to the factory's branch?** Yes. The factory reads CI on the
pull request's latest commit, whoever pushed it, and the agent builds on your
commits if it tries again.

**Why is there a "Re-run CI" commit on my PR?** A required check failed for
a reason the agent judged wasn't its change, such as a flaky test or a CI
outage. The empty commit runs CI again; the message says why.

**Can the factory change CI or merge its own PR?** No. It can't change files
under `.github/workflows/`, and every PR needs a human approval.

**It gave up. Can I make it try again?** Ask an admin to retry the run; it
continues in the same session. Retrying from GitHub isn't supported yet
([#2](https://github.com/bryanesmith/playing-with-kagent/issues/2)). Or start over, as described under
[How it works](#how-it-works).

**Why doesn't the agent run the tests?** Its sandbox has no language
toolchains yet ([#5](https://github.com/bryanesmith/playing-with-kagent/issues/5)), so CI is its test run. Required checks matter.
