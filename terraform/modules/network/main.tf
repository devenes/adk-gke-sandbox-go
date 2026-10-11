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

variable "region" {
  description = "Google Cloud region for the subnetwork."
  type        = string
}

variable "network_name" {
  description = "Name of the dedicated VPC network."
  type        = string
}

variable "subnet_name" {
  description = "Name of the regional GKE subnetwork."
  type        = string
}

variable "subnet_cidr" {
  description = "Primary IPv4 CIDR range for the GKE subnetwork."
  type        = string
  default     = "10.10.0.0/20"
}

variable "pods_Secondary_range_name" {
  description = "Secondary range name for GKE pods."
  type        = string
  default     = "gke-pods"
}

variable "pods_cidr" {
  description = "Secondary IPv4 CIDR range for GKE pods."
  type        = string
  default     = "10.112.0.0/14"
}

variable "services_secondary_range_name" {
  description = "Secondary range name for GKE services."
  type        = string
  default     = "gke-services"
}

variable "services_cidr" {
  description = "Secondary IPv4 CIDR range for GKE services."
  type        = string
  default     = "10.116.0.0/20"
}

resource "google_compute_network" "vpc" {
  name                    = var.network_name
  project                 = var.project_id
  auto_create_subnetworks = false
  routing_mode            = "REGIONAL"
}

resource "google_compute_subnetwork" "gke" {
  name                     = var.subnet_name
  project                  = var.project_id
  region                   = var.region
  network                  = google_compute_network.vpc.id
  ip_cidr_range            = var.subnet_cidr
  private_ip_google_access = true

  secondary_ip_range {
    range_name    = var.pods_Secondary_range_name
    ip_cidr_range = var.pods_cidr
  }

  secondary_ip_range {
    range_name    = var.services_secondary_range_name
    ip_cidr_range = var.services_cidr
  }
}

output "network_id" {
  description = "ID of the VPC network."
  value       = google_compute_network.vpc.id
}

output "network_name" {
  description = "Name of the VPC network."
  value       = google_compute_network.vpc.name
}

output "subnet_id" {
  description = "ID of the GKE subnetwork."
  value       = google_compute_subnetwork.gke.id
}

output "subnet_name" {
  description = "Name of the GKE subnetwork."
  value       = google_compute_subnetwork.gke.name
}

output "pods_range_name" {
  description = "Secondary range name for GKE pods."
  value       = var.pods_Secondary_range_name
}

output "services_range_name" {
  description = "Secondary range name for GKE services."
  value       = var.services_secondary_range_name
}
