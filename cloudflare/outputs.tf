output "queue_id" {
  description = "Put this in ci-master.json as queue_id"
  value       = cloudflare_queue.jobs.queue_id
}

output "webhook_url_hint" {
  description = "GitHub webhook payload URL"
  value       = "https://${var.worker_name}.<your-workers-subdomain>.workers.dev"
}
