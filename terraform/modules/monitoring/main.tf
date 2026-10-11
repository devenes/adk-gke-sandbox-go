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

variable "dashboard_json_path" {
  description = "Path to the Cloud Monitoring dashboard JSON definition."
  type        = string
}

resource "google_monitoring_dashboard" "agent_sandbox" {
  project        = var.project_id
  dashboard_json = file(var.dashboard_json_path)
}

output "dashboard_id" {
  description = "ID of the provisioned Cloud Monitoring dashboard."
  value       = google_monitoring_dashboard.agent_sandbox.id
}
