# Compute Engine VPC firewall rules and static IP reservations.
# (Legacy mongodb.tf firewall rule intentionally omitted.)

resource "google_compute_firewall" "allow_proxy" {
  name          = "allow-proxy"
  project       = var.project_id
  network       = "https://www.googleapis.com/compute/v1/projects/${var.project_id}/global/networks/default"
  direction     = "INGRESS"
  priority      = 1000
  source_ranges = ["0.0.0.0/0"]

  # Port 3128 serves the authenticated Squid proxy used for Zwitch egress.
  allow {
    protocol = "tcp"
    ports    = ["3128"]
  }
}

resource "google_compute_address" "ambigo_server" {
  name         = "ambigo-server"
  project      = var.project_id
  region       = var.region
  address      = "34.100.133.119"
  address_type = "EXTERNAL"
  network_tier = "PREMIUM"
}

resource "google_compute_address" "cloudrun_static_ip" {
  name         = "cloudrun-static-ip"
  project      = var.project_id
  region       = var.region
  address      = "8.231.89.88"
  address_type = "EXTERNAL"
  network_tier = "PREMIUM"
}

resource "google_compute_address" "serverless_ipv4_cloudrun" {
  name          = "serverless-ipv4-cloudrun-1796369284580555000"
  project       = var.project_id
  region        = var.region
  address       = "10.160.0.16"
  address_type  = "INTERNAL"
  ip_version    = "IPV4"
  network_tier  = "PREMIUM"
  prefix_length = 28
  purpose       = "SERVERLESS"
  subnetwork    = "https://www.googleapis.com/compute/v1/projects/${var.project_id}/regions/${var.region}/subnetworks/default"
}
