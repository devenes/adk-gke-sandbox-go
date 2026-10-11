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

variable "agent_gsa_account_id" {
  description = "Account ID for the ADK Agent Google Service Account."
  type        = string
  default     = "adk-sandbox-agent"
}

variable "k8s_namespace" {
  description = "Kubernetes namespace where the ADK Agent ServiceAccount resides."
  type        = string
  default     = "agent-sandbox"
}

variable "agent_ksa_name" {
  description = "Kubernetes ServiceAccount name for the ADK Agent pod."
  type        = string
  default     = "adk-agent-ksa"
}

resource "google_service_account" "agent" {
  project      = var.project_id
  account_id   = var.agent_gsa_account_id
  display_name = "ADK Go Sandbox Agent Service Account"
  description  = "Least-privilege identity for the ADK Go agent to invoke Vertex AI Gemini models and emit telemetry."
}

locals {
  agent_project_roles = toset([
    "roles/aiplatform.user",
    "roles/monitoring.metricWriter",
    "roles/logging.logWriter",
  ])
}

resource "google_project_iam_member" "agent_roles" {
  for_each = local.agent_project_roles

  project = var.project_id
  role    = each.value
  member  = "serviceAccount:${google_service_account.agent.email}"
}

resource "google_service_account_iam_member" "workload_identity_binding" {
  service_account_id = google_service_account.agent.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "serviceAccount:${var.project_id}.svc.id.goog[${var.k8s_namespace}/${var.agent_ksa_name}]"
}

output "agent_gsa_email" {
  description = "Email of the Google Service Account bound to the ADK Agent KSA."
  value       = google_service_account.agent.email
}
