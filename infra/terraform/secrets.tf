# Secret Manager secret definitions (metadata only — never commit secret values).

resource "google_secret_manager_secret" "firebase_key" {
  project   = var.project_number
  secret_id = "firebase-key"

  replication {
    auto {}
  }
}
