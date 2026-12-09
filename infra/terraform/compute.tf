# Compute Engine VMs and persistent disks.
#
# - instance_20260718_181032 (us-central1-a, 35.184.201.16): Zwitch Squid proxy VM (port 3128).
# - ubuntu_server_3 (asia-south1-c, 34.100.133.119): Legacy compute instance.
#
# Ephemeral GCP Console SSH keys (`metadata["ssh-keys"]`) are ignored so temporary
# browser SSH sessions do not cause Terraform drift.

resource "google_compute_disk" "instance_20260718_181032" {
  name                      = "instance-20260718-181032"
  project                   = var.project_id
  zone                      = "us-central1-a"
  type                      = "pd-standard"
  size                      = 10
  physical_block_size_bytes = 4096

  lifecycle {
    prevent_destroy = true
    ignore_changes  = [image, licenses, guest_os_features]
  }
}

resource "google_compute_instance" "instance_20260718_181032" {
  name         = "instance-20260718-181032"
  project      = var.project_id
  zone         = "us-central1-a"
  machine_type = "e2-micro"

  boot_disk {
    auto_delete = true
    device_name = "instance-20260718-181032"
    mode        = "READ_WRITE"
    source      = google_compute_disk.instance_20260718_181032.self_link
  }

  network_interface {
    network    = "https://www.googleapis.com/compute/v1/projects/${var.project_id}/global/networks/default"
    subnetwork = "https://www.googleapis.com/compute/v1/projects/${var.project_id}/regions/us-central1/subnetworks/default"
    network_ip = "10.128.0.2"
    stack_type = "IPV4_ONLY"

    access_config {
      nat_ip       = "35.184.201.16"
      network_tier = "PREMIUM"
    }
  }

  service_account {
    email = var.compute_service_account
    scopes = [
      "https://www.googleapis.com/auth/devstorage.read_only",
      "https://www.googleapis.com/auth/logging.write",
      "https://www.googleapis.com/auth/monitoring.write",
      "https://www.googleapis.com/auth/service.management.readonly",
      "https://www.googleapis.com/auth/servicecontrol",
      "https://www.googleapis.com/auth/trace.append",
    ]
  }

  shielded_instance_config {
    enable_integrity_monitoring = true
    enable_vtpm                 = true
  }

  confidential_instance_config {
    enable_confidential_compute = false
  }

  scheduling {
    automatic_restart   = true
    on_host_maintenance = "MIGRATE"
    provisioning_model  = "STANDARD"
  }

  lifecycle {
    prevent_destroy = true
    ignore_changes  = [metadata]
  }
}

resource "google_compute_disk" "ubuntu_server_3" {
  name                      = "ubuntu-server-3"
  project                   = var.project_id
  zone                      = "asia-south1-c"
  type                      = "pd-standard"
  size                      = 30
  physical_block_size_bytes = 4096

  lifecycle {
    prevent_destroy = true
    ignore_changes  = [image, licenses, guest_os_features]
  }
}

resource "google_compute_instance" "ubuntu_server_3" {
  name         = "ubuntu-server-3"
  project      = var.project_id
  zone         = "asia-south1-c"
  machine_type = "e2-medium"
  tags         = ["https-server", "mongodb"]

  boot_disk {
    auto_delete = true
    device_name = "ubuntu-server-3"
    mode        = "READ_WRITE"
    source      = google_compute_disk.ubuntu_server_3.self_link
  }

  network_interface {
    network    = "https://www.googleapis.com/compute/v1/projects/${var.project_id}/global/networks/default"
    subnetwork = "https://www.googleapis.com/compute/v1/projects/${var.project_id}/regions/${var.region}/subnetworks/default"
    network_ip = "10.160.0.4"
    stack_type = "IPV4_ONLY"

    access_config {
      nat_ip       = google_compute_address.ambigo_server.address
      network_tier = "PREMIUM"
    }
  }

  service_account {
    email = var.compute_service_account
    scopes = [
      "https://www.googleapis.com/auth/devstorage.read_only",
      "https://www.googleapis.com/auth/logging.write",
      "https://www.googleapis.com/auth/monitoring.write",
      "https://www.googleapis.com/auth/service.management.readonly",
      "https://www.googleapis.com/auth/servicecontrol",
      "https://www.googleapis.com/auth/trace.append",
    ]
  }

  shielded_instance_config {
    enable_integrity_monitoring = true
    enable_vtpm                 = true
  }

  confidential_instance_config {
    enable_confidential_compute = false
  }

  scheduling {
    automatic_restart   = true
    on_host_maintenance = "MIGRATE"
    provisioning_model  = "STANDARD"
  }

  lifecycle {
    prevent_destroy = true
    ignore_changes  = [metadata, labels]
  }
}
