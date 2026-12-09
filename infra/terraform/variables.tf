variable "project_id" {
  description = "Primary GCP project ID for Ambigo production infrastructure."
  type        = string
  default     = "crucial-audio-480414-k7"
}

variable "project_number" {
  description = "GCP project number (used by Secret Manager secret resource path)."
  type        = string
  default     = "559193701066"
}

variable "region" {
  description = "Primary GCP region for Cloud Run, Cloud SQL, and Artifact Registry."
  type        = string
  default     = "asia-south1"
}

variable "compute_service_account" {
  description = "Service account email attached to GCE VMs and Cloud Build deploys."
  type        = string
  default     = "559193701066-compute@developer.gserviceaccount.com"
}
