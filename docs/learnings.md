# Learnings

Overviews of the technologies used in this repo. Each topic starts with the
concepts, then shows code from the projects.

| # | Topic | Used in |
|---|---|---|
| 1 | [AWS accounts and identity](#1-aws-accounts-and-identity) | eks-kagent-demo |
| 2 | [AWS network architecture](#2-aws-network-architecture) | eks-kagent-demo |
| 3 | [OpenTofu](#3-opentofu) | eks-kagent-demo |
| 4 | [Kubernetes fundamentals](#4-kubernetes-fundamentals) | Both |
| 5 | [kubectl and plugins](#5-kubectl-and-plugins) | Both |
| 6 | [Kubernetes RBAC and admission](#6-kubernetes-rbac-and-admission) | Both |
| 7 | [Admission webhooks](#7-admission-webhooks) | software-factory |
| 8 | [kind](#8-kind) | Both |
| 9 | [EKS](#9-eks) | eks-kagent-demo |
| 10 | [Helm](#10-helm) | Both |
| 11 | [How operators work](#11-how-operators-work) | software-factory |
| 12 | [Kubebuilder and controller-runtime](#12-kubebuilder-and-controller-runtime) | software-factory |
| 13 | [GitHub Apps](#13-github-apps) | software-factory |
| 14 | [kagent](#14-kagent) | Both |
| 15 | [Agent Substrate](#15-agent-substrate) | Both |
| 16 | [A2A](#16-a2a) | software-factory |

---

## 1. AWS accounts and identity

### Concepts
**AWS Organizations** groups accounts under one **management account**, with
one consolidated bill that still breaks costs down per account.

```
Management account (billing, Organizations, Identity Center; no workloads)
└── Root
    ├── OU: Sandbox ── SCPs apply here
    │   └── Member account: kagent-lab   ← workloads, budgets, cluster
    └── OU: ...
```

- **Member account per project.** Isolation (a mistake can't touch other
  work), its own budget, and you can close it when done.
- **Keep the management account empty.** It controls the whole organization,
  and Service Control Policies don't apply to it.
- **OU (organizational unit):** a folder of accounts. Use one when several
  accounts need the same **SCPs** (Service Control Policies). An SCP is a
  ceiling on what any identity in an account may do; it grants nothing itself.

**Root user.** Each account's root user can do anything, including closing the
account. **Centralized root access management** deletes member accounts' root
credentials and blocks recovery through a password reset email, which stops
account takeover by email. Root-only tasks become short, audited sessions
started from the management account.

**IAM Identity Center (SSO).** One login, with MFA, for all accounts:

| Term | Means |
|---|---|
| **User / group** | People, in Identity Center's own directory (or an external IdP) |
| **Permission set** | A template of policies, e.g. `AdministratorAccess` |
| **Assignment** | User or group + permission set + account. Creates a role `AWSReservedSSO_<set>_…` in that account |
| **Access portal URL** | Where people sign in |

Identity Center lives in one Region. Moving it means recreating it, which
loses users, groups, permission sets, assignments and the portal URL.

**Why SSO over access keys.** Access keys never expire, and they leak through
dotfiles, shell history and Git. SSO gives short-lived role credentials
(hours), behind MFA.

```mermaid
sequenceDiagram
  participant You as aws CLI
  participant IC as Identity Center
  participant STS as AWS STS
  You->>IC: aws sso login (browser + MFA)
  IC-->>You: SSO token (cached in ~/.aws/sso/cache)
  You->>IC: get role credentials (account, permission set)
  IC->>STS: assume AWSReservedSSO_AdministratorAccess
  STS-->>You: temporary keys (cached in ~/.aws/cli/cache)
  You->>STS: any API call, signed with temporary keys
```

**Budgets.** AWS Budgets emails when actual or forecast spend crosses a
threshold. Data refreshes a few times a day, so alerts can arrive hours late.
- Put budgets in a **separate, long-lived stack**. Destroying the cluster
  stack must not delete its own alarms.
- **A daily budget resets each day.** It catches a spike, not a slow leak:
  an idle cluster costing a little every day may never cross a daily
  threshold. A monthly budget with forecast alerts catches that.

### Code
CLI login with a named profile:

```bash
aws configure sso                         # once: portal URL, Region, account, role → profile
aws sso login --profile <profile>         # each day
aws sts get-caller-identity --profile <profile>
# → "Arn": "arn:aws:sts::<account>:assumed-role/AWSReservedSSO_AdministratorAccess_…/<user>"
env | grep AWS_                           # stale exported keys override profiles
```

Budgets with several alerts, using a `dynamic` block
(`eks-kagent-demo/infra/bootstrap/budgets.tf`):

```hcl
locals {
  monthly_alerts = [
    { type = "ACTUAL", threshold = 50 },
    { type = "ACTUAL", threshold = 80 },
    { type = "ACTUAL", threshold = 100 },
    { type = "FORECASTED", threshold = 100 },
  ]
}

resource "aws_budgets_budget" "monthly" {
  name         = "kagent-lab-monthly"
  budget_type  = "COST"
  limit_amount = tostring(var.monthly_budget) # from TF_VAR_monthly_budget; not in Git
  limit_unit   = "USD"
  time_unit    = "MONTHLY"

  dynamic "notification" {
    for_each = local.monthly_alerts
    content {
      comparison_operator        = "GREATER_THAN"
      threshold                  = notification.value.threshold
      threshold_type             = "PERCENTAGE"
      notification_type          = notification.value.type
      subscriber_email_addresses = [var.alert_email]
    }
  }
}
```

---

## 2. AWS network architecture

### Concepts
**VPC (Virtual Private Cloud).** A private network in one AWS Region, with an
IP range such as `10.0.0.0/16` (65,536 addresses). Nothing in it can reach the
internet, or be reached from it, until you add gateways and routes.

```
                               Internet
                                  ▲
                                  │
┌─ VPC 10.0.0.0/16 ───────────────┼────────────────────────────────────────┐
│                       ┌─────────┴────────┐                               │
│                       │ Internet gateway │  1:1 public IP ↔ private IP   │
│                       └─────────▲────────┘                               │
│  ┌─ AZ a ───────────────────────┼──────┐  ┌─ AZ b ─────────────────────┐ │
│  │ ┌─ Public subnet 10.0.0.0/20 ┴────┐ │  │ ┌─ Public subnet /20 ────┐ │ │
│  │ │  NAT gateway + Elastic IP       │ │  │ │  (load balancers)      │ │ │
│  │ │  route table: 0.0.0.0/0 → IGW   │ │  │ │  0.0.0.0/0 → IGW       │ │ │
│  │ └──────────────▲──────────────────┘ │  │ └────────────────────────┘ │ │
│  │                │ SNAT to the EIP    │  │                            │ │
│  │ ┌─ Private subnet 10.0.32.0/20 ───┐ │  │ ┌─ Private subnet /20 ───┐ │ │
│  │ │  nodes, pods, EKS ENIs          │ │  │ │  nodes, EKS ENIs       │ │ │
│  │ │  route table: 0.0.0.0/0 → NAT ──┼─┼──┼─┼─ 0.0.0.0/0 → NAT (AZ a)│ │ │
│  │ └─────────────────────────────────┘ │  │ └────────────────────────┘ │ │
│  └─────────────────────────────────────┘  └────────────────────────────┘ │
│  every route table also has: 10.0.0.0/16 → local                         │
└──────────────────────────────────────────────────────────────────────────┘
        ▲ EKS control plane (AWS-owned VPC) places ENIs in the private subnets
```

**Subnets.** Slices of the VPC's range, each in one **Availability Zone
(AZ)**, which is one or more separate data centers. A subnet is **public** or
**private** only because of its route table:

| Subnet | Default route (`0.0.0.0/0`) | Used for |
|---|---|---|
| Public | → internet gateway | NAT gateway, internet-facing load balancers |
| Private | → NAT gateway | Nodes, EKS control-plane network interfaces |

`map_public_ip_on_launch` only decides whether instances get a public IP. It
doesn't make a subnet public. AWS reserves 5 addresses in every subnet: `.0`
(network), `.1` (VPC router), `.2` (DNS), `.3` (reserved) and the last one
(broadcast).

**Gateways.**
- **Internet gateway (IGW):** the VPC's door to the internet. It maps each
  public IP 1:1 to a private IP; it doesn't hide anything.
- **NAT gateway:** lets private subnets make outbound connections, and nothing
  inbound. It rewrites the source address to its **Elastic IP** (SNAT) and
  tracks connections so replies get back. It sits in a public subnet because
  it needs that subnet's route to the IGW.

**Route tables.** Each subnet is associated with one route table. The most
specific matching route wins (**longest-prefix match**), so the built-in
`local` route (`10.0.0.0/16`) keeps traffic inside the VPC, and `0.0.0.0/0`
catches everything else. A subnet with no association falls back to the VPC's
**main route table**, which has only `local`. Nothing fails; the subnet just
has no internet access. That makes it a quiet bug.

**Two route tables, two places.** The instance's OS has a simple table: its own
subnet, and a default route to the subnet's `.1` router. The VPC route table
is the real routing. AWS's **Nitro** hardware enforces it outside the
instance, along with security groups, so a compromised instance can't bypass
either one. The destination IP in the packet never changes on the way; only
NAT rewrites the source.

**Security groups vs route tables.** Route tables decide *where* packets can
go. **Security groups** are stateful firewalls on each network interface that
decide *what* is allowed. The VPC's default security group is locked down (no
rules) so nothing uses it by accident.

**Tracing a request.** A pod calling `api.anthropic.com`:

```
pod/node (private subnet)
  → private route table: 0.0.0.0/0 → NAT gateway   (source becomes the EIP)
  → public route table:  0.0.0.0/0 → IGW
  → internet
reply: EIP → IGW → NAT (connection tracking) → local route → node
```

**What private subnets buy you.** No inbound path to nodes exists, even if a
NodePort is opened or a security group is wrong. They don't stop outbound
traffic (data exfiltration), traffic between pods, or attacks through an
exposed load balancer. Those need security groups, NetworkPolicies and egress
controls.

**EKS specifics.**
- EKS needs subnets in at least two AZs.
- Private subnets are large (`/20` = 4,096 addresses) because with the VPC
  CNI, every pod gets a VPC IP.
- The control plane runs in an AWS-owned VPC. Its network interfaces appear
  in your private subnets. The public API endpoint can be limited to an admin
  IP range, while nodes use the private endpoint (which needs VPC DNS
  hostnames).
- Subnet tags tell the AWS Load Balancer Controller where to put load
  balancers: `kubernetes.io/role/elb` (public) and
  `kubernetes.io/role/internal-elb` (private).
- One NAT gateway is cheaper than one per AZ, but if its AZ fails, the
  private subnets lose outbound access. Fine for a lab, not for production.
  NAT gateways bill per hour, so tear labs down.

### Code
From `eks-kagent-demo/infra/cluster/vpc.tf` (OpenTofu). Two public and two
private `/20` subnets across two AZs:

```hcl
resource "aws_vpc" "main" {
  cidr_block           = "10.0.0.0/16"
  enable_dns_support   = true
  enable_dns_hostnames = true # needed for the EKS private endpoint
}

# Strip all rules from the default security group.
resource "aws_default_security_group" "default" {
  vpc_id = aws_vpc.main.id
}

# cidrsubnet(/16, 4, i) = the i-th /20: public 0-1, private 2-3.
resource "aws_subnet" "private" {
  count             = 2
  vpc_id            = aws_vpc.main.id
  availability_zone = local.azs[count.index]
  cidr_block        = cidrsubnet("10.0.0.0/16", 4, count.index + 2)
  tags = { "kubernetes.io/role/internal-elb" = "1" }
}

resource "aws_nat_gateway" "main" {
  allocation_id = aws_eip.nat.id
  subnet_id     = aws_subnet.public[0].id
  # The IGW must be attached first; tofu can't infer this from references.
  depends_on = [aws_internet_gateway.main]
}

# What makes the private subnets private: default route to the NAT.
resource "aws_route_table" "private" {
  vpc_id = aws_vpc.main.id
  route {
    cidr_block     = "0.0.0.0/0"
    nat_gateway_id = aws_nat_gateway.main.id
  }
}

# Without this, the subnet silently uses the main route table (no internet).
resource "aws_route_table_association" "private" {
  count          = 2
  subnet_id      = aws_subnet.private[count.index].id
  route_table_id = aws_route_table.private.id
}
```

The EKS cluster puts its endpoint interfaces in the private subnets and limits
the public endpoint to one IP range:

```hcl
vpc_config {
  subnet_ids              = aws_subnet.private[*].id
  endpoint_private_access = true
  endpoint_public_access  = true
  public_access_cidrs     = [var.admin_cidr] # your IP /32, from TF_VAR_admin_cidr
}
```

Inspecting it:

```bash
aws ec2 describe-route-tables --filters Name=vpc-id,Values=<vpc-id> \
  --query 'RouteTables[].{assoc:Associations[].SubnetId,routes:Routes[].[DestinationCidrBlock,GatewayId||NatGatewayId]}'
aws ec2 describe-nat-gateways --query 'NatGateways[].{id:NatGatewayId,ip:NatGatewayAddresses[0].PublicIp,state:State}'
```

---

## 3. OpenTofu

### Concepts
**OpenTofu** is an open-source fork of Terraform: the same HCL language and
providers, run with `tofu` instead of `terraform`. You declare the resources
you want; OpenTofu works out what to create, change or delete.

```
 *.tf files ──┐
              ├──► tofu plan ──► plan file ──► tofu apply ──► AWS API
 state file ──┘     (diff: config vs state                        │
      ▲              vs real resources)                           │
      └───────────────── records IDs and attributes ◄─────────────┘
```

| Term | Means |
|---|---|
| **Provider** | A plugin that talks to one API (e.g. `hashicorp/aws`). Versions pinned in `.terraform.lock.hcl`, which you commit |
| **Resource** | Something OpenTofu creates and owns: `resource "aws_vpc" "main"` |
| **Data source** | Something it only reads: `data "aws_availability_zones" "available"` |
| **State** | OpenTofu's record of what it created, mapping names to real IDs. Without it, OpenTofu doesn't know a resource exists |
| **Stack** | A directory with its own state. Split by lifecycle: long-lived `bootstrap` (budgets) vs daily `cluster` |
| **Variable** | An input. `TF_VAR_<name>` env vars keep private values (budget, email, IP) out of Git |

**The dependency graph.** OpenTofu orders work from references:
`subnet_id = aws_subnet.public[0].id` means "the subnet first". It runs
independent resources in parallel, and **destroy runs the graph in reverse**.
That's why the IGW and Elastic IP wait for the NAT gateway on destroy.

**`depends_on` is for runtime needs, not values.** A reference proves the
other resource *exists*, not that it's *ready*. Examples from the EKS stack:
- The NAT gateway needs the IGW attached, but doesn't reference it.
- Nodes need their IAM policies attached, and the `vpc-cni` add-on running, or
  they stay NotReady. On destroy, the policies must stay until the nodes are
  gone.

**`count` and `for_each`** create several copies: `count` by index (two
subnets), `for_each` by key (three policy attachments). Prefer `for_each`
when items can be removed; removing from the middle of a `count` list
renumbers, and recreates, everything after it.

**What state doesn't know.** Resources created by AWS or by controllers aren't
in state:
- EKS creates access entries, a cluster security group, Auto Scaling groups
  and network interfaces. They're removed with their parent.
- Kubernetes controllers create EBS volumes and load balancers. They're
  removed only if the controller is still running when you delete the
  Kubernetes object. Otherwise they leak and keep billing, so delete
  Kubernetes resources before `tofu destroy`, then check for leftovers.

### Code
A stack with local state and pinned providers (`infra/cluster/versions.tf`):

```hcl
terraform {
  required_version = "~> 1.13"
  required_providers {
    aws = { source = "hashicorp/aws", version = "~> 6.0" }
  }
  backend "local" {
    path = "../../.tfstate/cluster.tfstate" # git-ignored
  }
}
```

`for_each` over a set, and `depends_on` for ordering (`iam.tf`, `eks.tf`):

```hcl
resource "aws_iam_role_policy_attachment" "node" {
  for_each = toset([
    "AmazonEKSWorkerNodePolicy",
    "AmazonEKS_CNI_Policy",
    "AmazonEC2ContainerRegistryPullOnly",
  ])
  role       = aws_iam_role.node.name
  policy_arn = "arn:aws:iam::aws:policy/${each.value}"
}

resource "aws_eks_node_group" "main" {
  # ...
  depends_on = [
    aws_iam_role_policy_attachment.node, # attached before nodes join; kept until they're gone
    aws_eks_addon.vpc_cni,               # or nodes stay NotReady
    aws_eks_addon.kube_proxy,
  ]
}
```

The daily workflow:

```bash
export TF_VAR_admin_cidr="$(curl -s -4 https://checkip.amazonaws.com)/32"
tofu -chdir=infra/cluster init
tofu -chdir=infra/cluster plan -out=cluster.tfplan    # review: "26 to add"
tofu -chdir=infra/cluster apply cluster.tfplan
tofu -chdir=infra/cluster plan                        # "No changes": idempotent
tofu -chdir=infra/cluster state list                  # what OpenTofu owns
tofu -chdir=infra/cluster destroy
```

---

## 4. Kubernetes fundamentals

### Concepts
**Kubernetes** runs containers on a set of machines (**nodes**) and keeps them
in the state you declared. Everything is an **object** (Pod, Deployment,
Service...) stored in the API server; **controllers** watch objects and act
to make reality match.

```
┌──────────────────────── Control plane ─────────────────────────┐
│                                                                │
│   kubectl ──► kube-apiserver ◄──► etcd (the only state store)  │
│                  ▲      ▲                                      │
│                  │      └──── kube-scheduler (picks a node)    │
│                  └─────────── kube-controller-manager          │
│                               (Deployment, ReplicaSet, Node,   │
│                                ServiceAccount, GC controllers) │
└──────────────────▲─────────────────────────────────────────────┘
                   │ watch / status
┌─ Node ───────────┼───────────────────────────────────────────┐
│  kubelet ── starts pods via the container runtime (containerd)│
│  kube-proxy ── Service IP → pod IP rules                      │
│  CNI plugin ── pod networking (kindnet, VPC CNI)              │
│  ┌──────┐ ┌──────┐                                            │
│  │ pod  │ │ pod  │                                            │
│  └──────┘ └──────┘                                            │
└───────────────────────────────────────────────────────────────┘
```

| Component | Does |
|---|---|
| **kube-apiserver** | The front door: authentication, authorization, admission, validation. The only thing that talks to etcd |
| **etcd** | Key-value store holding all objects |
| **kube-scheduler** | Picks a node for each new pod (resources, affinity, taints) |
| **kube-controller-manager** | Runs the built-in reconcile loops: Deployments → ReplicaSets → Pods, garbage collection, namespaces, ServiceAccounts |
| **kubelet** | On each node: runs the pods assigned to it, reports status |
| **kube-proxy** | On each node: programs rules so Service IPs reach pods |
| **CoreDNS** | Cluster DNS: `<svc>.<ns>.svc.cluster.local` |

**`kube-system`** is the namespace for cluster components. On kind and other
self-managed clusters you see the control plane there as static pods (`etcd-*`,
`kube-apiserver-*`, `kube-controller-manager-*`, `kube-scheduler-*`), plus
CoreDNS, kube-proxy and the CNI. On EKS, AWS runs the control plane, so you
only see CoreDNS, kube-proxy, `aws-node` (VPC CNI) and add-ons.

**Core objects.**

| Object | Is |
|---|---|
| **Pod** | One or more containers sharing a network namespace and volumes. The unit of scheduling |
| **Deployment** | Desired replicas of a pod template; rolls out changes through ReplicaSets |
| **DaemonSet** | One pod per node (kube-proxy, `atelet`) |
| **Service** | A stable virtual IP and DNS name in front of pods chosen by labels |
| **Namespace** | A scope for names, RBAC and quotas |
| **ServiceAccount** | An identity for pods |
| **ConfigMap / Secret** | Configuration; Secrets are base64, not encrypted, unless etcd encryption is on |
| **PersistentVolumeClaim** | A request for storage, filled by a storage driver |
| **Lease** | A small lock object, used for leader election |
| **Event** | A short-lived note about an object ("Scheduled", "Pulled", "BackOff") |

**Spec and status.** Most objects have a `spec` (what you want, written by
you) and a `status` (what is, written by a controller). Controllers are
**level-based**: they compare the two whenever anything changes, rather than
reacting to individual events. A missed event is fixed by the next look.

**Labels and selectors.** Key/value pairs on objects (`app=web`). Services,
Deployments and `kubectl -l` select by them. Annotations are similar but not
for selection (notes, tool settings).

**How a request is handled:**

```
request → authentication → authorization (RBAC) → mutating admission
        → schema validation → validating admission → etcd → watchers notified
```

**Port-forward data path.** `kubectl port-forward svc/x 8080:80`: kubectl
listens on `127.0.0.1:8080`, picks **one** pod behind the Service at start
(no load balancing), and opens an upgraded stream (WebSocket or SPDY) to the
API server → kubelet → raw TCP into the pod's network namespace. It needs only
the `pods/portforward` permission; nothing is exposed outside the cluster.

### Code
A Deployment and a Service that selects its pods:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: demo}
spec:
  replicas: 2
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}          # must match the selector
    spec:
      serviceAccountName: web               # otherwise the namespace's "default" SA
      containers:
        - name: web
          image: nginx:1.29
          ports: [{containerPort: 80}]
          resources:
            requests: {cpu: 50m, memory: 64Mi}   # scheduling
            limits: {memory: 128Mi}              # OOM-killed above this
---
apiVersion: v1
kind: Service
metadata: {name: web, namespace: demo}
spec:
  selector: {app: web}
  ports: [{port: 80, targetPort: 80}]
```

Looking around:

```bash
kubectl get pods -n kube-system -o wide      # control plane and node agents
kubectl get --raw /readyz?verbose            # API server health checks
kubectl get events -n demo --sort-by=.lastTimestamp
kubectl get deploy web -n demo -o jsonpath='{.status.readyReplicas}'
```

---

## 5. kubectl and plugins

### Concepts
**kubectl** is the Kubernetes command-line client. Every command is one or
more REST calls to the API server; `-v=6` shows them.

**kubeconfig** tells kubectl where and as whom:

```
kubeconfig (~/.kube/config, or $KUBECONFIG)
├── clusters:  name → API server URL + CA certificate
├── users:     name → credentials (client cert, token, or exec plugin)
└── contexts:  name → cluster + user + default namespace
    current-context: kind-kagent
```

- **Context** = cluster + user + namespace. `--context` overrides it for one
  command, which is safer in scripts than switching the default.
- **Exec credentials:** EKS kubeconfigs run `aws eks get-token` to mint a
  short-lived token on each call (see [EKS](#9-eks)).
- A **separate kubeconfig file per cluster** (`KUBECONFIG=...`) makes it
  impossible to hit the wrong cluster by default. software-factory's kind
  cluster uses one.
- **Version skew:** kubectl should be within one minor version of the server.
  `kubectl version` (without `--client`) shows both.

**Command families.**

| Purpose | Commands |
|---|---|
| Read | `get`, `describe` (includes Events), `explain`, `api-resources`, `logs`, `events` |
| Write | `apply` (declarative: create or update), `create` (fails if it exists), `edit`, `patch`, `delete`, `annotate`, `label` |
| Workloads | `rollout status/restart/undo`, `scale` |
| Access | `port-forward`, `exec`, `cp`, `auth can-i`, `auth whoami` |
| Config | `config get-contexts`, `config use-context`, `config current-context` |

**Output.** `-o wide`, `-o yaml` (find a field's path), `-o jsonpath=…` (print
one field), `-o name`, `--watch` (`-w`).

**Debugging a pod**, in order: `get` (status), `describe` (Events: scheduling,
image pulls, probes), `logs` (`--previous` for the crashed run, `-c` for one
container), then `get events`.

**Plugins.** A **kubectl plugin** is any executable on `PATH` named
`kubectl-<name>`. `kubectl <name> args...` runs it, passing the arguments and
environment (including `KUBECONFIG`).
- Dashes become subcommands: `kubectl-factory-runs` → `kubectl factory runs`.
  Underscores in the file name match dashes in the command.
- Plugins can't override built-in commands. `kubectl plugin list` shows what's
  found.
- kubectl doesn't parse a plugin's flags; the plugin handles `--context` and
  `-n` itself (most just pass them on to `kubectl`).
- **Krew** is the plugin manager (`kubectl krew install ctx ns tree`), with a
  public index of plugins.
- Any language works: a shell script for small helpers, Go (with
  `k8s.io/cli-runtime` for the standard flags) for real tools.

### Code
Everyday commands:

```bash
kubectl get pods -A -o wide                                  # all namespaces, node and IP
kubectl -n kagent get factoryruns -l factory.bryanesmith.github.io/repo=my-app
kubectl api-resources --api-group=api.kagent.dev             # does a CRD exist?
kubectl explain workerpool.spec --recursive                  # a CRD's fields, without docs
kubectl get nodes -o jsonpath='{.items[*].status.nodeInfo.kubeletVersion}'
kubectl logs -f deploy/factory-operator -n factory-system    # one pod of the Deployment
kubectl auth can-i create secrets -n kagent \
  --as=system:serviceaccount:factory-system:factory-operator # check another identity
kubectl create configmap x --from-literal=a=1 --dry-run=client -o yaml | kubectl apply -f -
                                                             # render locally, apply idempotently
```

A small plugin, `kubectl-factory` (make it executable and put it on `PATH`):

```bash
#!/usr/bin/env bash
# kubectl factory runs [-n NAMESPACE]: runs that aren't finished.
set -euo pipefail
cmd=${1:-}; shift || true
case "$cmd" in
  runs) kubectl get factoryruns "$@" | grep -vE ' (Done|Cancelled) ' ;;
  *)    echo "usage: kubectl factory runs [kubectl flags]" >&2; exit 1 ;;
esac
```

```bash
kubectl plugin list            # /path/to/kubectl-factory
kubectl factory runs -n kagent
```

---

## 6. Kubernetes RBAC and admission

### Concepts
Each API request passes three gates:

```
             who are you?          may you do this?        is this object OK?
request ──► authentication ──► authorization (RBAC) ──► admission (+ schema) ──► etcd
            client cert, token,   Roles + Bindings        webhooks, policies,
            OIDC, EKS IAM token   (allow-only)            CRD validation
```

**Authentication** establishes a username and groups. Kubernetes has no User
objects; humans come from certificates, OIDC or cloud tokens. Pods use
**ServiceAccounts**, which appear as
`system:serviceaccount:<namespace>:<name>`. kind's admin certificate is in
the group `system:masters`, which bypasses RBAC entirely.

**RBAC** (role-based access control) decides what an identity may do:

```mermaid
flowchart LR
  subgraph who[Subjects]
    U[User]
    G[Group]
    SA[ServiceAccount]
  end
  RB["RoleBinding<br/>(namespace X)<br/>or ClusterRoleBinding<br/>(all namespaces)"]
  R["Role (rules in one namespace)<br/>or ClusterRole (reusable rules)"]
  who -- subjects --> RB -- roleRef --> R
```

| Object | Scope |
|---|---|
| **Role** | Rules for one namespace |
| **ClusterRole** | Rules for cluster-scoped resources (nodes, CRDs), or a reusable template |
| **RoleBinding** | Grants a Role or ClusterRole, **in its own namespace only** |
| **ClusterRoleBinding** | Grants a ClusterRole in all namespaces |

- **The binding sets the scope**, not the role and not the subject's
  namespace. A RoleBinding to a ClusterRole grants those rules only in the
  binding's namespace.
- **Rules allow; nothing denies.** Everything not granted is denied.
  Permissions from several bindings add up (union).
- A rule is **apiGroups + resources + verbs** (`get`, `list`, `watch`,
  `create`, `update`, `patch`, `delete`). Subresources are separate:
  `pods/log`, `pods/portforward`, `<crd>/status`.
- **"Create but not read":** grant `create`, omit `get`/`list`. The
  software-factory operator can write Secrets in `kagent` but never read them.
- `resourceNames` lists **exact** names; there are no patterns.
- **The default ServiceAccount.** A pod without `serviceAccountName` uses its
  namespace's `default` SA, which can do almost nothing (discovery, self
  checks). Don't bind roles to it, or every pod in the namespace inherits
  them; give each workload its own SA.
- **"Works with `make run`, forbidden in the cluster":** `make run` uses your
  admin identity. Only the in-cluster pod uses the operator's Role.

**Least privilege in practice:** grant only the verbs the code calls, per
resource and subresource. For an operator, kubebuilder generates the Role from
`+kubebuilder:rbac` markers next to the code that needs them.

**Admission** runs after RBAC and can reject (validating) or change (mutating)
objects. **ValidatingAdmissionPolicy (VAP)** is built in (GA since 1.30): rules
written in **CEL** run inside the API server, with no webhook to host. It fills
RBAC's gaps, such as "this ServiceAccount may only write objects named
`factory-*`". A policy says what to check; a **binding** says where it applies
and what to do on failure (`Deny`, `Warn`, `Audit`).
Admission webhooks, the older and more flexible way, are
[topic 7](#7-admission-webhooks).

### Code
The software-factory operator's Role (generated from markers) and its binding:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: factory-operator, namespace: kagent}
rules:
  - apiGroups: [factory.bryanesmith.github.io]
    resources: [factoryrepos]
    verbs: [get, list, watch]                 # read-only: the admin owns FactoryRepos
  - apiGroups: [factory.bryanesmith.github.io]
    resources: [factoryrepos/status, factoryruns/status]
    verbs: [update]
  - apiGroups: [factory.bryanesmith.github.io]
    resources: [factoryruns]
    verbs: [get, list, watch, create]         # no delete
  - apiGroups: [events.k8s.io]
    resources: [events]
    verbs: [create, patch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: factory-operator, namespace: kagent}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: factory-operator}
subjects:
  - {kind: ServiceAccount, name: factory-operator, namespace: factory-system}
```

A VAP that limits one ServiceAccount's Secret writes to `factory-*` names:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata: {name: factory-names}
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: [""]
        apiVersions: [v1]
        operations: [CREATE, UPDATE, DELETE]
        resources: [secrets]
  matchConditions:
    - name: is-factory-operator
      expression: request.userInfo.username == "system:serviceaccount:factory-system:factory-operator"
  validations:
    - expression: request.name.startsWith("factory-")
      message: the factory operator may only write objects named factory-*
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata: {name: factory-names}
spec:
  policyName: factory-names
  validationActions: [Deny]
  matchResources:
    namespaceSelector:
      matchLabels: {kubernetes.io/metadata.name: kagent}
```

Checking permissions:

```bash
SA=system:serviceaccount:factory-system:factory-operator
kubectl auth can-i --list -n kagent --as=$SA
kubectl auth can-i get secrets -n kagent --as=$SA        # no
kubectl auth whoami                                      # your own username and groups
```

---

## 7. Admission webhooks

### Concepts
**Admission control** is the last gate before the API server stores an
object (see [topic 6](#6-kubernetes-rbac-and-admission)). It runs only for
writes (create, update, delete, connect), never for reads. It runs in two
phases:

```
                   ┌───────────── mutating admission ─────────────┐                ┌──────────── validating admission ────────────┐
request ─► RBAC ─► │ mutating webhooks, MutatingAdmissionPolicy    │ ─► schema   ─► │ ValidatingAdmissionPolicy, validating webhooks│ ─► etcd
                   │ (may change the object; run one after another)│    + CRD CEL   │ (may only allow/deny; run in parallel)        │
                   └───────────────────────────────────────────────┘                └───────────────────────────────────────────────┘
```

Mutation comes first, so validators see the final object. One "deny"
anywhere rejects the request.

**A validating admission webhook** is an HTTPS endpoint you run, usually a
Service in the cluster. A **ValidatingWebhookConfiguration** tells the API
server which requests to send to it:

```mermaid
sequenceDiagram
  participant C as kubectl / controller
  participant A as API server
  participant W as Webhook (your Service)
  C->>A: CREATE FactoryRepo
  A->>A: authn, RBAC, mutation, schema
  A->>W: POST AdmissionReview (request: user, operation, object, oldObject)
  W-->>A: AdmissionReview (response: allowed, message, warnings)
  alt allowed
    A->>A: store in etcd
    A-->>C: 201 Created (+ warnings)
  else denied
    A-->>C: 403/422 with the webhook's message
  end
```

Key fields of a webhook entry:

| Field | Means |
|---|---|
| `rules` | Which API groups, resources and operations to send |
| `namespaceSelector`, `objectSelector` | Narrow it by labels, e.g. skip `kube-system` |
| `matchConditions` | CEL filters run in the API server before calling out (cheap) |
| `clientConfig` | The Service (or URL) and `caBundle`, the CA that signed the webhook's TLS certificate |
| `failurePolicy` | `Fail` (reject if the webhook is down or times out) or `Ignore` (let it through) |
| `timeoutSeconds` | 1–30, default 10. The request waits this long |
| `sideEffects` | `None` or `NoneOnDryRun`; required, so `--dry-run=server` is safe |
| `admissionReviewVersions` | `[v1]` |

**Things that bite:**
- **TLS is mandatory.** The API server only calls HTTPS, and checks the
  certificate against `caBundle`. Most setups use **cert-manager**, which
  issues the certificate and injects the CA into the configuration.
- **A down webhook with `failurePolicy: Fail` blocks every matching write.**
  This includes the webhook's own Deployment if it matches its own pods, which
  can lock you out. Exclude system and the webhook's own namespaces.
- **Latency adds up.** Every matching write waits for the call.
- **The webhook sees the object, not the intent.** It gets
  `oldObject` and `object` and must work out what changed. It also sees
  `dryRun`, and must not act on dry runs.
- **Validating webhooks must be side-effect free.** Another validator can
  still reject the request after yours allowed it.

**Webhook or ValidatingAdmissionPolicy?**

| | ValidatingAdmissionPolicy (VAP) | Validating webhook |
|---|---|---|
| Runs | Inside the API server | Your server, over HTTPS |
| Language | CEL expressions | Any (Go, Python, OPA…) |
| Can look up other objects | Only via `paramKind` params | Yes, anything (API, GitHub…) |
| Ops cost | None: no pods, no TLS, no outage risk | Deployment, certificates, HA |
| Good for | Field and name rules, "who may write what" | Checks that need outside data or real code |

Prefer a VAP (or CRD validation markers) when CEL can say it; reach for a
webhook only when it can't. Tools such as **OPA Gatekeeper** and
**Kyverno** are validating (and mutating) webhooks with their own policy
languages.

**Other webhooks in Kubernetes:**

| Webhook | Called when | Typical use |
|---|---|---|
| **Mutating admission webhook** (`MutatingWebhookConfiguration`) | Before validation, on writes | Defaults, sidecar injection (Istio), adding labels. Returns a JSON patch. Can run again (`reinvocationPolicy: IfNeeded`) if a later mutator changes the object |
| **MutatingAdmissionPolicy** | Same phase, but in the API server | The CEL counterpart of a mutating webhook (newer than VAP; check it's enabled in your Kubernetes version) |
| **CRD conversion webhook** (`spec.conversion.strategy: Webhook`) | Reading or writing a CRD in a version other than the stored one | Converting `v1alpha1` ↔ `v1` when fields change shape. Kubebuilder scaffolds it with `--conversion` |
| **Authentication webhook** (`TokenReview`) | Every request with a bearer token the API server can't verify itself | Mapping external tokens to users. EKS's IAM authentication works this way |
| **Authorization webhook** (`SubjectAccessReview`) | After authentication, alongside RBAC | Central policy engines. Configured by API server flags, so not available on managed control planes |
| **Audit webhook backend** | After requests, in batches | Sending the audit log to an external system |

Only the admission and conversion webhooks are Kubernetes objects you can
create with `kubectl`; the authentication, authorization and audit webhooks
are API server flags, which managed services such as EKS set for you.

### Code
software-factory uses a VAP, not a webhook: its rule (the operator may only
write objects named `factory-*`) fits in one CEL expression (topic 6). The
dev kind cluster has no admission webhooks at all, only VAPs:

```bash
kubectl get validatingwebhookconfigurations,mutatingwebhookconfigurations
kubectl get validatingadmissionpolicies
# factory-operator-names (ours) and sandboxconfig-assets (from the kagent stack)
```

For comparison, the same kind of rule as a webhook. The configuration, with
cert-manager injecting the CA:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingWebhookConfiguration
metadata:
  name: factory-validator
  annotations:
    cert-manager.io/inject-ca-from: factory-system/factory-webhook-cert   # fills caBundle
webhooks:
  - name: vfactoryrepo.factory.bryanesmith.github.io
    rules:
      - apiGroups: [factory.bryanesmith.github.io]
        apiVersions: [v1alpha1]
        operations: [CREATE, UPDATE]
        resources: [factoryrepos]
    clientConfig:
      service: {name: factory-webhook, namespace: factory-system, path: /validate-factoryrepo, port: 443}
    failurePolicy: Fail
    timeoutSeconds: 5
    sideEffects: None
    admissionReviewVersions: [v1]
```

What goes over the wire (trimmed):

```json
// request from the API server
{"apiVersion": "admission.k8s.io/v1", "kind": "AdmissionReview",
 "request": {"uid": "705ab4f5-…", "operation": "CREATE",
             "resource": {"group": "factory.bryanesmith.github.io", "version": "v1alpha1", "resource": "factoryrepos"},
             "userInfo": {"username": "kubernetes-admin"},
             "object": {"spec": {"repo": "owner/my-app", "maxConcurrentRuns": 0}},
             "dryRun": false}}

// response: echo the uid, allow or deny
{"apiVersion": "admission.k8s.io/v1", "kind": "AdmissionReview",
 "response": {"uid": "705ab4f5-…", "allowed": false,
              "status": {"code": 422, "message": "maxConcurrentRuns must be at least 1"}}}
```

In Go, controller-runtime handles TLS, decoding and the response; you write a
typed validator (`kubebuilder create webhook --programmatic-validation`
scaffolds this):

```go
type FactoryRepoValidator struct{}

func (FactoryRepoValidator) ValidateCreate(ctx context.Context, r *v1alpha1.FactoryRepo) (admission.Warnings, error) {
	if r.Spec.MaxConcurrentRuns < 1 {
		return nil, errors.New("maxConcurrentRuns must be at least 1")
	}
	return nil, nil
}
// ValidateUpdate(ctx, oldObj, newObj) and ValidateDelete(ctx, obj) follow the same shape.

// In main.go: serves /validate-… on the manager's webhook server (port 9443).
err := ctrl.NewWebhookManagedBy(mgr, &v1alpha1.FactoryRepo{}).
	WithValidator(FactoryRepoValidator{}).
	Complete()
```

Debugging:

```bash
kubectl apply --dry-run=server -f repo.yaml   # runs admission without storing
kubectl get events -A | grep -i webhook       # "failed calling webhook …" = TLS, DNS or timeout
```

---

## 8. kind

### Concepts
**kind** (Kubernetes IN Docker) runs a Kubernetes cluster where each **node is
a Docker container**. It's free, starts in about a minute, and is disposable,
which makes it good for development and for rehearsing before a cloud cluster.

```
Your machine
└── Docker
    └── container "software-factory-control-plane"   (image kindest/node:v1.37.0)
        ├── systemd
        ├── containerd ── runs all pods on this "node"
        ├── kubelet
        └── static pods: etcd, kube-apiserver, kube-controller-manager, kube-scheduler
            pods: coredns, kube-proxy, kindnet (CNI), local-path-provisioner (storage)
```

- **Node image:** `kindest/node:vX.Y.Z` picks the Kubernetes version.
- **Context:** `kind create cluster --name kagent` adds context `kind-kagent`
  to your kubeconfig, or to the file given with `--kubeconfig`.
- **Images:** the node's containerd can't see your Docker images.
  `kind load docker-image` copies a locally built image into the nodes, with
  no registry. Use a fixed tag and `imagePullPolicy: IfNotPresent` (`:latest`
  defaults to `Always`, which tries a registry).
- **Storage:** `local-path-provisioner` gives PVCs a directory on the node.
- **Networking:** no cloud load balancers. Reach services with
  `kubectl port-forward`.
- **Access:** an admin client certificate (`system:masters`), with no cloud
  identity.

| | kind | EKS |
|---|---|---|
| Control plane | Visible pods in `kube-system` | Managed by AWS, invisible |
| Nodes | Docker containers on your machine | EC2 instances in your VPC |
| Identity | Admin client certificate | IAM → access entries |
| Load balancers | None (port-forward) | AWS load balancers |
| Storage | local-path (node directory) | EBS CSI (per-AZ volumes) |
| Cost | Free | Per hour (control plane, nodes, NAT) |

gVisor works on kind out of the box, including on arm64, which is why kagent's
sandboxes run there with no node setup.

### Code
A cluster with its own kubeconfig, a local image, and cleanup:

```bash
kind create cluster --name software-factory --image kindest/node:v1.37.0 \
  --kubeconfig ~/.kube/software-factory.yaml
export KUBECONFIG=~/.kube/software-factory.yaml
kubectl get nodes                                      # one node, Ready

docker build -t factory-operator:dev .
kind load docker-image factory-operator:dev --name software-factory

docker ps --filter name=software-factory               # the "node" is a container
kind export logs ./kind-logs --name software-factory   # when something breaks
kind delete cluster --name software-factory
```

A multi-node cluster, from a config file:

```yaml
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
  - role: worker
  - role: worker
```

---

## 9. EKS

### Concepts
**Amazon EKS** runs the Kubernetes control plane for you. You run the nodes
(or let AWS manage them as a node group) and the networking add-ons.

```
┌─ AWS-owned account ────────────────┐     ┌─ Your account / VPC ──────────────────────┐
│ EKS control plane                  │     │ private subnets                           │
│  apiserver, etcd, scheduler,       │ ENI │  managed node group (EC2, AL2023)         │
│  controller-manager (HA, patched)  ├────►│   kube-system: aws-node (VPC CNI),        │
│ public endpoint (your IP only)     │     │   kube-proxy, coredns, ebs-csi,           │
└────────────────────────────────────┘     │   eks-pod-identity-agent                  │
                                           └───────────────────────────────────────────┘
```

| AWS manages | You manage |
|---|---|
| Control plane: availability, patching, etcd backups | Node groups (size, instance type, AMI), add-on versions |
| Version upgrades (you trigger them) | Workloads, RBAC, NetworkPolicies, storage classes |

**Add-ons.** `vpc-cni` gives each pod a real VPC IP from the subnet (so
subnets need to be large). `kube-proxy` and `coredns` are the usual
components. **Managed add-ons** are versioned and upgraded by EKS. With
`bootstrap_self_managed_addons = false`, EKS installs no unmanaged copies.
NetworkPolicies are accepted but **not enforced** unless the VPC CNI's
`enableNetworkPolicy` is on. The API never warns you.

**Authentication chain** for one `kubectl` call:

```mermaid
sequenceDiagram
  participant K as kubectl
  participant A as aws eks get-token
  participant E as EKS API server
  participant S as AWS STS
  K->>A: exec plugin (from kubeconfig)
  A-->>K: token = presigned STS GetCallerIdentity URL
  K->>E: request + bearer token
  E->>S: call the presigned URL
  S-->>E: role ARN (e.g. AWSReservedSSO_AdministratorAccess)
  E->>E: access entry for the role → Kubernetes user + groups / access policy
  E->>E: RBAC, admission, ...
```

- **Access entries** (authentication mode `API`) map IAM principals to
  Kubernetes identities. They replace the old `aws-auth` ConfigMap.
  `bootstrap_cluster_creator_admin_permissions` makes whoever created the
  cluster an admin.
- **Two IAM roles:** a **cluster role** the EKS service assumes (to place
  network interfaces in your subnets) and a **node role** EC2 instances assume
  (join the cluster, assign pod IPs, pull images).

**Pod credentials.** AL2023 nodes require IMDSv2 with a **hop limit of 1**.
The pod's extra network hop means it can't reach the node's instance metadata,
so pods can't borrow the node role. That's by design. Give AWS-calling pods
their own role with **EKS Pod Identity**: an agent DaemonSet, plus an
association of (namespace, ServiceAccount) → IAM role. Example: the EBS CSI
controller crashed with "no EC2 IMDS role found" until it got one.

**Storage.** The **EBS CSI driver** turns PVCs into EBS volumes. EBS volumes
live in one AZ, so its StorageClass uses `WaitForFirstConsumer`: the volume is
created only once a pod is scheduled, in that pod's AZ. Volumes, extra network
interfaces and load balancers are made by controllers, outside OpenTofu
state. Delete the Kubernetes objects while those controllers still run, or the
AWS resources leak.

**Render before installing.** `helm template` or an installer's dry run shows
what a chart needs (PVCs, `LoadBalancer` Services, privileges, NetworkPolicies)
before you hit failures on a new cluster type.

### Code
Pod Identity for the EBS CSI controller (`infra/cluster/storage.tf`):

```hcl
resource "aws_iam_role" "ebs_csi" {
  name = "kagent-lab-ebs-csi"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "pods.eks.amazonaws.com" }   # Pod Identity, not EC2
      Action    = ["sts:AssumeRole", "sts:TagSession"]
    }]
  })
}

resource "aws_eks_addon" "ebs_csi" {
  cluster_name         = aws_eks_cluster.main.name
  addon_name           = "aws-ebs-csi-driver"
  configuration_values = jsonencode({ defaultStorageClass = { enabled = true } })
  pod_identity_association {
    role_arn        = aws_iam_role.ebs_csi.arn
    service_account = "ebs-csi-controller-sa"
  }
}
```

Connecting and checking:

```bash
aws eks update-kubeconfig --name kagent-lab --region <region> --alias kagent-lab
kubectl --context kagent-lab get nodes -o wide         # private IP, no external IP
kubectl --context kagent-lab -n kube-system get pods   # aws-node, kube-proxy, coredns
aws eks list-access-entries --cluster-name kagent-lab
aws eks list-pod-identity-associations --cluster-name kagent-lab
kubectl --context kagent-lab get storageclass          # ebs-csi-default-sc (default)
```

---

## 10. Helm

### Concepts
**Helm** packages Kubernetes manifests as **charts** and installs them as
**releases**.

```
chart/                         values.yaml  +  --set / -f overrides
├── Chart.yaml (name, version)            │
├── values.yaml (defaults)                ▼
├── crds/        ───────────────► helm install/upgrade ──► API server
└── templates/*.yaml ── Go templates ──► rendered YAML      │
                                                           ▼
                              release "factory", revision N (stored as a Secret
                              sh.helm.release.v1.factory.vN in the release namespace)
```

| Term | Means |
|---|---|
| **Chart** | A directory (or `.tgz`) of templates and default values |
| **Values** | Inputs to the templates: `values.yaml`, overridden by `-f file` and `--set key=value` |
| **Release** | One installed instance of a chart, with a name and namespace |
| **Revision** | Each install, upgrade or rollback adds one; `helm rollback` goes back |

**Templates** use Go templates plus Sprig functions:
`{{ .Values.image.tag }}`, `{{ include "factory.labels" . }}`,
`{{ .Release.Namespace }}`. `required "message" .Values.x` fails rendering if
a value is missing, so a missing setting is caught at install time, not as a
crashing pod.

**CRDs are special.** Files in `crds/` are installed on the **first install
only**. Helm never upgrades or deletes them (deleting a CRD deletes every
object of that type). So you update CRDs yourself, e.g. `kubectl apply -f
crds/` (`make install` in software-factory).

**Useful habits.**
- `helm upgrade --install` is idempotent: it installs or upgrades.
- `helm template` renders locally. Read it before installing third-party
  charts, to see what they create.
- `helm lint` catches template errors (CI runs it).
- `--reuse-values` keeps the previous release's values on upgrade, and
  `helm get values` shows them.
- Secrets don't belong in values: values end up in the release Secret and in
  shell history. Reference an existing Secret by name instead.

### Code
From `software-factory/charts/software-factory`. Values:

```yaml
pollInterval: 60s
githubApp:
  id: ""                                  # required; set at deploy time
  privateKeySecret: factory-github-app    # an existing Secret, mounted as a file
resources:
  requests: {cpu: 10m, memory: 64Mi}
  limits: {memory: 128Mi}
```

Template excerpt (`templates/deployment.yaml`):

```yaml
      containers:
        - name: operator
          image: "{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}"
          args:
            - --github-app-id={{ required "githubApp.id is required" .Values.githubApp.id }}
            - --github-app-key=/etc/factory/github-app/private-key.pem
            - --poll-interval={{ .Values.pollInterval }}
          volumeMounts:
            - {name: github-app, mountPath: /etc/factory/github-app, readOnly: true}
      volumes:
        - name: github-app
          secret:
            secretName: {{ .Values.githubApp.privateKeySecret }}
            items: [{key: private-key.pem, path: private-key.pem}]
```

Commands:

```bash
helm lint charts/software-factory --set githubApp.id=1
helm template factory charts/software-factory --set githubApp.id=1 | less
helm upgrade --install factory charts/software-factory -n factory-system --create-namespace \
  --set githubApp.id=$GITHUB_APP_ID
helm list -n factory-system
helm history factory -n factory-system
helm get values factory -n factory-system
helm rollback factory 3 -n factory-system
```

---

## 11. How operators work

### Concepts
An **operator** extends Kubernetes with your own resource types and a
controller that acts on them. Users declare *what* they want in a **custom
resource**; the controller works out *how*.

```mermaid
flowchart LR
  U[Admin] -- kubectl apply --> API[(API server)]
  API -- watch events --> Q[Work queue<br/>keys: namespace/name]
  Q --> R[Reconcile]
  R -- read spec, observe world --> API
  R -- call outside systems --> GH[GitHub, kagent...]
  R -- create/update children, write status --> API
  R -- requeue after / on error --> Q
```

**Custom Resource Definitions (CRDs)** add a type to the API server: its
group, version, kind, OpenAPI schema (with validation), and subresources.
After that, `kubectl get factoryrepos` works like any built-in type.
- **Schema validation** rejects bad objects before they're stored: patterns,
  ranges, enums, defaults, and **CEL rules** (`self == oldSelf` makes a field
  immutable).
- **Status subresource:** `status` is written through `/status`, by the
  controller only, so users' `spec` edits and the controller's status updates
  don't overwrite each other. Status can't be set when creating an object.
- **Printer columns** make `kubectl get` show useful fields.

**The reconcile loop.**
- **Level-based, not edge-based.** Reconcile gets only a key (namespace/name),
  not "what changed". It reads the current state and makes it right. A missed
  event is fixed by the next reconcile.
- **Idempotent.** Running it twice does no harm: "create if missing", not
  "create".
- **Requeue.** Return `RequeueAfter` to poll outside systems (the factory
  polls GitHub every 60 s), or an error to retry with backoff.
- **One key at a time.** The same object is never reconciled concurrently;
  different objects can be, with more workers.

**Status conventions.**
- **Conditions:** a list of `{type, status, reason, message,
  lastTransitionTime, observedGeneration}`, e.g. `Ready=False`,
  `reason: LabelMissing`. Reasons are CamelCase and stable; messages are for
  humans.
- **`metadata.generation`** goes up on every spec change.
  **`observedGeneration`** in a condition says which spec it describes.
- Write status only when it changed, to avoid needless writes and watch
  events.

**Ownership and cleanup.**
- An **owner reference** on a child (`ownerReferences: [{kind: FactoryRepo,
  name: my-app, controller: true}]`) lets the garbage collector delete the
  child with its owner. Owner and child must be in the same namespace.
- A **finalizer** is a key in `metadata.finalizers` that blocks deletion until
  the controller removes it. Use one to clean up things outside Kubernetes
  (e.g. delete a kagent session) before the object goes away.

**Events** (`Normal`/`Warning`, reason, message) are recorded on objects for
operators of the system: `kubectl describe` shows them; they expire after
about an hour.

**Typical shape of a controller**, as in software-factory:

```
FactoryRepo (admin's spec)
   │ reconcile every pollInterval
   ├─► check GitHub setup ──► status.conditions[Ready]
   ├─► list labeled issues (ETag) ──► status.lastPollTime
   ├─► create FactoryRun per new issue (owner ref + label) ──► event RunCreated
   ├─► cancel runs whose issue lost the label
   └─► count runs in Coding/AwaitingCI ──► status.activeRuns
```

### Code
A CRD type with validation and status, in Go (kubebuilder generates the YAML
from the markers):

```go
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=frepo
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="name must be at most 63 characters"
type FactoryRepo struct {
    metav1.TypeMeta   `json:",inline"`
    metav1.ObjectMeta `json:"metadata,omitzero"`
    Spec              FactoryRepoSpec   `json:"spec"`
    Status            FactoryRepoStatus `json:"status,omitzero"`
}

type FactoryRepoSpec struct {
    // +kubebuilder:validation:Pattern=`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`
    // +kubebuilder:validation:XValidation:rule="self == oldSelf",message="repo is immutable"
    Repo string `json:"repo"`

    // +kubebuilder:default=1
    // +kubebuilder:validation:Minimum=1
    // +kubebuilder:validation:Maximum=10
    MaxConcurrentRuns int32 `json:"maxConcurrentRuns,omitempty"`
}
```

A reconcile skeleton:

```go
func (r *FactoryRepoReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
    var repo v1alpha1.FactoryRepo
    if err := r.Get(ctx, req.NamespacedName, &repo); err != nil {
        return ctrl.Result{}, client.IgnoreNotFound(err) // deleted: nothing to do
    }
    before := repo.Status.DeepCopy()

    ready := r.checkSetup(ctx, &repo.Spec)               // observe the world
    ready.ObservedGeneration = repo.Generation
    changed := meta.SetStatusCondition(&repo.Status.Conditions, ready)

    if !equality.Semantic.DeepEqual(before, &repo.Status) { // write only on change
        if err := r.Status().Update(ctx, &repo); err != nil {
            return ctrl.Result{}, err                     // retried with backoff
        }
    }
    if changed {
        r.Recorder.Eventf(&repo, nil, corev1.EventTypeNormal, ready.Reason, "CheckSetup", "%s", ready.Message)
    }
    return ctrl.Result{RequeueAfter: r.PollInterval}, nil  // poll again
}
```

Creating an owned child:

```go
run := &v1alpha1.FactoryRun{
    ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", repo.Name, n), Namespace: repo.Namespace,
        Labels: map[string]string{"factory.bryanesmith.github.io/repo": repo.Name}},
    Spec: v1alpha1.FactoryRunSpec{RepoRef: repo.Name, Issue: n},
}
_ = controllerutil.SetControllerReference(&repo, run, r.Scheme) // GC deletes it with the repo
if err := r.Create(ctx, run); err != nil && !apierrors.IsAlreadyExists(err) {
    return ctrl.Result{}, err
}
```

---

## 12. Kubebuilder and controller-runtime

### Concepts
**controller-runtime** is the Go library for writing controllers.
**Kubebuilder** is the scaffolding tool and conventions around it: it creates
the project layout, Makefile and test setup, and runs **controller-gen** to
turn Go markers into CRDs, RBAC and DeepCopy code.

```
┌─ Manager (one process) ──────────────────────────────────────────────────┐
│  Cache (informers) ◄── watch ── API server     Leader election (Lease)   │
│    │ reads                                      Health / ready probes    │
│    ▼                                            Metrics (optional)       │
│  Client: reads from the cache, writes to the API server                  │
│                                                                          │
│  Controller "factoryrepo"                Controller "factoryrun"         │
│   For(FactoryRepo) + predicates           For(FactoryRun)                │
│   Owns(...) / Watches(...)                                               │
│   work queue (dedup, rate limit) ──► Reconcile(key), MaxConcurrent=1     │
│  Event recorder                                                          │
└──────────────────────────────────────────────────────────────────────────┘
```

| Piece | Does |
|---|---|
| **Manager** | Owns the shared cache, client, scheme, leader election, probes and controllers; `mgr.Start` runs them all |
| **Cache / informers** | One watch per type, kept in memory. Reads are local and cheap, but can be slightly stale |
| **Client** | `Get`/`List` from the cache; `Create`/`Update`/`Delete`/`Status().Update` to the API server. On a conflict (stale `resourceVersion`), the write fails; reconcile again |
| **Controller builder** | `For` (the primary type), `Owns` (children whose owner ref points back), `Watches` (anything, with a mapping function) |
| **Predicates** | Filter events. `GenerationChangedPredicate` ignores status and metadata-only changes |
| **Work queue** | Deduplicates keys, rate-limits retries (exponential backoff) |
| **Leader election** | With 2+ replicas, only the holder of a Lease runs controllers |
| **Scheme** | Maps Go types to API group/version/kind |

**Kubebuilder markers** are `// +kubebuilder:...` comments that controller-gen
reads:

| Marker | Generates |
|---|---|
| `+kubebuilder:validation:...`, `+kubebuilder:default=...` | CRD schema |
| `+kubebuilder:subresource:status`, `+kubebuilder:printcolumn:...` | CRD subresources, `kubectl get` columns |
| `+kubebuilder:rbac:groups=...,resources=...,verbs=...` | The Role or ClusterRole |
| `+kubebuilder:object:root=true` | DeepCopy methods, scheme registration |

**Testing with envtest.** envtest starts a real `kube-apiserver` and `etcd`
(no kubelet, no controller-manager). Tests use real CRD validation and a real
client, and call `Reconcile` directly with fakes for outside systems.
- No garbage collector: owned objects aren't deleted with their owner.
- No pods run.

**Project layout** (kubebuilder v4):

```
api/v1alpha1/        types + markers (CRDs)
internal/controller/ reconcilers + envtest suites
cmd/main.go          flags, manager setup
config/              generated CRDs and RBAC (kustomize)
Makefile             manifests, generate, test, lint, run, docker-build
```

### Code
Scaffolding:

```bash
kubebuilder init --domain bryanesmith.github.io --repo github.com/<you>/software-factory
kubebuilder create api --group factory --version v1alpha1 --kind FactoryRepo
make manifests generate    # controller-gen: CRDs, RBAC, DeepCopy
make test                  # envtest
make run                   # controllers locally, with your kubeconfig (your identity!)
```

Manager and controller setup:

```go
mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
    Scheme:                        scheme,
    LeaderElection:                true, // --leader-elect
    LeaderElectionID:              "factory-operator.bryanesmith.github.io",
    LeaderElectionReleaseOnCancel: true, // faster handover on rollout
    HealthProbeBindAddress:        ":8081",
})

err = (&controller.FactoryRepoReconciler{
    Client:   mgr.GetClient(),
    Scheme:   mgr.GetScheme(),
    Recorder: mgr.GetEventRecorder("factory-operator"),
}).SetupWithManager(mgr)

// In the controller package:
func (r *FactoryRepoReconciler) SetupWithManager(mgr ctrl.Manager) error {
    return ctrl.NewControllerManagedBy(mgr).
        For(&v1alpha1.FactoryRepo{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
        Named("factoryrepo").
        Complete(r)
}
```

An envtest test with a fake GitHub (Ginkgo/Gomega):

```go
It("creates a Pending run for each labeled issue", func() {
    r := &FactoryRepoReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
        Recorder: events.NewFakeRecorder(100),
        GitHub:   &fakeGitHub{issues: []githubapp.Issue{{Number: 7}}}}
    _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: name})
    Expect(err).NotTo(HaveOccurred())

    var runs v1alpha1.FactoryRunList
    Expect(k8sClient.List(ctx, &runs, client.MatchingLabels{RepoLabel: name.Name})).To(Succeed())
    Expect(runs.Items).To(HaveLen(1))
    Expect(runs.Items[0].Status.Phase).To(Equal(v1alpha1.PhasePending))
})
```

---

## 13. GitHub Apps

### Concepts
A **GitHub App** is an identity for software, separate from any person. You
register it once, choose its **permissions**, and **install** it on specific
accounts or repos.

| | Personal access token | OAuth App | **GitHub App** |
|---|---|---|---|
| Acts as | You | A user who authorized it | Itself (`name[bot]`) |
| Scope | Everything you can do | User's scopes | Chosen permissions × installed repos |
| Token life | Long, or until expiry | Long | 1 hour (installation token) |
| Rate limit | Yours | Per user | Per installation |

**Three credentials.**

```mermaid
sequenceDiagram
  participant Op as Operator
  participant GH as GitHub API
  Note over Op: private key (.pem), App ID
  Op->>Op: sign a JWT (RS256, iss = App ID, ≤10 min)
  Op->>GH: GET /repos/{owner}/{repo}/installation (Bearer JWT)
  GH-->>Op: installation ID (404 = not installed)
  Op->>GH: POST /app/installations/{id}/access_tokens<br/>{repositories: [repo]} (Bearer JWT)
  GH-->>Op: installation token, expires in 1 h, this repo only
  Op->>GH: API calls (Bearer installation token)
```

| Credential | Lives | Can |
|---|---|---|
| **Private key** | Until you delete it in the App settings | Sign JWTs. Whoever has it *is* the App; keep it in a mounted file, never in values or logs |
| **App JWT** | ≤10 minutes | Only App-level calls: find installations, mint tokens |
| **Installation token** | 1 hour | Act on installed repos, within the App's permissions. Can be **narrowed** to some repos and permissions when minted |

**Least privilege** for the factory: one token per repo (narrowed with
`repositories`), only the permissions it uses (Issues, Pull requests, Contents
write; Checks, Statuses, Actions, Administration read), and **no Workflows**
permission, so nothing it pushes can change CI.

**git over HTTPS** with an installation token uses Basic auth with the user
`x-access-token`: `Authorization: Basic base64("x-access-token:<token>")`.

**Polling vs webhooks.** Webhooks need a public endpoint. Polling works from a
private cluster. **Conditional requests** make it cheap: send the last `ETag`
in `If-None-Match`; an unchanged result returns `304 Not Modified`, which
doesn't count against the rate limit. ETags are tied to the token, so they
reset when the token refreshes.

**Rate limits.** 5,000 requests per hour per installation (more for large
organizations), shared by every repo in that installation. Plan polling
around it.

**Repository rules** (rulesets): required approvals and required status checks
on `main`. With **auto-merge** on a PR, GitHub merges it once the rules are
met, and never without the required human approval.

### Code
With `ghinstallation` (JWT and token minting) and `go-github` (typed API):

```go
// App-level client (JWT), to find installations.
atr := ghinstallation.NewAppsTransportFromPrivateKey(http.DefaultTransport, appID, key)
apps := github.NewClient(github.WithHTTPClient(&http.Client{Transport: atr}))
inst, resp, err := apps.Apps.GetRepositoryInstallation(ctx, owner, name)
if resp != nil && resp.StatusCode == http.StatusNotFound { /* App not installed */ }

// Per-repo client: a token narrowed to this repo, refreshed automatically.
itr := ghinstallation.NewFromAppsTransport(atr, inst.GetID())
// (ghinstallation takes this type from the go-github version it was built with.)
itr.InstallationTokenOptions = &ghtoken.InstallationTokenOptions{Repositories: []string{name}}
repo := github.NewClient(github.WithHTTPClient(&http.Client{Transport: itr, Timeout: 30 * time.Second}))

// Conditional request: a 304 is free.
req, _ := repo.NewRequest(ctx, "GET", "repos/"+owner+"/"+name+"/issues?labels=factory&state=open", nil,
    func(r *http.Request) { r.Header.Set("If-None-Match", lastETag) })
var issues []*github.Issue
resp, err = repo.Do(req, &issues)
if resp != nil && resp.StatusCode == http.StatusNotModified { /* reuse last list */ }
newETag := resp.Header.Get("ETag")
```

From a shell, with the `gh` CLI:

```bash
gh api -i repos/OWNER/REPO/issues -H 'If-None-Match: "abc…"'   # HTTP 304 when unchanged
gh api rate_limit --jq .resources.core                   # remaining requests
git -c http.https://github.com/.extraHeader="Authorization: Basic $(printf 'x-access-token:%s' "$TOKEN" | base64)" \
  clone https://github.com/OWNER/REPO.git
```

### Required checks
**Two kinds of CI results** attach to a commit. A required check in a ruleset
is just a name (its **context**), matched against either kind:

| | Check run | Commit status |
|---|---|---|
| Written by | A GitHub App: GitHub Actions jobs, most modern CI | Anything with a token: older CI, scripts |
| Name | The run's `name` (for Actions, the job name, e.g. `test`) | The status's `context` |
| States | `status` queued → in_progress → completed, then a `conclusion` | One `state`: pending, success, failure, error |
| Details | `output` (title, summary, text); for Actions, the job log | `description` and a `target_url` |
| API | `GET /repos/{o}/{r}/commits/{sha}/check-runs` | `GET /repos/{o}/{r}/commits/{sha}/status` (combined) |

- **Which checks are required** comes from the rules for the base branch
  (`GET /repos/{o}/{r}/rules/branches/main`), not from the PR. No required
  checks means nothing to wait for.
- **A required check that hasn't reported yet is pending,** not passed: a
  workflow can take a while to start.
- **Read checks on the PR's head commit.** A new push resets them.
- **Passing conclusions** are `success`, `neutral` and `skipped`;
  everything else (`failure`, `cancelled`, `timed_out`, …) fails.
- **Actions job logs** come from
  `GET /repos/{o}/{r}/actions/jobs/{job_id}/logs`, which answers with a
  redirect to a short-lived **signed URL**. Fetch that URL without the token.
  An Actions check run's ID is its job's ID.

```mermaid
flowchart LR
  R[rules for main] -->|required names| M{each name}
  CR[check runs on head SHA] --> M
  ST[statuses on head SHA] --> M
  M -->|any failed| F[failed + details]
  M -->|any missing or running| P[pending]
  M -->|all passed| OK[passed]
```

The factory's `Checks` (in `internal/githubapp`), trimmed:

```go
rules, _, _ := c.Repositories.ListRulesForBranch(ctx, owner, name, base, opts)
for _, r := range rules.RequiredStatusChecks {
    for _, check := range r.Parameters.RequiredStatusChecks {
        required = append(required, check.Context)
    }
}

runs, _, _ := c.Checks.ListCheckRunsForRef(ctx, owner, name, sha, runOpts)
for _, run := range runs.CheckRuns {
    states[run.GetName()] = checkRunState(run) // pending until completed
}
combined, _, _ := c.Repositories.GetCombinedStatus(ctx, owner, name, sha, opts)
for _, st := range combined.Statuses {
    states[st.GetContext()] = statusState(st.GetState())
}

// For a failed Actions job: a signed log URL, fetched without the token.
logURL, _, _ := c.Actions.GetWorkflowJobLogs(ctx, owner, name, run.GetID(), 3)
resp, _ := http.Get(logURL.String())
```

From a shell:

```bash
gh api repos/OWNER/REPO/rules/branches/main \
  --jq '.[] | select(.type=="required_status_checks") | .parameters.required_status_checks[].context'
gh api repos/OWNER/REPO/commits/SHA/check-runs --jq '.check_runs[] | [.name, .status, .conclusion] | @tsv'
gh api repos/OWNER/REPO/commits/SHA/status --jq '.statuses[] | [.context, .state] | @tsv'
gh run view --job JOB_ID --log | tail -200      # an Actions job's log
```

---

## 14. kagent

### Concepts
**kagent** runs AI agents on Kubernetes. You describe agents as Kubernetes
resources; kagent runs each conversation in a sandbox (through
[Agent Substrate](#15-agent-substrate)) and exposes it through an API, the
**A2A** protocol, a UI and a CLI.

```
┌─ kagent namespace ──────────────────────────────────────────────────────┐
│                                                                         │
│   kagent CLI / UI / your code                                           │
│        │ HTTP :8083 (port-forward)                                      │
│        ▼                                                                │
│   kagent-controller ── API (sessions) + A2A gateway                     │
│        │ watches CRDs        │ stores sessions/messages ──► Postgres    │
│        │                     │                                          │
│   ModelConfig ◄── AgentTemplate ◄── Agent ──► Harness ──► WorkerPool    │
│   (provider,      (prompt, tools,    │  egressPolicyRefs                │
│    model, key)     skills)           ▼                                  │
│                                 EgressPolicy                            │
└───────────────────────────────────────┬─────────────────────────────────┘
                                        │ prepare actor template, run sessions
                                        ▼
                         Agent Substrate (ate-system namespace)
```

**Resources** (CRDs, group `api.kagent.dev`, version `v1alpha3`):

| Resource | Says | Made by |
|---|---|---|
| **ModelConfig** | Provider, model ID, the Secret holding the API key | You, or `kagent install` (`default-model-config`) |
| **AgentTemplate** | Behavior: model, system prompt, tools (MCP servers, sub-agents), skills | You |
| **Harness** | Runtime: `claude` (Claude Code), `codex` or `kagent` (kagent's own loop); WorkerPool; snapshot location | `kagent install` (`claude-default`, …) |
| **Agent** | Pairs a template (by `ref` or `inline`) with a harness, plus egress policies. This is what you talk to | You |
| **EgressPolicy** | Which outside origins the agent may reach, and credentials to inject | You |
| **RemoteMCPServer** | An MCP server the agent's tools come from | You |

- **References are by name, in the same namespace.** That's why the factory
  creates its Agents, EgressPolicies and token Secrets in `kagent`.
- **Agent status** has conditions: `Accepted`, `ResolvedRefs`,
  `EgressPoliciesApplied`, `Compatible` (the harness supports this
  configuration) and `Ready` (the golden snapshot is built, about 30–60 s
  after creation).
- **Config lives in Kubernetes; runtime state doesn't.** Agents are CRDs, but
  sessions live in kagent's database and Substrate. Use the `kagent` CLI for
  sessions.

**Harnesses** run different agent loops in the same kind of sandbox. The
`claude` harness runs Claude Code, which brings its own tools (shell, file
editing, git). Not every harness supports every AgentTemplate feature; the
Agent's `Compatible` condition says so.

**Sessions.** A session is one conversation with one Agent, created through
the controller's API. Messages go over A2A. Context is kept across messages,
and the session persists until it's deleted.

**Installing.** `kagent install --provider Anthropic` installs kagent and
Agent Substrate with Helm into the **current kube context** (there's no
`--context` flag), creates the `kagent-anthropic` Secret from
`ANTHROPIC_API_KEY`, a ModelConfig, Harnesses and a WorkerPool. kagent 1.0
needs Kubernetes 1.37 (see [Agent Substrate](#15-agent-substrate)).
`--dry-run` writes the Helm commands and values instead, so you can render
and review them first.

**Exposure.** By default, the controller trusts the caller's claimed user ID
(`X-User-Id`); it authenticates but doesn't authorize. Keep it behind
port-forward, so Kubernetes RBAC on `pods/portforward` is the real gate.

**Limits found in 1.0.1:**
- The `claude` harness rejects `outputSchema` (structured output): the Agent
  goes `Compatible=False`. Ask for JSON in the system prompt and parse it.
- Some Homebrew builds of the CLI fail to install (missing Substrate version);
  use the official install script.
- The default ModelConfig uses a small model; coding agents need their own.

### Code
An agent with a model, a prompt and GitHub access:

```yaml
apiVersion: api.kagent.dev/v1alpha3
kind: ModelConfig
metadata: {name: haiku, namespace: kagent}
spec:
  provider: Anthropic
  model: claude-haiku-5-5
  apiKeySecret: kagent-anthropic
  apiKeySecretKey: ANTHROPIC_API_KEY
---
apiVersion: api.kagent.dev/v1alpha3
kind: AgentTemplate
metadata: {name: coder, namespace: kagent}
spec:
  description: Implements a GitHub issue and pushes a branch
  modelConfig: {name: haiku}
  systemPrompt: |
    Clone the repo, make the change, commit and push the branch.
    End with one line of JSON: {"status": "pushed" or "blocked", "summary": "..."}
---
apiVersion: api.kagent.dev/v1alpha3
kind: Agent
metadata: {name: coder, namespace: kagent}
spec:
  template: {ref: {name: coder}}
  harnessRef: {name: claude-default}
  egressPolicyRefs: [{name: github}]   # see Agent Substrate for the EgressPolicy
```

The CLI:

```bash
kagent version
kagent agent list
kagent agent get coder                                     # READY True
SESSION_ID=$(kagent agent session create --agent coder -o json | jq -r .session.id)
kagent agent invoke --session $SESSION_ID --task "What's in the repo's README?"
kagent agent session list
kagent agent session delete $SESSION_ID
```

kubectl for the configuration side:

```bash
kubectl -n kagent get agents,agenttemplates,harnesses,modelconfigs,egresspolicies
kubectl -n kagent get agent coder \
  -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.message}{"\n"}{end}'
kubectl explain agent.spec --recursive
```

---

## 15. Agent Substrate

### Concepts
**Agent Substrate** (namespace `ate-system`, API group `ate.dev`) is the
runtime under kagent. It runs each session in its own sandbox, saves and
restores its state, and controls its network access.

**Session, actor, worker.**

```
Session (one conversation, in kagent)
   │ 1:1
   ▼
Actor (the session's sandbox: Claude Code + /data workspace)
   │ many actors per worker
   ▼
Worker (a pod in the WorkerPool, on a node; runs actors under gVisor)

Turn ends → actor suspended → /data snapshot → object storage (rustfs)
Next message → actor restored from the snapshot, maybe on another worker
```

| Term | Is |
|---|---|
| **Session** | A conversation with an Agent |
| **Actor** | The sandboxed process for one session. Not a pod: it runs inside a worker |
| **Worker** | A WorkerPool pod hosting many actors |
| **ActorTemplate / golden snapshot** | A prepared, ready-to-run image of an Agent's sandbox; new actors start from it. Building it is why a new Agent takes 30–60 s to become Ready |
| **Snapshot** | Saved actor state (for kagent, only `/data`), written when a turn ends |

**Components.**

```
┌─ ate-system ─────────────────────────────────────────────────────────────┐
│  ate-api-server ── actors, snapshots, workflow (assign worker, resume)   │
│  ate-controller ── WorkerPools, SandboxConfigs, ActorTemplates           │
│  ate-idp-server ── identity tokens for actors                            │
│  atelet (DaemonSet) ── node agent for the workers                        │
│  atenet-router ── routes A2A traffic to the right actor                  │
│  atenet-egress ── the only way out: allow-list, TLS termination,         │
│                   credential injection                                   │
│  rustfs ── S3-compatible snapshot storage (PVC)                          │
│  NetworkPolicies isolate all of these                                    │
└──────────────────────────────────────────────────────────────────────────┘
```

**Sandboxing.** Workers run actors with **gVisor** (`runsc`), a user-space
kernel: the actor's system calls go to gVisor's Sentry, not the host kernel,
which shrinks the attack surface. `runc`, the standard runtime, shares the
host kernel. MicroVMs isolate more but need KVM, which on EKS means bare-metal
instances. The `claude` sandbox is Alpine with git, but no Go, Node, Python,
`gh`, or root, and has 2 CPUs and 1 GiB of memory. So a coding agent can't
run the repo's tests; CI has to.

**Egress and credential injection.** Actors have **no outbound access by
default**; even DNS for outside hosts fails. An **EgressPolicy** allows
specific origins, and can inject a credential:

```
actor ──"Authorization: placeholder"──► atenet-egress ──"Authorization: Basic <real>"──► github.com
             (sandbox never sees the token)   │ terminates TLS, checks the allow-list,
                                              │ replaces the header from a Secret
                                              └── any other host: blocked
```

Model API keys work the same way: the `kagent-anthropic` Secret is used only
by the egress gateway, never by the agent. Rotating a credential means
updating the Secret; the sandbox doesn't change.

**Identity.** Components and actors get short-lived certificates for mutual
TLS, using the **PodCertificateRequest** and **ClusterTrustBundle** APIs
(`certificates.k8s.io/v1`), GA in Kubernetes 1.37. That's why kagent 1.0
needs 1.37. EgressPolicies can also inject an **actor JWT**, so outside
services can tell which actor is calling.

**Limits found in 1.0.1:**
- Agents' `harnessRef`, template references and the Harness's WorkerPool are
  same-namespace only. A second WorkerPool in another namespace came up, but
  its Agents never became Ready ("no worker has room for the actor"). So
  agents stay in `kagent`.
- Sessions, and their snapshots, persist until deleted. Programs that create
  sessions should delete them when done.
- On EKS, rustfs needs a PVC (so a storage driver and default StorageClass),
  and the NetworkPolicies need a CNI that enforces them.

### Code
An EgressPolicy that allows GitHub and injects a token from a Secret:

```yaml
apiVersion: api.kagent.dev/v1alpha3
kind: EgressPolicy
metadata: {name: github, namespace: kagent}
spec:
  destinations:
    - origin: https://github.com
      authentication:
        header: Authorization
        prefix: "Basic "
        secretKeyRef:
          name: github-token
          key: credential        # base64 of x-access-token:<installation token>
```

Inside the sandbox, git sends a placeholder that the gateway replaces:

```bash
git -c http.https://github.com/.extraHeader='Authorization: placeholder' \
  clone https://github.com/OWNER/REPO.git
curl -sI https://example.com         # fails: not in any EgressPolicy
```

Looking at the runtime:

```bash
kubectl -n ate-system get pods                           # the components above
kubectl get workerpools -A                               # READY, SANDBOXCONFIG gvisor-default
kubectl get sandboxconfigs                               # cluster-scoped
kubectl -n kagent get harness claude-default -o yaml     # workerPoolRef, snapshot location
kagent agent session get <id> -o json                    # state, e.g. RUNTIME_STATE_READY
```

---

## 16. A2A

### Concepts
**A2A (Agent2Agent)** is an open protocol for talking to agents: a client
(an app, an operator, or another agent) sends messages to a remote agent and
follows the resulting tasks. It was started by Google and is now a Linux
Foundation project. kagent exposes every Agent over A2A.

**A2A vs MCP.**

```
                 MCP                                   A2A
  agent ──────────────────► tools          client ──────────────► agent
  "call this function        (GitHub API,   "here's a task;          (opaque: its own
   with these arguments"      a database)    tell me how it goes"     model, tools, state)
```

MCP connects an agent to **tools** it controls. A2A connects a caller to an
**agent** that decides for itself how to do the work.

**Core objects.**

| Object | Is |
|---|---|
| **Agent Card** | JSON describing an agent: name, skills, endpoint, auth, capabilities (streaming, push). Served at `/.well-known/agent-card.json` |
| **Message** | One turn from the user or the agent, made of **parts**: text, file, or structured data |
| **Task** | A unit of work started by a message, with an ID and a state. Long work returns a task you can follow |
| **Artifact** | The task's output (e.g. the agent's final answer), also made of parts |
| **Context ID** | Groups messages and tasks into one conversation (kagent uses the session ID) |

**Task states.**

```mermaid
stateDiagram-v2
  [*] --> submitted
  submitted --> working
  working --> input_required: agent needs more
  input_required --> working: client sends a message
  working --> completed
  working --> failed
  working --> canceled
  submitted --> rejected
  completed --> [*]
  failed --> [*]
  canceled --> [*]
  rejected --> [*]
```

`completed`, `failed`, `canceled` and `rejected` are **terminal**: the task
won't change again. There's also `auth-required`.

**Three ways to follow a task.**

| Way | How | Fits |
|---|---|---|
| **Poll** | Send with "return immediately", then `GetTask` until terminal | Operators: each reconcile checks once, then requeues |
| **Stream** | `SendStreamingMessage`: server-sent events with status and artifact updates | UIs, CLIs |
| **Push** | Register a webhook; the server calls it on updates | Long tasks, no open connection. Needs a reachable endpoint |

A2A runs over HTTP: JSON-RPC 2.0 is the most common binding, with gRPC and
REST bindings too. Auth is ordinary HTTP auth, as declared in the Agent Card.

**In software-factory**, the operator is a plain A2A client: create a session
(kagent API), send the issue as one message with "return immediately", store
the task ID in the FactoryRun's status, and check the task on each reconcile.
When it's terminal, read the last line of the artifact text as the result
JSON.

### Code
With `github.com/kagent-dev/kagent/go/api/client` and `a2a-go`:

```go
api, _ := client.NewAPI("http://localhost:8083", client.WithUserID(user))
gw, _ := client.NewGateway("http://localhost:8083", client.WithUserID(user))

// kagent API: a session is the A2A context.
sess, _ := api.Session.CreateSession(ctx, &apiv1.CreateSessionRequest{
    Agent:     &apiv1.ResourceReference{Namespace: "kagent", Name: "coder"},
    RequestId: uuid.NewString(), // idempotency key
})
a2ac, _ := gw.A2A.ForSession(ctx, sess.GetSession().GetId())

// A2A: send without waiting.
res, _ := a2ac.SendMessage(ctx, &a2a.SendMessageRequest{
    Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(prompt)),
    Config:  &a2a.SendMessageConfig{ReturnImmediately: true},
})
task := res.(*a2a.Task) // state: submitted

// Later (an operator would requeue instead of sleeping):
task, _ = a2ac.GetTask(ctx, &a2a.GetTaskRequest{ID: task.ID})
if task.Status.State.Terminal() {
    for _, art := range task.Artifacts {
        for _, p := range art.Parts {
            fmt.Print(p.Text()) // the agent's reply; last line = result JSON
        }
    }
}
```

The same exchange as JSON-RPC on the wire (A2A v1, simplified):

```json
{"jsonrpc": "2.0", "id": 1, "method": "SendMessage",
 "params": {"message": {"role": "ROLE_USER", "messageId": "…",
                        "parts": [{"text": "Issue #42: Add a --version flag…"}]},
            "configuration": {"returnImmediately": true}}}

{"jsonrpc": "2.0", "id": 1,
 "result": {"task": {"id": "…", "contextId": "<session id>",
                     "status": {"state": "TASK_STATE_SUBMITTED"}}}}
```
