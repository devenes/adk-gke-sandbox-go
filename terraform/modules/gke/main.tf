terraform {
  required_version = ">= 1.6.0, < 2.0.0"

  required_providers {
    google-beta = {
      source  = "hashicorp/google-beta"
      version = ">= 7.25.0, < 8.0.0"
    }
  }
}

variable "project_id" {
  description = "Google Cloud project ID."
  type        = string
}

variable "region" {
  description = "Google Cloud region for the GKE Autopilot cluster."
  type        = string
}

variable "cluster_name" {
  description = "Name of the GKE Autopilot cluster."
  type        = string
}

variable "network_id" {
  description = "VPC network ID."
  type        = string
}

variable "subnet_id" {
  description = "Subnetwork ID."
  type        = string
}

variable "pods_range_name" {
  description = "Secondary IP range name for GKE pods."
  type        = string
}

variable "services_range_name" {
  description = "Secondary IP range name for GKE services."
  type        = string
}

variable "release_channel" {
  description = "GKE release channel (RAPID required for GKE 1.36+ Agent Sandbox add-on)."
  type        = string
  default     = "RAPID"

  validation {
    condition     = contains(["RAPID", "REGULAR", "STABLE", "EXTENDED", "UNSPECIFIED"], var.release_channel)
    error_message = "release_channel must be one of RAPID, REGULAR, STABLE, EXTENDED, or UNSPECIFIED."
  }
}

variable "min_master_version" {
  description = "Minimum GKE control plane version supporting the managed Agent Sandbox v1beta1 add-on (>= 1.36.3-gke.1767000; 1.36.4-gke.2046000 verified in us-central1 RAPID)."
  type        = string
  default     = "1.36.4-gke.2046000"

  validation {
    condition     = length(trimspace(var.min_master_version)) > 0
    error_message = "min_master_version must not be empty."
  }
}

variable "deletion_protection" {
  description = "Whether Terraform deletion protection is enabled on the GKE cluster."
  type        = bool
  default     = false
}

resource "google_container_cluster" "autopilot" {
  provider = google-beta

  name                = var.cluster_name
  project             = var.project_id
  location            = var.region
  enable_autopilot    = true
  deletion_protection = var.deletion_protection

  network    = var.network_id
  subnetwork = var.subnet_id

  min_master_version = var.min_master_version

  release_channel {
    channel = var.release_channel
  }

  ip_allocation_policy {
    cluster_secondary_range_name  = var.pods_range_name
    services_secondary_range_name = var.services_range_name
  }

  control_plane_endpoints_config {
    ip_endpoints_config {
      enabled = true
    }
  }

  private_cluster_config {
    enable_private_nodes    = true
    enable_private_endpoint = false
  }

  addons_config {
    agent_sandbox_config {
      enabled = true
    }
  }

  logging_config {
    enable_components = [
      "SYSTEM_COMPONENTS",
      "WORKLOADS",
    ]
  }

  monitoring_config {
    enable_components = [
      "SYSTEM_COMPONENTS",
    ]
    managed_prometheus {
      enabled = true
    }
  }
}

output "cluster_name" {
  description = "GKE Autopilot cluster name."
  value       = google_container_cluster.autopilot.name
}

output "cluster_endpoint" {
  description = "GKE control plane endpoint."
  value       = google_container_cluster.autopilot.endpoint
  sensitive   = true
}

output "workload_identity_pool" {
  description = "Workload Identity fleet pool for the project."
  value       = "${var.project_id}.svc.id.goog"
}
