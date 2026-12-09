# Native Terraform >= 1.5 import blocks for existing live GCP resources.
# Running `terraform plan` / `terraform apply` adopts these resources cleanly
# without recreating or interrupting production workloads.

import {
  to = google_cloud_run_v2_service.ambigo_server
  id = "projects/crucial-audio-480414-k7/locations/asia-south1/services/ambigo-server"
}

import {
  to = google_sql_database_instance.ambigo
  id = "projects/crucial-audio-480414-k7/instances/ambigo"
}

import {
  to = google_storage_bucket.ambigo_driver_docs
  id = "ambigo-driver-docs"
}

import {
  to = google_service_account.ambigo_driver_docs_writer
  id = "projects/crucial-audio-480414-k7/serviceAccounts/ambigo-driver-docs-writer@crucial-audio-480414-k7.iam.gserviceaccount.com"
}

import {
  to = google_secret_manager_secret.firebase_key
  id = "projects/559193701066/secrets/firebase-key"
}

import {
  to = google_artifact_registry_repository.cloud_run_source_deploy
  id = "projects/crucial-audio-480414-k7/locations/asia-south1/repositories/cloud-run-source-deploy"
}

import {
  to = google_compute_firewall.allow_proxy
  id = "projects/crucial-audio-480414-k7/global/firewalls/allow-proxy"
}

import {
  to = google_compute_address.ambigo_server
  id = "projects/crucial-audio-480414-k7/regions/asia-south1/addresses/ambigo-server"
}

import {
  to = google_compute_address.cloudrun_static_ip
  id = "projects/crucial-audio-480414-k7/regions/asia-south1/addresses/cloudrun-static-ip"
}

import {
  to = google_compute_address.serverless_ipv4_cloudrun
  id = "projects/crucial-audio-480414-k7/regions/asia-south1/addresses/serverless-ipv4-cloudrun-1796369284580555000"
}

import {
  to = google_compute_disk.instance_20260718_181032
  id = "projects/crucial-audio-480414-k7/zones/us-central1-a/disks/instance-20260718-181032"
}

import {
  to = google_compute_instance.instance_20260718_181032
  id = "projects/crucial-audio-480414-k7/zones/us-central1-a/instances/instance-20260718-181032"
}

import {
  to = google_compute_disk.ubuntu_server_3
  id = "projects/crucial-audio-480414-k7/zones/asia-south1-c/disks/ubuntu-server-3"
}

import {
  to = google_compute_instance.ubuntu_server_3
  id = "projects/crucial-audio-480414-k7/zones/asia-south1-c/instances/ubuntu-server-3"
}
