# Admin guide

The factory turns GitHub issues into pull requests. Admins run it on
Kubernetes: they onboard repos, watch runs and troubleshoot. Users only
use GitHub (see the user guide).

## Architecture

```
┌──────────────────────────── GitHub ────────────────────────────┐
│         issues  ·  pull requests  ·  CI (GitHub Actions)       │
└─────────────▲────────────────────────────────────▲─────────────┘
              │ GitHub API: poll issues,           │ git: clone,
              │ open PR, read CI, comment          │ push branch
              │                                    │ (token injected by
              │                                    │  the egress gateway)
┌─────────────┼───────────── Kubernetes ───────────┼─────────────┐
│  ┌──────────┴──────────┐              ┌──────────┴──────────┐  │
│  │ factory-operator    │  A2A, via    │ coding agent:       │  │
│  │  FactoryRepo ctrl   ├─────────────►│ Claude Code in a    │  │
│  │  FactoryRun ctrl    │  kagent      │ Substrate sandbox   │  │
│  └─────────────────────┘              └─────────────────────┘  │
└────────────────────────────────────────────────────────────────┘
```

| Component | What it is | What it does |
|---|---|---|
| **factory-operator** | Go; built with kubebuilder and controller-runtime | All deterministic logic. **FactoryRepo controller:** checks repo setup, creates the repo's kagent resources, refreshes its GitHub token, polls labeled issues, creates runs, enforces concurrency. **FactoryRun controller:** moves each run through its phases: start the agent, open the PR, watch CI, retry with CI logs, turn on auto-merge where the repo allows it, comment on the issue |
| **kagent resources** | YAML | Shared, installed by the Helm chart: AgentTemplate `factory-coder` (system prompt: implement the issue, commit, push `factory/<n>`) and ModelConfig `factory-model`. kagent's `claude-default` Harness. Per repo: see [Per-repo resources](#per-repo-resources) |
| **kagent and Agent Substrate** | Installed with `kagent install` | Run one sandboxed Claude Code session per run; retries reuse it |
| **GitHub App** | A registration in GitHub; no code | The factory's identity and permissions on GitHub |

- **The agent only uses git.** All GitHub API work (PRs, comments, labels,
  CI status) is done by the operator.
- **Nothing merges without a human approval.** Where the repo allows
  auto-merge, the factory turns it on for its PR, and GitHub merges after
  approval and green checks.
- **The agent never holds credentials.** kagent's egress gateway injects
  the repo's token into requests to `https://github.com`, and blocks all
  other outside hosts.
- **The operator can't read kagent's Secrets.** It creates, updates and
  deletes Secrets in the `kagent` namespace but can't read or list them,
  and an admission policy limits its writes to resources named `factory-*`.

The factory's resources live in the `kagent` namespace, because an Agent
must be in the same namespace as its Harness. The operator runs in
`factory-system`.

## Installation
The factory runs on a local kind cluster and is built from source. Run the
commands from `software-factory/` in a clone of this repo. Steps marked
**(macOS)** have Linux equivalents.

**Prerequisites:**

| Tool | Version | Install (macOS) |
|---|---|---|
| Docker | Docker Desktop or colima, running | [docker.com](https://www.docker.com/products/docker-desktop/) or `brew install colima docker` |
| kind | 0.33+ | `brew install kind` |
| kubectl | 1.37 | `brew install kubectl` |
| helm | 3.16+ | `brew install helm` |
| gh | any; logged in with `gh auth login` | `brew install gh` |
| Go | the version in `go.mod` | `brew install go` |
| kagent CLI | 1.0.1 | The [official install script](https://kagent.dev/install) |
| Anthropic API key | | [Anthropic Console](https://console.anthropic.com) |

1. **Create the cluster and install kagent:**
   ```bash
   export ANTHROPIC_API_KEY=…     # read by kagent install
   make kind-up
   export KUBECONFIG=~/.kube/software-factory.yaml
   ```
   This creates the kind cluster `software-factory` with its own kubeconfig,
   then runs `kagent install --provider Anthropic` (kagent and Agent
   Substrate). Every `kubectl`, `helm` and `make` command in this guide uses
   that kubeconfig, never your current context (`make` sets it itself).

   **(macOS)** To keep the key in Keychain rather than in your shell history:
   ```bash
   security add-generic-password -U -a "$USER" -s anthropic-api-key -w   # prompts for the key
   export ANTHROPIC_API_KEY="$(security find-generic-password -s anthropic-api-key -w)"
   ```
2. **Create the GitHub App:** Settings → Developer settings → GitHub Apps →
   New GitHub App.
   - Name: any name not taken on GitHub. Commits and comments show it as
     `<name>[bot]`.
   - Homepage URL: any URL, e.g. this repo's.
   - Identifying and authorizing users: leave "Request user authorization
     (OAuth)" off and the Callback URL empty. The App acts as itself, never
     on behalf of a user.
   - Webhook: uncheck **Active** (the factory polls).
   - Where it can be installed: only on this account.
   - Repository permissions:

     | Permission | Access | Used for |
     |---|---|---|
     | Metadata | Read | Required by GitHub |
     | Issues | Read and write | Read issues, comment, labels |
     | Pull requests | Read and write | Open PRs, turn on auto-merge |
     | Contents | Read and write | The agent's clone and push |
     | Checks, Commit statuses, Actions | Read | CI results and logs |
     | Administration | Read | Check the `main` ruleset during setup checks |

     No other permissions and no organization or account permissions.
     Without Workflows, the agent can't change CI.
   - Create the App and note its **App ID** (the chart's `githubApp.id`).
   - Generate a private key. A `.pem` file downloads; anyone holding it can
     act as the App. Keep a copy in a password manager or keychain, and
     delete the download once the Secret exists.

   Install the App on each repo when you onboard it (see
   [Onboarding](#onboarding)).
3. **Create the Secrets:**
   ```bash
   kubectl create namespace factory-system
   kubectl -n factory-system create secret generic factory-github-app \
     --from-file=private-key.pem=path/to/app-private-key.pem
   kubectl -n kagent create secret generic factory-anthropic \
     --from-literal=ANTHROPIC_API_KEY="$ANTHROPIC_API_KEY"
   ```
   **(macOS)** To keep the App key in Keychain and delete the `.pem`. It's
   stored base64-encoded, because Keychain prints multi-line values as hex:
   ```bash
   security add-generic-password -U -a "$USER" -s factory-github-app-key \
     -w "$(base64 -i path/to/app-private-key.pem)"
   kubectl -n factory-system create secret generic factory-github-app \
     --from-file=private-key.pem=<(security find-generic-password -s factory-github-app-key -w | base64 -d)
   ```
4. **Build and install the operator:**
   ```bash
   GITHUB_APP_ID=<app-id> make deploy
   ```
   This builds the image, loads it into kind, and runs `helm upgrade
   --install factory ./charts/software-factory -n factory-system`. To change
   other [Helm values](#configuration) afterwards:
   ```bash
   helm upgrade factory ./charts/software-factory -n factory-system --reuse-values --set <value>=<x>
   ```
5. **Check it:**
   ```bash
   kubectl -n factory-system get deploy factory-operator        # READY 1/1
   kubectl -n factory-system logs deploy/factory-operator       # "Starting manager", no errors
   kubectl -n kagent get agenttemplate factory-coder
   kubectl -n kagent get modelconfig factory-model
   ```

**Upgrade:** pull the new source and redeploy. `make deploy` applies the
CRDs first, because Helm installs them but never upgrades them:
```bash
git pull
GITHUB_APP_ID=<app-id> make deploy
```

## Custom resources
Two CRDs. Factory-wide defaults are Helm values of the operator, not a
third CRD.

### FactoryRepo
One per repo; created by the admin. The name is at most 63 characters (it's
a label value on the repo's runs).

```yaml
apiVersion: factory.bryanesmith.github.io/v1alpha1
kind: FactoryRepo
metadata:
  name: my-app
  namespace: kagent
spec:
  repo: owner/my-app
  baseBranch: main
  label: factory               # opt-in label on issues
  maxConcurrentRuns: 1
status:
  conditions:
    - type: Ready
      status: "True"
      reason: SetUp
      message: The repo is set up
  lastPollTime: "2026-12-10T15:00:00Z"
  activeRuns: 1                # runs in Coding or AwaitingCI
```

### Per-repo resources
For each FactoryRepo, the operator creates and owns these in the `kagent`
namespace. They are deleted with the FactoryRepo.

| Resource | Name | Purpose |
|---|---|---|
| Secret | `factory-my-app-token` | GitHub App installation token for this repo only, with Contents write only (clone and push); replaced 15 minutes before its 1-hour expiry |
| EgressPolicy | `factory-my-app` | Allows `https://github.com` and injects the token as the `Authorization` header |
| Agent | `factory-my-app` | AgentTemplate `factory-coder` and the Claude Code Harness, with the EgressPolicy above |

```yaml
kind: EgressPolicy
metadata:
  name: factory-my-app
  namespace: kagent
spec:
  destinations:
    - origin: https://github.com
      authentication:
        header: Authorization
        prefix: "Basic "
        secretKeyRef:
          name: factory-my-app-token
          key: credential        # base64 of x-access-token:<token>
```

The agent sends a placeholder header, which the gateway replaces:
`git -c http.https://github.com/.extraHeader='Authorization: placeholder' push`.
A run can only push to its own repo, and never to `main` (ruleset).

### FactoryRun
One per issue; created by the operator.

```yaml
apiVersion: factory.bryanesmith.github.io/v1alpha1
kind: FactoryRun
metadata:
  name: my-app-42              # repo + issue number: never duplicated
  namespace: kagent
spec:
  repoRef: my-app
  issue: 42
status:
  phase: AwaitingCI
  attempt: 1                   # up to maxAttempts
  attemptStartTime: "2026-12-10T15:01:00Z"   # times out after attemptTimeout
  sessionID: 8bd650a8-…        # kagent session, for troubleshooting
  taskID: 1f0c42e7-…           # A2A task of the attempt's message
  branch: factory/42
  pullRequest: 57
  conditions:
    - type: AgentDone          # the agent reported "done"; message = PR title
      status: "True"
      reason: Done
      message: Add a --version flag
```

A run's kagent session is deleted when the run ends (`Done` or `Cancelled`)
or is deleted; a finalizer makes sure of it. `NeedsHuman` runs keep their
session, so the agent remembers its work when it continues.

| Phase | Means |
|---|---|
| `Pending` | Waiting for a free slot: fewer than `maxConcurrentRuns` runs in `Coding` or `AwaitingCI` |
| `Coding` | The agent is working on an attempt. Starts only when the repo is `Ready`, its Agent is Ready, and a slot is free; the oldest `Pending` runs go first |
| `AwaitingCI` | The PR is open; waiting for the checks the base branch's rules require. With none required, the run moves on right away |
| `InReview` | Checks passed; waiting for a human approval and merge |
| `Done` | The PR merged |
| `NeedsHuman` | The `NeedsHuman` condition says why: `Blocked` (the agent asked a question; the message has it) or `GaveUp` (`maxAttempts` failed attempts; the message has the last failure) |
| `Cancelled` | The `Cancelled` condition says why: `NotLabeled` (the issue was closed or lost the label, before `InReview`) or the PR was closed without merging. Removing the label and adding it again restarts the run as `Pending`. Cancelling never closes the PR: close it yourself if you don't want it |

`spec` can't be changed after creation; `spec.repo` of a FactoryRepo can't
either.

## How a run works
**The operator starts an attempt** by sending the agent one message in the
run's kagent session:

```
Repo: https://github.com/owner/my-app (base branch: main)
Branch: factory/42
Git author: my-factory[bot] <12345+my-factory[bot]@users.noreply.github.com>

Issue #42: Add a --version flag

<issue body, as it was when the attempt started>
```

Commits are authored by the App's bot user, so GitHub shows them as the
App's.

The AgentTemplate's system prompt holds the fixed rules: clone, continue the
branch if it exists, read the repo's `CLAUDE.md`, make the change, commit,
push and verify the push, don't touch `.github/workflows/`, judge each
failure on a retry, and end with a JSON result.

**The agent ends its reply with one of:**

```json
{"status": "done", "title": "Add a --version flag", "summary": "- Adds …"}
{"status": "blocked", "question": "Should --version print the commit hash?"}
```

| Result | The operator |
|---|---|
| `done` | Checks the branch has new commits, opens the PR (`Closes #42`), turns on auto-merge where allowed, waits for required checks |
| `blocked` | Comments the question on the issue, adds `needs-human` and waits. When `needs-human` is removed, sends the updated issue body in the same session |

**A failed attempt** gets a retry message in the same session, so the agent
remembers what it tried:

| Failure | Retry message |
|---|---|
| A required check fails | The check's name, plus the last ~200 lines of its log (GitHub Actions) or its published output (other CI) |
| No JSON result, or invalid JSON | The expected format |
| Before the PR exists, the branch is missing or has no commits ahead of the base | "Push your commits to `factory/42`" |
| The agent's task failed or was cancelled | The task's state; "continue" |
| No reply within `attemptTimeout` | The operator cancels the task first. "Your last attempt timed out; continue" |

After `maxAttempts` failed attempts, the operator comments the last failure
and adds `needs-human`; the PR stays open. The `retry` annotation starts a
new attempt in the same session and resets the count; on a run with a
question, it sends the issue again, like removing `needs-human`. The
operator removes the annotation, and ignores it on runs that aren't
`NeedsHuman`. Removing and re-adding the `factory` label starts over with a
new session.

**The agent judges each failure** (see the system prompt): if its change
caused it, it pushes a fix; if not (a flaky test, a CI or network error),
it pushes an empty commit that re-runs CI and says why; if it's unsure, it
asks. CI is always read on the PR's head commit, whoever pushed it; the
operator logs that commit, and events name it.

## Onboarding
1. **Configure the repo** as in the user guide's best practices: auto-merge
   (optional), a `main` ruleset with at least 1 approval, required CI checks
   (optional).
2. **Install the GitHub App on the repo:** Settings → Applications → the
   factory App → Configure, then add the repo.
3. **Create the labels** (needs `gh auth login` with access to the repo):
   ```bash
   gh label create factory --repo owner/my-app
   gh label create needs-human --repo owner/my-app
   ```
4. **Apply a FactoryRepo:**
   ```yaml
   apiVersion: factory.bryanesmith.github.io/v1alpha1
   kind: FactoryRepo
   metadata:
     name: my-app
     namespace: kagent
   spec:
     repo: owner/my-app
     baseBranch: main
     label: factory
     maxConcurrentRuns: 1
   ```
   ```bash
   kubectl apply -f my-app.yaml
   ```

## Monitoring
**Check a repo is onboarded:**
```bash
kubectl -n kagent get factoryrepos              # READY=True, LAST POLL recent
kubectl -n kagent describe factoryrepo my-app   # conditions and events
kubectl -n kagent get factoryrepo my-app -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}'
```

Every `pollInterval`, and right away when its spec changes, the operator
checks each repo's setup, updates its Secret, EgressPolicy and Agent (and
its git token, when due), then lists its open issues with the label and
creates a `Pending` FactoryRun for each issue that has none.
`LAST POLL` is the last successful list. Unchanged lists cost no GitHub rate
limit (the operator sends the last ETag). `Ready=False` shows the first
problem found, in this order; a failed agent setup shows `KagentSetupFailed`,
and a failed list `AuthFailed` or `GitHubUnavailable`:

| `Ready=False` reason | Fix |
|---|---|
| `AuthFailed` | GitHub rejected the App's credentials. Check `githubApp.id` and the private key in `factory-github-app` (the key may have been deleted in GitHub) |
| `AppNotInstalled` | Install the App on the repo |
| `BaseBranchNotFound` | Fix `baseBranch` |
| `LabelMissing` | Create the labels: `factory` (or the repo's `label`) and `needs-human` |
| `ApprovalNotRequired` | The repo allows auto-merge, but no rule on the base branch requires at least 1 approval |
| `GitHubUnavailable` | GitHub returned an error or couldn't be reached; the message has details. Retried every `pollInterval` |
| `KagentSetupFailed` | The operator couldn't write the repo's Secret, EgressPolicy or Agent; the message has the API error. Check that kagent is installed and the chart's Role and admission policy are in place |

To test end to end, label a small issue `factory` and wait for the factory's
comment.

**View runs:**
```bash
kubectl -n kagent get factoryruns                                          # all runs
kubectl -n kagent get factoryruns -l factory.bryanesmith.github.io/repo=my-app  # one repo
kubectl -n kagent get factoryruns | grep -vE 'Done|Cancelled'              # in progress
```

`REASON` shows why a run is where it is: `Done` (the agent pushed its
branch), `Blocked` or `GaveUp` (`NeedsHuman`), `NotLabeled` or
`PullRequestClosed` (`Cancelled`).

**Events** (`kubectl -n kagent get events --field-selector involvedObject.kind=FactoryRepo`,
or `describe`):

| On | Reason | When |
|---|---|---|
| FactoryRepo | The `Ready` reason, e.g. `SetUp` or `LabelMissing` | `Ready` changes; `Warning` when it's `False` |
| FactoryRepo | `RunCreated` | A labeled issue got a new run |
| FactoryRun | `NotLabeled` | The run was cancelled: its issue was closed or lost the label |
| FactoryRun | `Restarted` | The issue was labeled again; the run is `Pending` |
| FactoryRun | `Started` | An attempt started on the run's branch; the factory comments on the issue |
| FactoryRun | `Retrying` (Warning) | An attempt failed; the message says why, and the next attempt started |
| FactoryRun | `Answered` | `needs-human` was removed from a question; the updated issue went to the agent |
| FactoryRun | `Retried` | The `retry` annotation started a new attempt |
| FactoryRun | `RetryIgnored` (Warning) | The `retry` annotation was on a run that isn't `NeedsHuman` |
| FactoryRun | `CommentFailed`, `LabelFailed` (Warning) | A comment or label change on the issue failed; the run goes on |
| FactoryRun | `Done` | The agent pushed the branch; the message has the PR title |
| FactoryRun | `Blocked` (Warning) | The agent asked a question; the factory commented it and added `needs-human` |
| FactoryRun | `GaveUp` (Warning) | The last of `maxAttempts` attempts failed; the factory commented and added `needs-human` |
| FactoryRun | `PullRequestOpened` | The PR is open; the message has its number |
| FactoryRun | `AutoMergeFailed` (Warning) | GitHub refused auto-merge; the run goes on, and a human merges |
| FactoryRun | `ChecksPassed` | Required checks passed; the run is `InReview` |
| FactoryRun | `Merged` | The PR merged; the run is `Done` |
| FactoryRun | `PullRequestClosed` | The PR was closed without merging; the run is `Cancelled` |

## Troubleshooting
**An issue was labeled, but no run started:**

| Check | How |
|---|---|
| The repo is `Ready` and `LAST POLL` is recent | `kubectl -n kagent get factoryrepos` |
| The repo is at `maxConcurrentRuns` | `ACTIVE` column; the issue waits for a free slot |
| Why the operator skipped the issue | `kubectl -n kagent describe factoryrepo my-app`: the `Ready` condition and events |
| The operator is healthy | `kubectl -n factory-system logs deploy/factory-operator` |

**A run is stalled or failing:**

| Look at | How |
|---|---|
| Phase, attempt, last error | `kubectl -n kagent describe factoryrun my-app-42` |
| What the agent did | `kagent agent session get <sessionID> --user-id factory-operator`, or the kagent dashboard. The operator's sessions belong to the user `factory-operator` |
| Why CI failed | The pull request's Checks tab |
| What the operator did | Operator logs, filtered by the run name |
| The operator's kagent sessions | `kubectl -n kagent port-forward svc/kagent-controller 8083`, then `kagent agent session list --user-id factory-operator` |

| Symptom | Cause and fix |
|---|---|
| Logs say `unknown field "status.…"` | The CRDs in the cluster are older than the operator. `make deploy` (or `kubectl apply -f charts/software-factory/crds`) updates them |
| `GaveUp` with "status.taskID wasn't saved" | Same: old CRDs. Update them, then start over |

| Action | How |
|---|---|
| Retry | `kubectl -n kagent annotate factoryrun my-app-42 factory.bryanesmith.github.io/retry=now` |
| Cancel | Remove the `factory` label from the issue (an open PR stays open); in `InReview`, close the PR |
| Start over | Remove the label, wait one `pollInterval`, add it again. A new session, but the agent continues from `factory/<n>` if it exists; delete the branch for a clean start |

## Configuration
| What | Where | How |
|---|---|---|
| A repo's branch, label, concurrency | FactoryRepo | Edit the YAML, `kubectl apply` |
| Model, polling, attempts | Helm values (below) | `helm upgrade`; new attempts use them |
| Agent system prompt | `charts/software-factory/files/system-prompt.md` | Edit, then `helm upgrade`; new runs use it |
| Which repos the factory can reach | GitHub App installation | Add or remove repos in GitHub |
| GitHub App private key | Secret `factory-github-app` | Generate a new key in the App's settings, replace the Secret, `kubectl -n factory-system rollout restart deploy/factory-operator` (the key is read at startup), then delete the old key in GitHub |
| Offboard a repo | FactoryRepo | `kubectl -n kagent delete factoryrepo my-app` (cancels its runs), then remove the repo from the App |

**Helm values:**

| Value | Default | Meaning |
|---|---|---|
| `model` | `claude-opus-5-5` | Model in ModelConfig `factory-model`. `claude-haiku-5-5` is much cheaper for testing; `make deploy` uses it unless you set `MODEL=…` |
| `pollInterval` | `60s` | How often each FactoryRepo checks its setup and polls for labeled issues |
| `maxAttempts` | `3` | Attempts per run before `needs-human` |
| `attemptTimeout` | `30m` | How long an attempt may take before it counts as failed |
| `githubApp.id` | (required) | The GitHub App's ID |
| `githubApp.privateKeySecret` | `factory-github-app` | Secret in `factory-system` with `private-key.pem` |
| `anthropic.apiKeySecret` | `factory-anthropic` | Secret in `kagent` with `ANTHROPIC_API_KEY` |
| `image.repository`, `image.tag` | `ghcr.io/bryanesmith/factory-operator`, the chart's `appVersion` | Operator image. Not published yet ([#1](https://github.com/bryanesmith/playing-with-kagent/issues/1)); `make deploy` builds and loads it |
| `resources` | requests 10m CPU, 64Mi; limit 128Mi | Operator container resources |

## Security
| Risk | Control |
|---|---|
| The agent leaks or misuses the GitHub token | It never has it: the egress gateway injects it into requests to `https://github.com` only. All other outside hosts are blocked |
| A run touches another repo | Each repo has its own token, narrowed to that repo, valid 1 hour, refreshed by the operator |
| The agent changes CI or merges its own work | The App has no Workflows permission; the `main` ruleset requires a human approval and blocks force pushes |
| Prompt injection through the issue | Only collaborators can add the `factory` label. The agent sees only the title and body as they were at pickup, never comments. Its work still needs green checks and a human approval |
| The operator reads kagent's Secrets | Its Role allows create, update and delete on Secrets in `kagent`, but not get or list. Its App key reaches it only as a file mounted into its pod; it can't read any Secret through the API |
| The operator changes what the admin set up | Its Role can read FactoryRepos and write only their status. It can create FactoryRuns, but not delete them |
| The operator overwrites kagent's resources | A ValidatingAdmissionPolicy allows its service account to write Agents and EgressPolicies in `kagent` only when they're named `factory-*`, and Secrets only when they're named `factory-*-token` (so not `factory-anthropic` or kagent's own) |
| A leaked git token | It can only clone and push to one repo (Contents write), and expires within an hour |

## Costs
The factory doesn't track spending. Model usage is billed to the Anthropic
key in `factory-anthropic`. Use a key in its own Anthropic Console workspace,
with a spend limit and alerts.

## FAQ
**Which model should I use?** `claude-opus-5-5` (the default) for real
work: it handled multi-file features with tests on the first attempt.
`claude-haiku-5-5` costs far less and is fine for testing the factory, but
expect more questions and retries.

**Which kagent version?** The factory is tested with kagent 1.0.1, and its
kagent Go client is pinned to that release.

**What happens if the operator restarts mid-run?** Nothing is lost. A run's
state is in its status; the new operator picks it up from its phase, and the
agent keeps working in its kagent session meanwhile.

**I upgraded the chart and runs fail with unknown status fields.** Helm
doesn't upgrade CRDs; see [Troubleshooting](#troubleshooting).

**How many repos and runs can it handle?** Each repo runs up to
`maxConcurrentRuns` at once. Each controller reconciles one object at a time,
and finished FactoryRuns stay until you delete them; both are fine for a
handful of repos ([#3](https://github.com/bryanesmith/playing-with-kagent/issues/3), [#4](https://github.com/bryanesmith/playing-with-kagent/issues/4)).

**Can issue authors retry a run that gave up?** Not from GitHub yet
([#2](https://github.com/bryanesmith/playing-with-kagent/issues/2)); use the `retry` annotation.

**Can the agent run the repo's tests?** Not yet: the sandbox has no
language toolchains and egress only to GitHub ([#5](https://github.com/bryanesmith/playing-with-kagent/issues/5)).

## Uninstall
1. **Delete the FactoryRepos.** This cancels their runs and deletes the
   per-repo resources:
   ```bash
   kubectl -n kagent delete factoryrepos --all
   ```
2. **Uninstall the chart:**
   ```bash
   helm uninstall factory -n factory-system
   ```
3. **Delete the CRDs,** which Helm leaves in place:
   ```bash
   kubectl delete crd factoryrepos.factory.bryanesmith.github.io \
     factoryruns.factory.bryanesmith.github.io
   ```
4. **Delete the Secrets** you created, and the GitHub App.

To remove everything at once, delete the cluster: `make kind-down`. Then
delete the GitHub App. Branches, pull requests and comments in GitHub stay.
