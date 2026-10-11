# Terraform Infrastructure Guide

All Google Cloud infrastructure is defined declaratively in `terraform/` and validated offline via `make terraform-validate`.

---

## 1. Module Layout

| Path | Purpose | Key Resources |
|---|---|---|
| `terraform/bootstrap/` | Optional bootstrap module for a GCS Terraform remote state bucket | `google_project_service` (`storage.googleapis.com`), `google_storage_bucket` (versioned, uniform bucket-level access, public access enforced) |
| `terraform/modules/apis/` | Enables required Google Cloud APIs | `google_project_service` (`container.googleapis.com`, `compute.googleapis.com`, `iam.googleapis.com`, `iamcredentials.googleapis.com`, `sts.googleapis.com`, `cloudresourcemanager.googleapis.com`, `aiplatform.googleapis.com`, `artifactregistry.googleapis.com`, `monitoring.googleapis.com`, `logging.googleapis.com`) |
| `terraform/modules/network/` | Dedicated regional VPC and GKE secondary IP ranges | `google_compute_network` (`adk-sandbox-vpc`), `google_compute_subnetwork` (`adk-sandbox-subnet`, secondary ranges `gke-pods` `10.16.0.0/14` and `gke-services` `10.20.0.0/20`) |
| `terraform/modules/gke/` | GKE Autopilot cluster with managed Agent Sandbox add-on | `google_container_cluster` (`provider = google-beta`, `enable_autopilot = true`, `release_channel = "RAPID"`, `min_master_version = "1.36.4-gke.2046000"`, `addons_config.agent_sandbox_config.enabled = true`, `private_cluster_config.enable_private_nodes = true`, `enable_private_endpoint = false`, `managed_prometheus.enabled = true`) |
| `terraform/modules/iam/` | Least-privilege Workload Identity for the ADK Agent | `google_service_account` (`adk-agent-sa`), `google_project_iam_member` (`roles/aiplatform.user`, `roles/monitoring.metricWriter`, `roles/logging.logWriter`), `google_service_account_iam_member` (`roles/iam.workloadIdentityUser` bound to `serviceAccount:<project>.svc.id.goog[agent-sandbox/adk-agent-ksa]`) |
| `terraform/modules/artifact-registry/` | Private Docker image repository | `google_artifact_registry_repository` (`adk-sandbox`, `DOCKER` format) |
| `terraform/modules/monitoring/` | Cloud Monitoring Dashboard | `google_monitoring_dashboard` (loads `dashboards/agent-sandbox-dashboard.json`) |
| `terraform/environments/dev/` | Single active infrastructure root (uses local state `terraform.tfstate`) | Composes `apis`, `network`, `gke`, `iam`, `artifact_registry`, and `monitoring` |

> **Regional GKE Version Note (`us-central1` `RAPID`):** Official GKE Agent Sandbox documentation requires GKE version `1.36.3-gke.1767000` or later for `v1beta1` CRDs. Read-only inspection of `gcloud container get-server-config --region=us-central1 --flatten="channels" --filter="channels.channel=RAPID"` confirmed that `1.36.4-gke.2046000` is listed in `validVersions` (`defaultVersion: 1.36.4-gke.1495000`). The target version is configurable via `gke_min_master_version` (`terraform/environments/dev/variables.tf`) and `min_master_version` (`terraform/modules/gke/main.tf`). When targeting another region, verify `validVersions` for that region first.

---

## 2. Offline Formatting & Validation

No cloud credentials or remote state buckets are required to validate `bootstrap`, `environments/dev`, and every child module under `terraform/modules/*` locally:

```bash
make terraform-fmt
make terraform-validate
```

---

## 3. Verified Cloud Provisioning & Teardown Workflow

`terraform/environments/dev` is the single active infrastructure root and uses local Terraform state (`terraform/environments/dev/terraform.tfstate`, excluded from git via `.gitignore`) so that the entire Google Cloud stack can be provisioned and destroyed cleanly with a single state file.

### Provisioning (`terraform apply`)

```bash
cd terraform/environments/dev
cp terraform.tfvars.example terraform.tfvars
# Set project_id = "your-gcp-project-id" and region = "us-central1" in terraform.tfvars
terraform init
terraform plan -out=tfplan
terraform apply tfplan
```

### Verified Outputs (`terraform output`)

| Output | Verified Value (`your-gcp-project-id` / `us-central1`) |
|---|---|
| `cluster_name` | `adk-sandbox-autopilot` |
| `cluster_location` | `us-central1` |
| `cluster_endpoint` | `<cluster-control-plane-ip>` (public control-plane endpoint; worker nodes remain private) |
| `workload_identity_pool` | `your-gcp-project-id.svc.id.goog` |
| `agent_gsa_email` | `adk-agent-sa@your-gcp-project-id.iam.gserviceaccount.com` |
| `artifact_registry_url` | `us-central1-docker.pkg.dev/your-gcp-project-id/adk-sandbox` |
| `monitoring_dashboard_id` | `projects/<project-number>/dashboards/<dashboard-id>` |

### Complete Teardown (`terraform destroy`)

Before destroying infrastructure, delete the Kubernetes workloads in `agent-sandbox` so all `SandboxClaim` and `SandboxWarmPool` resources terminate cleanly:

```bash
# 1. Remove Kubernetes application resources
kubectl delete -k deploy/overlays/dev --ignore-not-found=true

# 2. Destroy all Terraform-managed Google Cloud resources
cd terraform/environments/dev
terraform destroy
```
