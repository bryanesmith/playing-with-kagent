variable "region" {
  description = "AWS Region"
  type        = string
  default     = "us-east-2"
}

# Private: set via TF_VAR_* env vars. No defaults.
variable "monthly_budget" {
  description = "Monthly cost target, USD"
  type        = number
}

variable "daily_alert" {
  description = "Daily spend that triggers an email, USD"
  type        = number
}

variable "alert_email" {
  description = "Address for budget alerts"
  type        = string
}
