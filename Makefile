# Daily workflow for the EKS cluster (infra/cluster).
# Prerequisites: AWS_PROFILE set and `aws sso login` done.
# For unattended runs, pass TOFU_FLAGS=-auto-approve.

REGION     ?= us-east-2
CLUSTER    ?= kagent-lab
STACK      := infra/cluster
AGENT      := manifests/sample-assistant.yaml
TOFU_FLAGS ?=
KUBECTL    := kubectl --context $(CLUSTER)

# The API endpoint only accepts your current public IP.
MY_CIDR = ip=$$(curl -fsS -4 https://checkip.amazonaws.com) && export TF_VAR_admin_cidr="$$ip/32"

.PHONY: help sso up kagent smoke down check

help:
	@echo "make up      create or update the cluster and connect kubectl (safe to rerun)"
	@echo "make kagent  install kagent and deploy the sample agent (needs ANTHROPIC_API_KEY)"
	@echo "make smoke   wait for the agent, then check a two-turn chat keeps context"
	@echo "make down    clean up Kubernetes storage, destroy the cluster, check for leftovers"
	@echo "make check   list leftovers in $(REGION); fails if any"

sso:
	@aws sts get-caller-identity >/dev/null 2>&1 || \
	  { echo "Not logged in: set AWS_PROFILE and run 'aws sso login'"; exit 1; }

up: sso
	tofu -chdir=$(STACK) init -input=false >/dev/null
	$(MY_CIDR) && tofu -chdir=$(STACK) apply $(TOFU_FLAGS)
	aws eks update-kubeconfig --name $(CLUSTER) --region $(REGION) --alias $(CLUSTER)
	$(KUBECTL) get nodes

# `kagent install` has no --context flag; it uses the current context.
kagent: sso
	@: "$${ANTHROPIC_API_KEY:?Set ANTHROPIC_API_KEY first}"
	kubectl config use-context $(CLUSTER)
	kagent install --provider Anthropic
	$(KUBECTL) apply -f $(AGENT)

smoke:
	@echo "Waiting for sample-assistant to be ready (up to 5 min)..."
	@for i in $$(seq 30); do \
	  kagent agent get sample-assistant | grep -q '| True' && break; sleep 10; \
	done; \
	kagent agent get sample-assistant | grep -q '| True' || { echo "SMOKE FAIL: agent not ready"; exit 1; }
	@sid=$$(kagent agent session create --agent sample-assistant -o json | jq -r '.session.id') && \
	  kagent agent invoke --session $$sid --task "What is 2+2?" && \
	  out=$$(kagent agent invoke --session $$sid --task "Now double it.") && echo "$$out" && \
	  echo "$$out" | grep -q 8 && echo "SMOKE OK: chat works and keeps context" || \
	  { echo "SMOKE FAIL"; exit 1; }

# Order matters: resources created by in-cluster controllers aren't in
# OpenTofu state, so remove them while those controllers still run.
#   1. Delete the agent and the namespaces that own PVCs; wait until the
#      EBS CSI driver has deleted the volumes (PVs).
#   2. Destroy the node group first; vpc-cni can leave its extra ENIs
#      behind ("available", description aws-K8S-*). Delete only those, in
#      our VPC: they block subnet and cluster security group deletion.
#   3. Destroy the rest, then check for leftovers.
# Kubernetes cleanup is skipped (with a warning) if the cluster is
# unreachable; `check` still catches leaked volumes.
down: sso
	@if $(KUBECTL) get namespaces >/dev/null 2>&1; then \
	  $(KUBECTL) delete -f $(AGENT) --ignore-not-found || true; \
	  $(KUBECTL) delete namespace kagent ate-system --ignore-not-found --timeout=5m || \
	    echo "WARNING: namespace deletion did not finish"; \
	  if $(KUBECTL) get pv -o name | grep -q .; then \
	    $(KUBECTL) wait --for=delete pv --all --timeout=5m || echo "WARNING: PVs remain; check for EBS leftovers"; \
	  fi; \
	else echo "WARNING: cluster unreachable; skipping Kubernetes cleanup"; fi
	$(MY_CIDR) && tofu -chdir=$(STACK) destroy $(TOFU_FLAGS) -target=aws_eks_node_group.main
	@vpc=$$(aws ec2 describe-vpcs --region $(REGION) --filters Name=tag:project,Values=$(CLUSTER) \
	  --query 'Vpcs[0].VpcId' --output text); \
	if [ "$$vpc" != "None" ]; then \
	  sleep 30; \
	  for eni in $$(aws ec2 describe-network-interfaces --region $(REGION) \
	      --filters Name=vpc-id,Values=$$vpc Name=status,Values=available 'Name=description,Values=aws-K8S-*' \
	      --query 'NetworkInterfaces[].NetworkInterfaceId' --output text); do \
	    echo "Deleting leaked vpc-cni ENI $$eni"; \
	    aws ec2 delete-network-interface --region $(REGION) --network-interface-id $$eni; \
	  done; \
	fi
	$(MY_CIDR) && tofu -chdir=$(STACK) destroy $(TOFU_FLAGS)
	@$(MAKE) --no-print-directory check

# Account-wide, not filtered by tag: Kubernetes and its controllers create
# load balancers, volumes and ENIs that OpenTofu doesn't know about.
# ENIs and security groups are free but block VPC deletion.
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
	$(call leftover,Unattached ENIs,aws ec2 describe-network-interfaces --query "NetworkInterfaces[?Status=='available'].NetworkInterfaceId") \
	$(call leftover,Non-default security groups,aws ec2 describe-security-groups --query "SecurityGroups[?GroupName!='default'].GroupId") \
	exit $$fail
