terraform {
  required_version = ">= 1.11.1"
}

# Creating service tokens requires an organization-owner service token. If the
# rest of the configuration uses a user API key, add an aliased provider.
variable "owner_service_token" {
  type      = string
  sensitive = true
}

provider "braintrust" {
  alias   = "owner"
  api_key = var.owner_service_token
}

resource "braintrust_service_account" "ci" {
  name = "ci-pipeline"
}

# This resource stores the raw key in Terraform state. To keep token data out
# of plans and state, use an ephemeral "braintrust_service_token" block instead.
# Create a service token for programmatic API access. Tokens cannot be
# changed in place; to rotate one, replace it with
# `terraform apply -replace=braintrust_service_token.ci`.
resource "braintrust_service_token" "ci" {
  provider           = braintrust.owner
  name               = "ci-pipeline"
  service_account_id = braintrust_service_account.ci.id
}

# The API returns the raw token only at creation; this resource retains it in state.
# sensitive = true redacts normal CLI output, but does not prevent state storage.
output "ci_token" {
  value     = braintrust_service_token.ci.key
  sensitive = true
}
