# software-factory

Turns labeled GitHub issues into pull requests, using a kagent coding agent
and a Kubernetes operator.

- [User guide](docs/user-guide.md): for people writing factory issues.
- [Admin guide](docs/admin-guide.md): architecture, installation and
  operations.

## Status
The guides describe the full design. What works so far:

| Feature | Works |
|---|---|
| Install on a local kind cluster, built from source | ✅ |
| FactoryRepo and FactoryRun CRDs, with validation | ✅ |
| GitHub App authentication, one token per repo | ✅ |
| Repo setup checks (`Ready` condition) | ✅ |
| Polling labeled issues | ✅ |
| Creating `Pending` FactoryRuns, counting `activeRuns` | ✅ |
| Cancelling and restarting FactoryRuns on label changes | ✅ |
| Per-repo kagent resources: git token Secret, EgressPolicy, Agent; shared ModelConfig and AgentTemplate; admission policy | ✅ |
| Agent runs: slots, sessions, the agent pushes `factory/<n>`, `done`/`blocked` results, timeouts, session cleanup | ✅ |
| Pull requests: opening, auto-merge, required checks, merged or closed | ✅ |
| Retries, `needs-human`, issue comments, the `retry` annotation | ✅ |

Planned work is in the repo's
[issues](https://github.com/bryanesmith/playing-with-kagent/issues).

## Develop
| Command | Does |
|---|---|
| `make test` | Generates code and manifests, then runs unit and envtest tests |
| `make lint` | Runs golangci-lint |
| `make build` | Builds the operator binary |
| `make chart` | Copies the generated CRDs and Role into the Helm chart, then lints it |

**Local cluster** (kind, with its own kubeconfig in `~/.kube/software-factory.yaml`):

| Command | Does |
|---|---|
| `ANTHROPIC_API_KEY=… make kind-up` | Creates the cluster if missing, then installs kagent |
| `GITHUB_APP_ID=… make deploy` | Builds the image, loads it into kind, installs or upgrades the chart. Needs the `factory-github-app` Secret (see the admin guide) |
| `make install` | Applies the CRDs (`helm upgrade` doesn't update them) |
| `GITHUB_APP_ID=… GITHUB_APP_KEY=path/to/key.pem make run` | Runs the operator from your machine instead of in the cluster |
| `make undeploy` | Uninstalls the chart; keeps the CRDs and their objects |
| `make kind-down` | Deletes the cluster |

**Main Go dependencies:**

| Module | Does |
|---|---|
| `sigs.k8s.io/controller-runtime` | The operator framework: manager, controllers, cache, leader election. Scaffolded by kubebuilder |
| `github.com/google/go-github` | Typed client for the GitHub REST API |
| `github.com/bradleyfalzon/ghinstallation` | GitHub App auth for go-github: signs the App's JWT, mints installation tokens (one per repo, limited to it) and refreshes them before they expire |
| `github.com/onsi/ginkgo`, `github.com/onsi/gomega` | Test framework for the envtest controller tests |

All GitHub calls go through `internal/githubapp`, so the controllers never
see go-github types.
