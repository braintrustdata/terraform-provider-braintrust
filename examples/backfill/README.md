# Backfill

Online scoring, an export, Topics, and Patterns, each set to process the
project's existing logs as well as new ones (`start_xact_id = "0"`). Without
`start_xact_id`, they only process data written after creation.

```bash
export BRAINTRUST_API_KEY="..."
terraform init
terraform apply -var="export_role_arn=arn:aws:iam::...:role/..." -var="export_path=s3://..."
```

Requires a Brainstore-backed data plane.
