# Singapore Cloud Run service for ambigo-backend (`asia-southeast1`).
#
# Coexists with Mumbai `ambigo-server` (`asia-south1`) during the pilot migration
# to `https://api.ambigo.in` (native Cloud Run Domain Mapping is supported in
# `asia-southeast1`).
#
# Notes:
# - Public access is enabled via `--no-invoker-iam-check` (because the
#   `ambigo.in` org policy blocks `allUsers` IAM bindings).
# - Single-instance scaling (min=1, max=1) matches Mumbai for in-memory
#   LocationStore, WSManager, Centrifuge hub, and InMemoryBus.
# - Container image, Cloud Build deployment labels, and env vars are ignored in
#   lifecycle{} so Cloud Build deployments and runtime env/secrets stay intact.

resource "google_cloud_run_v2_service" "ambigo_server_sg" {
  name         = "ambigo-server-sg"
  location     = "asia-southeast1"
  project      = var.project_id
  ingress      = "INGRESS_TRAFFIC_ALL"
  launch_stage = "GA"

  template {
    service_account                  = google_service_account.ambigo_server_runtime.email
    timeout                          = "3600s"
    max_instance_request_concurrency = 80

    scaling {
      min_instance_count = 0
      max_instance_count = 1
    }

    containers {
      image = "asia-south1-docker.pkg.dev/${var.project_id}/cloud-run-source-deploy/ambigo-in-go-backend/ambigo-server:fec9bdf33c83d65fed6b7832e26883255d0ec9ea"

      ports {
        name           = "http1"
        container_port = 8080
      }

      resources {
        cpu_idle          = true
        startup_cpu_boost = true
        limits = {
          cpu    = "1"
          memory = "512Mi"
        }
      }

      startup_probe {
        failure_threshold     = 1
        initial_delay_seconds = 0
        period_seconds        = 240
        timeout_seconds       = 240

        tcp_socket {
          port = 8080
        }
      }

      volume_mounts {
        name       = "firebase-key-bit-reh"
        mount_path = "/secrets/firebase"
      }

      volume_mounts {
        name       = "cloudsql"
        mount_path = "/cloudsql"
      }
    }

    volumes {
      name = "firebase-key-bit-reh"

      secret {
        secret = google_secret_manager_secret.firebase_key.secret_id

        items {
          path    = "firebase-key"
          version = "latest"
        }
      }
    }

    volumes {
      name = "cloudsql"

      cloud_sql_instance {
        instances = [google_sql_database_instance.ambigo_sg.connection_name]
      }
    }

    vpc_access {
      egress = "PRIVATE_RANGES_ONLY"

      network_interfaces {
        network    = "default"
        subnetwork = "default"
      }
    }
  }

  traffic {
    percent = 100
    type    = "TRAFFIC_TARGET_ALLOCATION_TYPE_LATEST"
  }

  depends_on = [
    google_project_iam_member.ambigo_server_cloudsql_client,
    google_project_iam_member.ambigo_server_log_writer,
    google_project_iam_member.ambigo_server_metric_writer,
    google_storage_bucket_iam_member.ambigo_server_docs_object_admin,
    google_secret_manager_secret_iam_member.ambigo_server_firebase_secret,
    google_service_account_iam_member.cloudbuild_act_as_runtime,
  ]

  lifecycle {
    ignore_changes = [
      client,
      client_version,
      labels,
      template[0].labels,
      template[0].containers[0].image,
      template[0].containers[0].env,
    ]
  }
}

resource "google_cloud_run_domain_mapping" "api_ambigo_in" {
  location = "asia-southeast1"
  name     = "api.ambigo.in"
  project  = var.project_id

  metadata {
    namespace = var.project_id
  }

  spec {
    route_name       = google_cloud_run_v2_service.ambigo_server_sg.name
    certificate_mode = "AUTOMATIC"
  }
}
