# Artifact Registry repository used by Cloud Run source deployments.

resource "google_artifact_registry_repository" "cloud_run_source_deploy" {
  repository_id = "cloud-run-source-deploy"
  description   = "Cloud Run Source Deployments"
  format        = "DOCKER"
  mode          = "STANDARD_REPOSITORY"
  location      = var.region
  project       = var.project_id
}
