terraform {
  required_version = ">= 1.5.0"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 5.0"
    }
  }

  backend "gcs" {
    bucket = "ambigo-terraform-state-crucial-audio-480414-k7"
    prefix = "prod/gcp"
  }
}

provider "google" {
  project = var.project_id
  region  = var.region
}
