resource "aws_eks_cluster" "main" {
  name     = local.name
  version  = "1.37"
  role_arn = aws_iam_role.cluster.arn

  # We install vpc-cni, kube-proxy and coredns as managed add-ons below.
  bootstrap_self_managed_addons = false

  access_config {
    authentication_mode                         = "API"
    bootstrap_cluster_creator_admin_permissions = true
  }

  # Auto-upgrade at end of standard support instead of paying for extended support.
  upgrade_policy {
    support_type = "STANDARD"
  }

  vpc_config {
    subnet_ids              = aws_subnet.private[*].id
    endpoint_private_access = true
    endpoint_public_access  = true
    public_access_cidrs     = [var.admin_cidr]
  }

  depends_on = [aws_iam_role_policy_attachment.cluster]
}

# Networking add-ons go in before nodes, or nodes stay NotReady.
resource "aws_eks_addon" "vpc_cni" {
  cluster_name = aws_eks_cluster.main.name
  addon_name   = "vpc-cni"

  # Enforce Kubernetes NetworkPolicies (off by default on EKS).
  configuration_values = jsonencode({
    enableNetworkPolicy = "true"
  })
}

resource "aws_eks_addon" "kube_proxy" {
  cluster_name = aws_eks_cluster.main.name
  addon_name   = "kube-proxy"
}

resource "aws_eks_node_group" "main" {
  cluster_name    = aws_eks_cluster.main.name
  node_group_name = "${local.name}-default"
  node_role_arn   = aws_iam_role.node.arn
  subnet_ids      = aws_subnet.private[*].id

  ami_type       = "AL2023_ARM_64_STANDARD"
  instance_types = ["t4g.xlarge"]
  capacity_type  = "ON_DEMAND"
  disk_size      = 40

  scaling_config {
    desired_size = 1
    min_size     = 1
    max_size     = 1
  }

  # Nodes need their policies attached and pod networking running to join.
  depends_on = [
    aws_iam_role_policy_attachment.node,
    aws_eks_addon.vpc_cni,
    aws_eks_addon.kube_proxy,
  ]
}

# CoreDNS is a Deployment, so it needs a node to schedule on.
resource "aws_eks_addon" "coredns" {
  cluster_name = aws_eks_cluster.main.name
  addon_name   = "coredns"

  depends_on = [aws_eks_node_group.main]
}
