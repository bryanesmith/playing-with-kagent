variable "region" {
  description = "AWS Region"
  type        = string
  default     = "us-east-2"
}

variable "admin_cidr" {
  description = "Your public IP as a /32; the only source allowed to reach the public API endpoint."
  type        = string
}
