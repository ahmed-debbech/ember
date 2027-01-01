terraform {
  required_version = ">= 1.5"
  required_providers {
    cloudflare = {
      source  = "cloudflare/cloudflare"
      version = "~> 5.30"
    }
  }
}

provider "cloudflare" {
  api_token = var.cloudflare_api_token
}

# Queue that holds one message per queued self-hosted GitHub job.
resource "cloudflare_queue" "jobs" {
  account_id = var.account_id
  queue_name = var.queue_name
}

# The master on machine A pulls from the queue over HTTP.
resource "cloudflare_queue_consumer" "pull" {
  account_id = var.account_id
  queue_id   = cloudflare_queue.jobs.queue_id
  type       = "http_pull"
  settings = {
    batch_size            = 10
    max_retries           = 20     # with 30s retry delay ~= 10 minutes of retries
    visibility_timeout_ms = 120000 # must match the master's pull request
  }
}

# Worker that receives GitHub webhooks and writes to the queue.
resource "cloudflare_workers_script" "webhook" {
  account_id         = var.account_id
  script_name        = var.worker_name
  content            = file("${path.module}/worker.js")
  main_module        = "worker.js"
  compatibility_date = "2025-01-01"

  bindings = [
    {
      name       = "JOBS"
      type       = "queue"
      queue_name = cloudflare_queue.jobs.queue_name
    },
    {
      name = "GITHUB_WEBHOOK_SECRET"
      type = "secret_text"
      text = var.github_webhook_secret
    },
  ]

  # Keep logs so they can be searched later under Workers & Pages ->
  # ci-webhook -> Observability (the live log stream works without this).
  observability = {
    enabled            = true
    head_sampling_rate = 1 # log every request
  }
}

# Expose the worker on https://<worker_name>.<your-subdomain>.workers.dev
resource "cloudflare_workers_script_subdomain" "webhook" {
  account_id       = var.account_id
  script_name      = cloudflare_workers_script.webhook.script_name
  enabled          = true
  previews_enabled = false
}
