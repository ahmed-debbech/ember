variable "cloudflare_api_token" {
  description = "Token used by Terraform (Workers Scripts:Edit, Queues:Edit)"
  type        = string
  sensitive   = true
}

variable "account_id" {
  description = "Cloudflare account id"
  type        = string
}

variable "github_webhook_secret" {
  description = "Secret configured on the GitHub webhook"
  type        = string
  sensitive   = true
}

variable "queue_name" {
  type    = string
  default = "ci-jobs"
}

variable "worker_name" {
  type    = string
  default = "ci-webhook"
}
