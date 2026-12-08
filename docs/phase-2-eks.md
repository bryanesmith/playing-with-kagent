# Phase 2: EKS with OpenTofu

**Outcome:** cost alerts and an EKS cluster defined in OpenTofu, which you
can create and tear down with a few commands.

## Prerequisites
| Requirement | Notes |
|---|---|
| [Phase 0](phase-0-aws-account.md) | An AWS account with SSO access from the CLI |
| OpenTofu | 1.13+ |

## Layout
| Path | Lifecycle | Holds |
|---|---|---|
| `infra/bootstrap/` | Long-lived | Budgets |
| `infra/cluster/` | Created and destroyed daily | VPC, EKS |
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

## 3. Create the network (`cluster` stack)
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

```bash
cd infra/cluster
tofu init
tofu plan -out=cluster.tfplan          # 15 to add
tofu apply cluster.tfplan && rm cluster.tfplan
aws ec2 describe-route-tables --filters Name=tag:project,Values=kagent-lab \
  --query 'RouteTables[].{name:Tags[?Key==`Name`]|[0].Value,routes:Routes[].[DestinationCidrBlock,GatewayId||NatGatewayId]}' --output yaml
tofu destroy
aws ec2 describe-nat-gateways --filter Name=tag:project,Values=kagent-lab --query 'NatGateways[].State'   # ["deleted"]
aws ec2 describe-addresses --query 'Addresses[].PublicIp'                                                 # []
```
