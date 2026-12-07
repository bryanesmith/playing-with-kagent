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
