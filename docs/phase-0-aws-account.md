# Phase 0: AWS account and access

**Outcome:** a dedicated AWS member account for the lab, root credentials
locked down, and short-lived CLI access through IAM Identity Center (SSO).
No long-lived access keys.

## Prerequisites
| Item | Notes |
|---|---|
| An AWS account | Becomes the organization's management account. Keep workloads out of it |
| AWS CLI v2 | `aws --version` |
| An email address for the new account | Must be unique in AWS. Plus-addressing works: `you+kagent-lab@example.com` |

## 1. Organization and member account
1. In the management account, open **AWS Organizations**. If no organization
   exists, click **Create an organization** (All features) and confirm the
   verification email.
2. **AWS accounts → Add an AWS account → Create an AWS account:**
   | Field | Value |
   |---|---|
   | Account name | `kagent-lab` |
   | Email | the unique address above |
   | IAM role name | `OrganizationAccountAccessRole` (default) |
3. Wait until the account status is **Active**.

## 2. Lock down root
1. **IAM → Root access management → Enable.** Turn on **Root credentials
   management** and **Privileged root actions in member accounts**.
2. Select the member account → **Take privileged action**. If **Delete root
   user credentials** is offered, run it. If only **Allow password recovery**
   is offered, the account has no root credentials and recovery is blocked.

## 3. IAM Identity Center
1. Pick a Region (for example `us-east-2`). Identity Center can't move
   Regions later without being recreated.
2. **IAM Identity Center → Enable** (with AWS Organizations). Keep the
   **Identity Center directory** as the identity source.
3. **Settings → Authentication → MFA:** require users to register an MFA
   device at sign-in.
4. **Users → Add user** for yourself, if you don't have one. Accept the
   email invite, then set a password and MFA.
5. **AWS accounts →** select `kagent-lab` **→ Assign users or groups:** your
   user, with the `AdministratorAccess` permission set (create it from the
   predefined policy if missing).
6. Note the **AWS access portal URL** (Dashboard).

## 4. CLI login
1. Run `aws configure sso`:
   | Prompt | Value |
   |---|---|
   | SSO session name | `lab` |
   | SSO start URL | your access portal URL |
   | SSO region | your Identity Center Region |
   | Account / role | `kagent-lab` / `AdministratorAccess` |
   | Default client Region | your lab Region |
   | Profile name | `kagent-lab-admin` |
2. Verify: `aws sts get-caller-identity --profile kagent-lab-admin`. It
   should show the member account and an `AWSReservedSSO_AdministratorAccess`
   role.
3. Later sessions: `aws sso login --profile kagent-lab-admin`.
4. Remove any old long-lived keys from `~/.aws/credentials`, and check
   `env | grep AWS_` for stale exported credentials.
