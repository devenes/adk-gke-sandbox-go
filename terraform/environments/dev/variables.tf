variable "project_id" {
  description = "Google Cloud project ID."
  type        = string
}

variable "region" {
  description = "Google Cloud region for GKE Autopilot, VPC subnet, and Artifact Registry."
  type        = string
}

variable "cluster_name" {
  description = "Name of the GKE Autopilot cluster."
  type        = string
  default     = "adk-sandbox-autopilot"
}

variable "network_name" {
  description = "Name of the dedicated VPC network."
  type        = string
  default     = "adk-sandbox-vpc"
}

variable "subnet_name" {
  description = "Name of the GKE subnetwork."
  type        = string
  default     = "adk-sandbox-subnet"
}

variable "artifact_registry_repository_id" {
  description = "Artifact Registry Docker repository ID."
  type        = string
  default     = "adk-sandbox"
}

variable "k8s_namespace" {
  description = "Kubernetes namespace for the ADK Agent and Agent Sandbox resources."
  type        = string
  default     = "agent-sandbox"
}

variable "agent_ksa_name" {
  description = "Kubernetes ServiceAccount name for the ADK Agent."
  type        = string
  default     = "adk-agent-ksa"
}

variable "agent_gsa_account_id" {
  description = "Google Service Account ID for the ADK Agent."
  type        = string
  default     = "adk-sandbox-agent"
}

variable "gke_release_channel" {
  description = "GKE release channel (RAPID required for GKE 1.36+ Agent Sandbox add-on)."
  type        = string
  default     = "RAPID"
}

variable "gke_min_master_version" {
  description = "Minimum GKE control plane version supporting Agent Sandbox v1beta1 (>= 1.36.3-gke.1767000; 1.36.4-gke.2046000 verified in us-central1 RAPID)."
  type        = string
  default     = "1.36.4-gke.2046000"
}

variable "deletion_protection" {
  description = "Enable Terraform deletion protection on the GKE cluster."
  type        = bool
  default     = false
}
