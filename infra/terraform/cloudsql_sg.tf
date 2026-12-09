# Singapore (asia-southeast1) Cloud SQL PostgreSQL 18 instance for Ambigo.
# Deployed alongside Mumbai (`ambigo`) until Play Store apps migrate to
# api.ambigo.in, after which `ambigo` in asia-south1 will be retired.

resource "google_sql_database_instance" "ambigo_sg" {
  name                = "ambigo-sg"
  project             = var.project_id
  region              = "asia-southeast1"
  database_version    = "POSTGRES_18"
  instance_type       = "CLOUD_SQL_INSTANCE"
  deletion_protection = true

  settings {
    activation_policy            = "ALWAYS"
    availability_type            = "ZONAL"
    connector_enforcement        = "NOT_REQUIRED"
    deletion_protection_enabled  = true
    disk_autoresize              = true
    disk_autoresize_limit        = 0
    disk_size                    = 10
    disk_type                    = "PD_SSD"
    edition                      = "ENTERPRISE"
    enable_dataplex_integration  = true
    enable_google_ml_integration = false
    pricing_plan                 = "PER_USE"
    tier                         = "db-custom-1-3840"

    backup_configuration {
      binary_log_enabled             = false
      enabled                        = true
      location                       = "asia"
      point_in_time_recovery_enabled = true
      start_time                     = "17:00"
      transaction_log_retention_days = 7

      backup_retention_settings {
        retained_backups = 7
        retention_unit   = "COUNT"
      }
    }

    database_flags {
      name  = "cloudsql.iam_authentication"
      value = "on"
    }

    insights_config {
      query_insights_enabled  = false
      query_plans_per_minute  = 0
      record_application_tags = false
      record_client_address   = false
    }

    ip_configuration {
      ipv4_enabled                                  = false
      enable_private_path_for_google_cloud_services = false
      private_network                               = "projects/${var.project_id}/global/networks/default"
      server_ca_mode                                = "GOOGLE_MANAGED_CAS_CA"
    }

    location_preference {
      zone = "asia-southeast1-a"
    }

    password_validation_policy {
      complexity                  = "COMPLEXITY_DEFAULT"
      disallow_username_substring = true
      enable_password_policy      = true
      min_length                  = 8
      reuse_interval              = 0
    }
  }

  lifecycle {
    prevent_destroy = true
    ignore_changes = [
      maintenance_version,
      root_password,
    ]
  }
}
