terraform {
  required_version = ">= 1.14"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "7.23.0"
    }
  }
  backend "gcs" {
    prefix = "taskmaster-demo"
  }
}

provider "google" {
  project = var.project_id
}

resource "google_service_account" "demo" {
  project      = var.project_id
  account_id   = "taskmaster-demo"
  display_name = "Taskmaster Demo"
  description  = "Writes taskmasterd events to Cloud Logging"
}

resource "google_project_iam_member" "log_writer" {
  project = var.project_id
  role    = "roles/logging.logWriter"
  member  = google_service_account.demo.member
}

# 鍵を作らず、手元の gcloud のログインから短命トークンを発行する
resource "google_service_account_iam_member" "token_creator" {
  service_account_id = google_service_account.demo.name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = var.impersonator
}
