output "cluster_name" {
  description = "Provisioned GKE Autopilot cluster name."
  value       = module.gke.cluster_name
}

output "workload_identity_pool" {
  description = "Workload Identity fleet pool for the project."
  value       = module.gke.workload_identity_pool
}

output "agent_gsa_email" {
  description = "Google Service Account email for the ADK Go Agent."
  value       = module.iam.agent_gsa_email
}

output "artifact_registry_url" {
  description = "Artifact Registry base URL for container images."
  value       = module.artifact_registry.repository_url
}

output "monitoring_dashboard_id" {
  description = "Cloud Monitoring dashboard resource ID."
  value       = module.monitoring.dashboard_id
}
