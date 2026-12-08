# Phase 1: kagent on kind

## Outcome
kagent 1.0 runs on a local kind cluster, and you can chat
with an agent from the `kagent` CLI. Free, and a rehearsal before EKS.

## Resources created
| Created by | Resource | Description | References |
|---|---|---|---|
| `kind create cluster` | kind cluster `kagent` | One Docker container running a Kubernetes 1.37 node | — |
| `kagent install` | kagent and Agent Substrate (Helm) | Controller, Substrate API server, egress proxy, S3-compatible snapshot store | Cluster |
| `kagent install` | Secret `kagent-anthropic` | The Anthropic API key; only the egress proxy uses it | — |
| `kagent install` | ModelConfig `default-model-config` | Provider and model | Secret |
| `kagent install` | WorkerPool | Pool of Substrate workers that run agents | — |
| `kagent install` | Harness `kagent-default` | Agent runtime: image, WorkerPool, snapshot location | WorkerPool |
| `sample-assistant.yaml` | AgentTemplate `sample-assistant` | Model and system prompt | ModelConfig |
| `sample-assistant.yaml` | Agent `sample-assistant` | The agent you chat with | AgentTemplate, Harness |

Sessions and Actors are created at runtime in Agent Substrate, not as
Kubernetes resources. Everything goes away with `kind delete cluster`.

## Important concepts
A runnable kagent 1.0 agent is three resources (`api.kagent.dev/v1alpha3`):

| Resource | Defines | Source |
|---|---|---|
| AgentTemplate | Portable **behavior**: model (via ModelConfig), system prompt, tools, skills | You |
| Agent | **Pairs** a template (`ref` or `inline`) with a Harness. This is the thing you chat with | You |
| Harness | The **runtime**: container image, WorkerPool, snapshot location | `kagent install` (`kagent-default`) |

The ModelConfig the template points at also comes from `kagent install`.

## Prerequisites
| Tool | Version | Notes |
|---|---|---|
| Docker Desktop | any recent | At least 8 GB memory; free disk space |
| kind | 0.33+ | |
| kubectl | 1.37 | Within one minor version of the cluster |
| helm | 3 | Used by `kagent install` |
| jq | any | |
| kagent CLI | 1.0.x | Use the [official install script](https://kagent.dev/install) |
| Anthropic API key | | Prepaid credits on the account; a spend limit is recommended |

## 1. Create the cluster
kagent 1.0 requires Kubernetes 1.37, the first release where
`PodCertificateRequest` and `ClusterTrustBundle` are GA and enabled by
default. Agent Substrate uses them to issue short-lived certificates to
its pods and distribute the CA that verifies them, for mutual TLS
between components.
```bash
kind create cluster --name kagent --image kindest/node:v1.37.0
kubectl --context kind-kagent get nodes        # STATUS Ready
```

## 2. Install kagent
`kagent install` has no `--context` flag; it uses the current context.
```bash
kubectl config current-context                 # must be kind-kagent
export ANTHROPIC_API_KEY=...                   # e.g. read from a password manager
kagent install --provider Anthropic
unset ANTHROPIC_API_KEY
```
This creates the Secret `kagent-anthropic`, a WorkerPool, Harnesses and
a ModelConfig. Check:
```bash
kubectl --context kind-kagent get pods -A      # all Running
kubectl --context kind-kagent get workerpools -A
```

## 3. Deploy an agent
[`manifests/sample-assistant.yaml`](../manifests/sample-assistant.yaml)
defines an AgentTemplate (model + prompt) and an Agent (template +
Harness).
```bash
kubectl --context kind-kagent apply -f manifests/sample-assistant.yaml
kagent agent get sample-assistant              # READY True (may take a minute)
```

## 4. Chat
The CLI port-forwards to the controller automatically.
```bash
export SESSION_ID=$(kagent agent session create --agent sample-assistant -o json | jq -r '.session.id')
kagent agent invoke --session $SESSION_ID --task "What is 2+2?"
kagent agent invoke --session $SESSION_ID --task "Now double it."   # 8: context kept
```

## 5. Clean up
```bash
kind delete cluster --name kagent
```

## Key findings
- **`kagent install` uses your current kube context.** It has no
  `--context` flag. Check `kubectl config current-context` first.
- **Config lives in Kubernetes; runtime state doesn't.** Agents,
  Harnesses and WorkerPools are CRDs. Sessions and Actors live in Agent
  Substrate's own API server, so inspect them with the `kagent` CLI, not
  `kubectl`.
- **gVisor works on kind out of the box**, arm64 included. No node setup
  needed.

## Troubleshooting
| Symptom | Cause | Fix |
|---|---|---|
| `failed to read Substrate chart defaults` | CLI build without the Substrate version (e.g. some package-manager builds) | Install the CLI with the official script |
| kubectl warns about version skew | Client too old for a 1.37 server | Install kubectl 1.37 |
