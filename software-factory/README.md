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
