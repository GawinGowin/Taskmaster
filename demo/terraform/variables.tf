variable "project_id" {
  description = "Google Cloud Project ID"
  type        = string
}

variable "impersonator" {
  description = "Who may issue tokens for the demo service account (user:you@example.com)"
  type        = string

  validation {
    condition     = can(regex("^(user|group|serviceAccount):.+@.+$", var.impersonator))
    error_message = "Must look like user:you@example.com."
  }
}
