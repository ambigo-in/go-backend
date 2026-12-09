# Ambigo GCP Infrastructure (Terraform >= 1.5)

This directory tracks Ambigo's live Google Cloud infrastructure cleanly without storing any secrets or Terraform state in Git.

## Files
- `versions.tf` — Terraform & `hashicorp/google` constraints (+ optional GCS remote state backend)
- `variables.tf` — Project ID (`crucial-audio-480414-k7`), project number, region (`asia-south1`), Cloud Run SA
- `cloudrun.tf` — `ambigo-server` Cloud Run v2 (`min=1`, `max=1`, `concurrency=80`, `timeout=3600s`, `512Mi`, `1 CPU`, Cloud SQL & `firebase-key` mounts; ignores `image`, `env`, and Cloud Build labels)
- `cloudsql.tf` — `ambigo` Cloud SQL PostgreSQL 18 instance (`deletion_protection` + `prevent_destroy`)
- `storage.tf` — `ambigo-driver-docs` GCS bucket (`prevent_destroy`)
- `iam.tf` — `ambigo-driver-docs-writer` Service Account (+ notes on Cloud Run SA)
- `secrets.tf` — `firebase-key` Secret Manager definition (metadata only, no values)
- `artifact_registry.tf` — `cloud-run-source-deploy` Docker repository
- `network.tf` — `allow-proxy` firewall rule (`3128`) and reserved compute addresses
- `compute.tf` — `instance-20260718-181032` (Zwitch proxy VM) and `ubuntu-server-3`
- `imports.tf` — Native Terraform `import` blocks for adopting existing GCP resources safely

## Usage (First-Time Import on Local Machine / Cloud Shell)
1. Authenticate with GCP (`gcloud auth application-default login` or Cloud Shell).
2. Run:
   ```bash
   cd infra/terraform
   terraform init
   terraform plan
   ```
3. Verify `terraform plan` shows imports and **zero unintended destroys/replaces** on Cloud SQL, GCS, or Compute disks before running `terraform apply`.

## AI Agent / CLI Guardrail
- Safe read-only inspection: `terraform plan`, `terraform show`, `gcloud ... describe`.
- Always review the `terraform plan` diff manually before running `terraform apply`.
- Keep `.tfstate*` and `*.tfvars` out of Git (enforced by `.gitignore`).
