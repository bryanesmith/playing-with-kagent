# Daily workflow for the EKS cluster (infra/cluster).
# Prerequisites: AWS_PROFILE set and `aws sso login` done.

REGION  ?= us-east-2
CLUSTER ?= kagent-lab
STACK   := infra/cluster

# The API endpoint only accepts your current public IP.
MY_CIDR = ip=$$(curl -fsS -4 https://checkip.amazonaws.com) && export TF_VAR_admin_cidr="$$ip/32"

.PHONY: help sso up down check

help:
	@echo "make up      create or update the cluster and connect kubectl (safe to rerun)"
	@echo "make down    destroy the cluster, then check for billable leftovers"
	@echo "make check   list billable leftovers in $(REGION); fails if any"

sso:
	@aws sts get-caller-identity >/dev/null 2>&1 || \
	  { echo "Not logged in: set AWS_PROFILE and run 'aws sso login'"; exit 1; }

up: sso
	tofu -chdir=$(STACK) init -input=false >/dev/null
	$(MY_CIDR) && tofu -chdir=$(STACK) apply
	aws eks update-kubeconfig --name $(CLUSTER) --region $(REGION) --alias $(CLUSTER)
	kubectl --context $(CLUSTER) get nodes

down: sso
	$(MY_CIDR) && tofu -chdir=$(STACK) destroy
	@$(MAKE) --no-print-directory check

# Account-wide, not filtered by tag: Kubernetes can create load balancers
# and volumes that OpenTofu doesn't know about.
# A failed AWS call counts as a failure, not as "ok".
# $(call leftover,label,aws command with --query)
leftover = if ! out=$$($(2) --region $(REGION) --output text); then echo "ERROR    $(1)"; fail=1; \
  elif [ -n "$$out" ]; then echo "LEFTOVER $(1): $$out"; fail=1; else echo "ok       $(1)"; fi;

check: sso
	@fail=0; \
	$(call leftover,EKS clusters,aws eks list-clusters --query "clusters") \
	$(call leftover,EC2 instances,aws ec2 describe-instances --query "Reservations[].Instances[] | [?State.Name!='terminated'].InstanceId") \
	$(call leftover,NAT gateways,aws ec2 describe-nat-gateways --query "NatGateways[?State!='deleted'].NatGatewayId") \
	$(call leftover,Elastic IPs,aws ec2 describe-addresses --query "Addresses[].PublicIp") \
	$(call leftover,EBS volumes,aws ec2 describe-volumes --query "Volumes[].VolumeId") \
	$(call leftover,Load balancers,aws elbv2 describe-load-balancers --query "LoadBalancers[].LoadBalancerName") \
	$(call leftover,Classic load balancers,aws elb describe-load-balancers --query "LoadBalancerDescriptions[].LoadBalancerName") \
	exit $$fail
