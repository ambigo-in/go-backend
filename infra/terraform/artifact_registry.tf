# Artifact Registry repository used by Cloud Run source deployments.

resource "google_artifact_registry_repository" "cloud_run_source_deploy" {
  repository_id = "cloud-run-source-deploy"
  description   = "Cloud Run Source Deployments"
  format        = "DOCKER"
  mode          = "STANDARD_REPOSITORY"
  location      = var.region
  project       = var.project_id
}

resource "google_artifact_registry_repository" "cloud_run_source_deploy_sg" {
  repository_id = "cloud-run-source-deploy"
  description   = "Cloud Run Source Deployments (Singapore)"
  format        = "DOCKER"
  mode          = "STANDARD_REPOSITORY"
  location      = "asia-southeast1"
  project       = var.project_id
}
