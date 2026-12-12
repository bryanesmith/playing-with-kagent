# software-factory

Turns labeled GitHub issues into pull requests, using a kagent coding agent
and a Kubernetes operator.

- [User guide](docs/user-guide.md): for people writing factory issues.
- [Admin guide](docs/admin-guide.md): architecture, installation and
  operations.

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
