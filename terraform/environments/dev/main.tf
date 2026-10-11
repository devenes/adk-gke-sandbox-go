module "apis" {
  source     = "../../modules/apis"
  project_id = var.project_id
}

module "network" {
  source       = "../../modules/network"
  project_id   = var.project_id
  region       = var.region
  network_name = var.network_name
  subnet_name  = var.subnet_name

  depends_on = [module.apis]
}

module "gke" {
  source = "../../modules/gke"
  providers = {
    google-beta = google-beta
  }

  project_id          = var.project_id
  region              = var.region
  cluster_name        = var.cluster_name
  network_id          = module.network.network_id
  subnet_id           = module.network.subnet_id
  pods_range_name     = module.network.pods_range_name
  services_range_name = module.network.services_range_name
  release_channel     = var.gke_release_channel
  min_master_version  = var.gke_min_master_version
  deletion_protection = var.deletion_protection

  depends_on = [module.apis]
}

module "iam" {
  source               = "../../modules/iam"
  project_id           = var.project_id
  agent_gsa_account_id = var.agent_gsa_account_id
  k8s_namespace        = var.k8s_namespace
  agent_ksa_name       = var.agent_ksa_name

  depends_on = [module.gke]
}

module "artifact_registry" {
  source        = "../../modules/artifact-registry"
  project_id    = var.project_id
  region        = var.region
  repository_id = var.artifact_registry_repository_id

  depends_on = [module.apis]
}

module "monitoring" {
  source              = "../../modules/monitoring"
  project_id          = var.project_id
  dashboard_json_path = "${path.module}/../../../dashboards/agent-sandbox-dashboard.json"

  depends_on = [module.apis]
}
