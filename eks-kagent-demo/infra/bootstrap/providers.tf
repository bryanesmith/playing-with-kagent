# Credentials come from AWS_PROFILE (SSO).
provider "aws" {
  region = var.region

  default_tags {
    tags = {
      project = "kagent-lab"
      stack   = "bootstrap"
    }
  }
}
