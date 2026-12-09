# Service accounts and least-privilege IAM bindings.

# Dedicated service account for writing to the driver KYC bucket (pre-existing).
resource "google_service_account" "ambigo_driver_docs_writer" {
  account_id   = "ambigo-driver-docs-writer"
  display_name = "Ambigo Driver Docs Writer"
  description  = "Service account with write access to ambigo-driver-docs bucket"
  project      = var.project_id
}

# Dedicated least-privilege runtime service account for Cloud Run (ambigo-server),
# replacing the broad default Compute Engine service account.
resource "google_service_account" "ambigo_server_runtime" {
  account_id   = "ambigo-server-runtime"
  display_name = "Ambigo Server Cloud Run Runtime"
  description  = "Least-privilege runtime service account for Cloud Run ambigo-server"
  project      = var.project_id
}

resource "google_project_iam_member" "ambigo_server_cloudsql_client" {
  project = var.project_id
  role    = "roles/cloudsql.client"
  member  = "serviceAccount:${google_service_account.ambigo_server_runtime.email}"
}

resource "google_project_iam_member" "ambigo_server_log_writer" {
  project = var.project_id
  role    = "roles/logging.logWriter"
  member  = "serviceAccount:${google_service_account.ambigo_server_runtime.email}"
}

resource "google_project_iam_member" "ambigo_server_metric_writer" {
  project = var.project_id
  role    = "roles/monitoring.metricWriter"
  member  = "serviceAccount:${google_service_account.ambigo_server_runtime.email}"
}

resource "google_storage_bucket_iam_member" "ambigo_server_docs_object_admin" {
  bucket = google_storage_bucket.ambigo_driver_docs.name
  role   = "roles/storage.objectAdmin"
  member = "serviceAccount:${google_service_account.ambigo_server_runtime.email}"
}

resource "google_secret_manager_secret_iam_member" "ambigo_server_firebase_secret" {
  project   = var.project_id
  secret_id = google_secret_manager_secret.firebase_key.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${google_service_account.ambigo_server_runtime.email}"
}

# Allow Cloud Build deploy service account to deploy Cloud Run with ambigo-server-runtime.
resource "google_service_account_iam_member" "cloudbuild_act_as_runtime" {
  service_account_id = google_service_account.ambigo_server_runtime.name
  role               = "roles/iam.serviceAccountUser"
  member             = "serviceAccount:${var.compute_service_account}"
}
