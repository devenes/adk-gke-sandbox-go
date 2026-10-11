terraform {
  required_version = ">= 1.6.0, < 2.0.0"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = ">= 7.25.0, < 8.0.0"
    }
  }
}

variable "project_id" {
  description = "Google Cloud project ID."
  type        = string
}

variable "apis" {
  description = "Required Google Cloud APIs to enable for GKE Autopilot, Workload Identity, Vertex AI, Artifact Registry, and Observability."
  type        = set(string)
  default = [
    "cloudresourcemanager.googleapis.com",
    "container.googleapis.com",
    "compute.googleapis.com",
    "iam.googleapis.com",
    "iamcredentials.googleapis.com",
    "sts.googleapis.com",
    "aiplatform.googleapis.com",
    "artifactregistry.googleapis.com",
    "monitoring.googleapis.com",
    "logging.googleapis.com",
  ]
}

resource "google_project_service" "enabled" {
  for_each = var.apis

  project            = var.project_id
  service            = each.value
  disable_on_destroy = false
}

output "enabled_apis" {
  description = "Set of enabled Google Cloud API service names."
  value       = [for s in google_project_service.enabled : s.service]
}
