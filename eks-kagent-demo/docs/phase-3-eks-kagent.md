# Phase 3: kagent on EKS

## Outcome
kagent 1.0 runs on the Phase 2 EKS cluster, and you can chat with an
agent from the `kagent` CLI. A Makefile creates, tests and tears down
everything with a few commands.

## Resources created
Added to `infra/cluster/` in this phase:

| File | Resource | Description | Depends on |
|---|---|---|---|
| `storage.tf` | `aws_eks_addon.pod_identity_agent` | EKS Pod Identity agent (DaemonSet); gives chosen pods their own IAM role | cluster |
| `storage.tf` | `aws_iam_role.ebs_csi` | Role trusted by `pods.eks.amazonaws.com` (`sts:AssumeRole`, `sts:TagSession`) | — |
| `storage.tf` | `aws_iam_role_policy_attachment.ebs_csi` | `AmazonEBSCSIDriverPolicy` | EBS CSI role |
| `storage.tf` | `aws_eks_addon.ebs_csi` | EBS CSI driver; default StorageClass `ebs-csi-default-sc`; Pod Identity association for `ebs-csi-controller-sa` | cluster, EBS CSI role, node group, Pod Identity agent, policy |
| `eks.tf` | `aws_eks_addon.vpc_cni` (changed) | `enableNetworkPolicy = "true"`: enforces Kubernetes NetworkPolicies | cluster |

The `cluster` stack now creates 30 resources.

Created in Kubernetes by `kagent install` and the manifest:

| Namespace | What | Notes |
|---|---|---|
| `kagent` | Controller, UI, tools, Postgres, Harnesses (`kagent-default`, `claude-default`, `codex-default`), ModelConfig, WorkerPool | Postgres uses a 1 Gi PVC |
| `ate-system` | Agent Substrate: API server, controller, IdP, `atelet` (DaemonSet), egress proxy, router, rustfs | rustfs (snapshot store) uses a 1 Gi PVC; 11 NetworkPolicies |
| `podcertificate-controller-system` | Pod certificate controller | Issues short-lived pod certificates |
| `kagent` | AgentTemplate and Agent `sample-assistant` | From [`manifests/sample-assistant.yaml`](../manifests/sample-assistant.yaml) |

Created by controllers, outside OpenTofu state: 2 EBS volumes (one per
PVC, by the EBS CSI driver) and extra ENIs on the node (by vpc-cni, when
pods outgrow the first ENI's IPs).

## Prerequisites
| Requirement | Notes |
|---|---|
| [Phase 2](phase-2-eks.md) | The `cluster` stack, SSO login, `AWS_PROFILE` set |
| [Phase 1](phase-1-kind.md) tools | kubectl 1.37, helm 3, jq, kagent CLI 1.0.x |
| Anthropic API key | In `ANTHROPIC_API_KEY` for the install step only |

## Makefile
| Target | Does |
|---|---|
| `make up` | Applies the `cluster` stack (your current IP on the API allowlist), updates kubeconfig (context `kagent-lab`), lists nodes. Safe to rerun |
| `make kagent` | `kagent install --provider Anthropic` on the `kagent-lab` context, then deploys the sample agent |
| `make smoke` | Waits for the agent, then checks a two-turn chat keeps context |
| `make down` | Kubernetes cleanup, then destroy, then `make check` (see step 5) |
| `make check` | Lists leftovers in the region (clusters, instances, NAT gateways, EIPs, EBS volumes, load balancers, unattached ENIs, non-default security groups); fails if any |

`apply` and `destroy` ask for confirmation; pass `TOFU_FLAGS=-auto-approve`
to skip it. A full unattended cycle (about 40 minutes):
```bash
make up kagent smoke TOFU_FLAGS=-auto-approve; make down TOFU_FLAGS=-auto-approve
```
The `;` runs `make down` even if an earlier step fails.

## 1. Check what `kagent install` needs
Before installing on a new kind of cluster, render the install:
```bash
ANTHROPIC_API_KEY=dummy kagent install --provider Anthropic --dry-run
```
This writes a `kagent-install/` directory (Helm commands and values) to
the current directory; keep it out of Git. Render the charts with
`helm template` and look for PVCs, `type: LoadBalancer` Services and
node privileges. For kagent 1.0.1 on EKS:

| Finding | What EKS needs |
|---|---|
| PVCs (rustfs, and Postgres from the CLI) with no StorageClass set | A storage driver and a default StorageClass |
| NetworkPolicies isolate Substrate components | A network plugin that enforces them |
| No LoadBalancer Services | Nothing |

## 2. Add storage and NetworkPolicy enforcement
- **EBS CSI driver** as a managed add-on, with
  `defaultStorageClass = { enabled = true }` in `configuration_values`.
- **Pod Identity** for its controller. Nodes require IMDSv2 with a hop
  limit of 1, so pods can't use the node role's credentials.
- **`enableNetworkPolicy = "true"`** on the vpc-cni add-on.

```bash
make up
kubectl --context kagent-lab get storageclass        # ebs-csi-default-sc (default)
kubectl --context kagent-lab -n kube-system get pods | grep -E 'ebs-csi|pod-identity'
aws eks list-pod-identity-associations --cluster-name kagent-lab --region us-east-2
```

## 3. Install kagent
```bash
export ANTHROPIC_API_KEY=...                   # e.g. read from a password manager
make kagent
unset ANTHROPIC_API_KEY
kubectl --context kagent-lab get pods -A       # all Running or Completed
kubectl --context kagent-lab get pvc -A        # rustfs-data, kagent-postgresql: Bound
kubectl --context kagent-lab get workerpools -A
```

## 4. Chat
```bash
make smoke
```
Or by hand, as in Phase 1:
```bash
export SESSION_ID=$(kagent agent session create --agent sample-assistant -o json | jq -r '.session.id')
kagent agent invoke --session $SESSION_ID --task "What is 2+2?"
kagent agent invoke --session $SESSION_ID --task "Now double it."   # 8: context kept
```

## 5. Tear down
```bash
make down
```
`make down` runs in this order:

| Step | Why |
|---|---|
| Delete the agent and the `kagent` and `ate-system` namespaces; wait for all PVs to go | The EBS CSI driver deletes the volumes only while it's running |
| Destroy the node group only | Lets the node terminate first |
| Delete `available` ENIs named `aws-K8S-*` in the lab VPC | vpc-cni can leave these behind; they block the subnet and the cluster security group |
| Destroy the rest | |
| `make check` | Confirms nothing is left |

## Key findings
- **Render before you install.** A dry run and `helm template` showed the
  storage and NetworkPolicy needs before anything failed.
- **Pods can't use the node role on AL2023.** IMDSv2 with a hop limit of 1
  blocks pods from node credentials. Give AWS-calling pods their own role
  with Pod Identity.
- **Teardown risk comes from controllers.** EBS volumes, vpc-cni ENIs and
  the EKS cluster security group aren't in OpenTofu state. Delete
  Kubernetes resources while their controllers run, and check for
  leftovers afterwards.
- **The workload changes what gets created.** With about 25 pods, vpc-cni
  attached a second ENI. A teardown tested on an empty cluster didn't
  exercise this.
- **The same manifest works on kind and EKS.**
  `manifests/sample-assistant.yaml` was applied unchanged.

## Troubleshooting
| Symptom | Cause | Fix |
|---|---|---|
| EBS CSI add-on stuck `CREATING`; controller in `CrashLoopBackOff` with "no EC2 IMDS role found" | Pod can't reach node credentials (IMDS hop limit 1) | Use Pod Identity for the controller |
| `tofu destroy` stuck on a subnet | An ENI left in the subnet (often `aws-K8S-*`, `available`) | `aws ec2 describe-network-interfaces --filters Name=subnet-id,Values=<subnet>`; delete the leftover ENI |
| `tofu destroy` stuck on the VPC | A leftover security group (often `eks-cluster-sg-…`) | `aws ec2 describe-security-groups --filters Name=vpc-id,Values=<vpc>`; delete the leftover group |
