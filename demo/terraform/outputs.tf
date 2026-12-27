output "service_account_email" {
  description = "Service account to pass to gcloud --impersonate-service-account"
  value       = google_service_account.demo.email
}
