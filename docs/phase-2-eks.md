# Phase 2: EKS with OpenTofu

## Outcome
Cost alerts and an EKS cluster defined in OpenTofu, which you can create
and tear down with a few commands.

## Resources created
### `infra/bootstrap/` (long-lived)
| File | Resource | Description | Depends on |
|---|---|---|---|
| `budgets.tf` | `aws_budgets_budget.daily` | Daily cost budget; emails when actual spend passes the threshold | — |
| `budgets.tf` | `aws_budgets_budget.monthly` | Monthly budget; 4 alerts (actual 50/80/100%, forecast 100%) via a `dynamic` block | — |

### `infra/cluster/` (created and destroyed daily)
| File | Resource | Description | Depends on |
|---|---|---|---|
| `vpc.tf` | `data.aws_availability_zones.available` | *Read, not created:* the region's AZs; the first 2 are used | — |
| `vpc.tf` | `aws_vpc.main` | `10.0.0.0/16` network; DNS on (needed for the private endpoint) | — |
| `vpc.tf` | `aws_default_security_group.default` | Takes over the VPC's default SG and strips all rules | vpc |
| `vpc.tf` | `aws_subnet.public[0..1]` | `/20`s in 2 AZs for the NAT (load balancers later); tagged `elb` | vpc, AZ data |
| `vpc.tf` | `aws_subnet.private[0..1]` | `/20`s in 2 AZs for nodes and control-plane ENIs; tagged `internal-elb` | vpc, AZ data |
| `vpc.tf` | `aws_internet_gateway.main` | The VPC's door to the internet | vpc |
| `vpc.tf` | `aws_eip.nat` | Static public IP for the NAT | — |
| `vpc.tf` | `aws_nat_gateway.main` | Outbound-only internet for private subnets; sits in `public[0]` | eip, public subnet, IGW |
| `vpc.tf` | `aws_route_table.public` | `0.0.0.0/0 → IGW` | vpc, IGW |
| `vpc.tf` | `aws_route_table.private` | `0.0.0.0/0 → NAT` | vpc, NAT |
| `vpc.tf` | `aws_route_table_association.public[0..1]` | Makes the public subnets "public" | public subnets, public RT |
| `vpc.tf` | `aws_route_table_association.private[0..1]` | Routes the private subnets out via the NAT | private subnets, private RT |
| `iam.tf` | `aws_iam_role.cluster` | Role the EKS service assumes to act in your account | — |
| `iam.tf` | `aws_iam_role_policy_attachment.cluster` | `AmazonEKSClusterPolicy` (ENIs, SGs, describes) | cluster role |
| `iam.tf` | `aws_iam_role.node` | Role EC2 nodes assume (instance profile + IMDS) | — |
| `iam.tf` | `aws_iam_role_policy_attachment.node[×3]` | WorkerNode (join), CNI (pod IPs), ECR PullOnly (images) | node role |
| `eks.tf` | `aws_eks_cluster.main` | Control plane, 1.37, in private subnets; API endpoint public to your IP + private; creator-admin; `STANDARD` support | cluster role, private subnets, cluster policy |
| `eks.tf` | `aws_eks_addon.vpc_cni` | Managed `aws-node` DaemonSet; gives pods VPC IPs | cluster |
| `eks.tf` | `aws_eks_addon.kube_proxy` | Managed DaemonSet; Service IP → pod routing | cluster |
| `eks.tf` | `aws_eks_node_group.main` | 1 × t4g.xlarge, AL2023 arm64, 40 GB, on-demand, in private subnets | cluster, node role, private subnets, node policies, vpc-cni, kube-proxy |
| `eks.tf` | `aws_eks_addon.coredns` | Managed cluster DNS Deployment | cluster, node group |

Created indirectly by AWS (not in OpenTofu state): three access entries
(your creator-admin role, the node role, and EKS's service-linked role),
the cluster security group, the node group's launch template, Auto
Scaling group and instance profile, and the control-plane ENIs. Each is
removed with its parent.

## Prerequisites
| Requirement | Notes |
|---|---|
| [Phase 0](phase-0-aws-account.md) | An AWS account with SSO access from the CLI |
| OpenTofu | 1.13+ |

## Layout
| Path | Lifecycle | Holds |
|---|---|---|
| `infra/bootstrap/` | Long-lived | Budgets |
| `infra/cluster/` | Created and destroyed daily | VPC, IAM roles, EKS |
| `.tfstate/` | Git-ignored | Local state, one file per stack |

Each stack sets a unique local state path, e.g.
`backend "local" { path = "../../.tfstate/bootstrap.tfstate" }`.
Commit `.terraform.lock.hcl`; it pins exact provider versions.

## 1. Check EKS supports Kubernetes 1.37
```bash
export AWS_PROFILE=<your-sso-profile>
aws sso login
aws eks describe-cluster-versions --region us-east-2 \
  --query 'clusterVersions[].[clusterVersion,status]' --output table
```

## 2. Create budgets (`bootstrap` stack)
Two budgets email you when spending crosses a threshold:

| Budget | Alerts |
|---|---|
| Daily | Actual spend above the daily threshold |
| Monthly | Actual at 50/80/100%, forecast at 100% |

Amounts and email are inputs with no defaults, so they stay out of Git:
```bash
cd infra/bootstrap
export TF_VAR_monthly_budget=<usd> TF_VAR_daily_alert=<usd> TF_VAR_alert_email=<address>
tofu init
tofu plan -out=bootstrap.tfplan
tofu apply bootstrap.tfplan && rm bootstrap.tfplan
tofu plan              # "No changes" confirms it's idempotent
```
Budget data refreshes a few times a day, so alerts can arrive hours late.

## 3. The network (`cluster` stack)
Private subnets for nodes; one NAT gateway for outbound traffic. Nothing
on the internet can reach the nodes.

```mermaid
flowchart TB
  internet((Internet))
  igw[Internet gateway]
  internet <--> igw

  subgraph vpc["VPC 10.0.0.0/16"]
    subgraph aza["AZ a"]
      puba["Public subnet /20<br/>NAT gateway + Elastic IP"]
      priva["Private subnet /20<br/>worker nodes, EKS ENIs"]
    end
    subgraph azb["AZ b"]
      pubb["Public subnet /20<br/>(load balancers later)"]
      privb["Private subnet /20<br/>worker nodes, EKS ENIs"]
    end
  end

  igw <--> puba
  igw <--> pubb
  priva -- "0.0.0.0/0" --> puba
  privb -- "0.0.0.0/0" --> puba

  cp["EKS control plane<br/>(AWS-managed VPC)"]
  cp <-.-> priva
  cp <-.-> privb
```

| Piece | Purpose |
|---|---|
| 2 AZs | EKS needs subnets in at least two |
| Public subnets (`/20`) | NAT gateway; load balancers later |
| Private subnets (`/20`) | Nodes and EKS control-plane ENIs. Large, because every pod gets a VPC IP |
| Route tables | Public: `0.0.0.0/0` → internet gateway. Private: `0.0.0.0/0` → NAT |
| Default security group | Emptied, so nothing relies on it by accident |

One NAT gateway (not one per AZ) keeps cost down; it bills per hour, so
tear down daily.

## 4. IAM roles and the EKS cluster
Two roles, so nodes and the control plane get only what each needs:

| Role | Assumed by | Policies | Why |
|---|---|---|---|
| Cluster | `eks.amazonaws.com` | `AmazonEKSClusterPolicy` | The control plane runs in an AWS-owned account and needs to place ENIs in your subnets |
| Node | `ec2.amazonaws.com` | `AmazonEKSWorkerNodePolicy`, `AmazonEKS_CNI_Policy`, `AmazonEC2ContainerRegistryPullOnly` | Join the cluster, assign pod IPs, pull images |

| Setting | Value | Why |
|---|---|---|
| Endpoint | Public, limited to your IP (`/32`), plus private | Only you reach the API; nodes use the private endpoint |
| Authentication | `API` (access entries) | No legacy `aws-auth` ConfigMap |
| Admin access | `bootstrap_cluster_creator_admin_permissions = true` | Whoever runs `tofu apply` becomes cluster admin |
| Core add-ons | Managed `vpc-cni`, `kube-proxy`, `coredns`; `bootstrap_self_managed_addons = false` | Versions tracked by EKS; no self-managed copies to take over |
| Upgrade policy | `STANDARD` | Auto-upgrade at end of standard support instead of paying for extended support |
| Nodes | 1 × t4g.xlarge (arm64), AL2023, 40 GB, on-demand | One node is enough for a lab |

`depends_on` keeps two hidden orderings: policies stay attached until
the cluster and nodes are gone (so EKS can clean up ENIs), and
`vpc-cni`/`kube-proxy` exist before nodes (or nodes stay NotReady),
with `coredns` after (it needs a node to run on).

## 5. Create the cluster
Your public IP is an input with no default, so it stays out of Git.
Billing starts here; creation takes about 15 minutes.
```bash
cd infra/cluster
export TF_VAR_admin_cidr="$(curl -s -4 https://checkip.amazonaws.com)/32"
tofu init
tofu plan -out=cluster.tfplan          # 26 to add (30 with Phase 3's storage.tf)
tofu apply cluster.tfplan && rm cluster.tfplan
aws ec2 describe-route-tables --filters Name=tag:project,Values=kagent-lab \
  --query 'RouteTables[].{name:Tags[?Key==`Name`]|[0].Value,routes:Routes[].[DestinationCidrBlock,GatewayId||NatGatewayId]}' --output yaml
```
If your IP changes, rerun the `export` and `tofu apply` to update the
allowlist.

## 6. Connect
```bash
aws eks update-kubeconfig --name kagent-lab --region us-east-2
kubectl get nodes -o wide
kubectl get pods -A
kubectl auth can-i '*' '*'
aws eks list-access-entries --cluster-name kagent-lab --region us-east-2
aws eks describe-cluster --name kagent-lab --region us-east-2 \
  --query 'cluster.{version:version,deletionProtection:deletionProtection,support:upgradePolicy.supportType}'
```

| Check | Expect |
|---|---|
| Nodes | 1 node, `Ready`, arm64, private IP, no external IP |
| Pods | `aws-node` (2/2: CNI + network policy agent), `kube-proxy`, 2 × `coredns`, all Running |
| `auth can-i` | `yes` |
| Access entries | Your SSO role, `kagent-lab-node`, and `AWSServiceRoleForAmazonEKS` |
| Cluster | `1.37`, `deletionProtection: false`, `STANDARD` |

`deletionProtection` must be `false`, or `tofu destroy` fails.

## 7. Tear down
Takes about 5 minutes, in reverse dependency order: node group, then
add-ons and cluster, then IAM and the VPC.
```bash
tofu destroy                                                     # 26 destroyed
aws eks list-clusters --region us-east-2                         # []
aws ec2 describe-instances --region us-east-2 --filters Name=tag:eks:cluster-name,Values=kagent-lab \
  --query 'Reservations[].Instances[].State.Name'                # ["terminated"]
aws ec2 describe-nat-gateways --region us-east-2 --filter Name=tag:project,Values=kagent-lab \
  --query 'NatGateways[].State'                                  # ["deleted"]
aws ec2 describe-addresses --region us-east-2 --query 'Addresses[].PublicIp'   # []
aws ec2 describe-vpcs --region us-east-2 --filters Name=tag:project,Values=kagent-lab \
  --query 'Vpcs[].VpcId'                                         # []
```

## Key findings
- **EKS creates resources outside OpenTofu state.** Access entries, the
  cluster security group, the node group's Auto Scaling group and ENIs
  aren't in state. They're removed with their parent, so a clean
  `tofu destroy` still leaves nothing behind.
- **`depends_on` is for runtime needs, not values.** A reference to a role
  guarantees the role exists, not that its policies are attached. The
  explicit dependencies also order the teardown: nodes go before their
  policies, and the cluster releases its ENIs before the subnets go.
- **Teardown is faster than creation**: about 11 minutes to create,
  about 5 to destroy.
