# Driver KYC document bucket (protected from accidental deletion and public access).

resource "google_storage_bucket" "ambigo_driver_docs" {
  name                        = "ambigo-driver-docs"
  project                     = var.project_id
  location                    = "US-EAST1"
  storage_class               = "STANDARD"
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"
  force_destroy               = false

  soft_delete_policy {
    retention_duration_seconds = 0
  }

  lifecycle {
    prevent_destroy = true
    ignore_changes  = [encryption]
  }
}
