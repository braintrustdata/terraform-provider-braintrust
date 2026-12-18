# =============================================================================
# Backfill
# =============================================================================
#
# By default, new automations and online scoring rules only process data
# written after they are created. Set start_xact_id to also process history:
# "0" starts from the beginning of the project's data.
#
# start_xact_id is applied once, at creation. Refreshes, imports, and ordinary
# updates never rewind processing; changing it replaces the resource, which
# processes history again and may re-run paid evaluators or classification.
#
#   export BRAINTRUST_API_KEY="..."
#   terraform apply
#
# =============================================================================

terraform {
  required_version = ">= 1.11.1"

  required_providers {
    braintrust = {
      source = "braintrustdata/braintrust"
      # version = "x.y.z" # pin a specific version
    }
  }
}

provider "braintrust" {}

variable "export_role_arn" {
  description = "IAM role Braintrust assumes to write exports"
  type        = string
  default     = "arn:aws:iam::123456789012:role/BraintrustExportRole"
}

variable "export_path" {
  type    = string
  default = "s3://my-data-lake/braintrust/backfill"
}

resource "braintrust_project" "app" {
  name        = "backfill-example"
  description = "Automations that process existing logs as well as new ones"
}

# =============================================================================
# Online scoring
# =============================================================================

resource "braintrust_function" "non_empty" {
  project_id    = braintrust_project.app.id
  name          = "Non-empty output"
  slug          = "non-empty-output"
  function_type = "scorer"

  function_data_json = jsonencode({
    type = "code"
    data = {
      type            = "inline"
      runtime_context = { runtime = "node", version = "20" }
      code            = "function handler({ output }) { return output ? 1 : 0; }"
    }
  })
}

# Backfilling requires an active rule; the provider will not activate one.
resource "braintrust_project_score" "non_empty" {
  project_id    = braintrust_project.app.id
  name          = "Non-empty output"
  score_type    = "online"
  start_xact_id = "0"

  config_json = jsonencode({
    online = {
      status             = "active"
      sampling_rate      = 1
      apply_to_root_span = true
      scorers            = [{ type = "function", id = braintrust_function.non_empty.id }]
    }
  })
}

# =============================================================================
# Export
# =============================================================================

resource "braintrust_project_automation" "export" {
  project_id    = braintrust_project.app.id
  name          = "Export traces"
  start_xact_id = "0"

  export_config = {
    export_type      = "log_traces"
    export_path      = var.export_path
    format           = "parquet"
    interval_seconds = 86400

    aws_iam_credentials = {
      role_arn    = var.export_role_arn
      external_id = "braintrust-backfill-example" # must match the role's trust policy
    }
  }
}

# =============================================================================
# Topics
# =============================================================================

resource "braintrust_function" "user_message" {
  project_id    = braintrust_project.app.id
  name          = "User message"
  slug          = "user-message"
  function_type = "preprocessor"

  function_data_json = jsonencode({
    type = "code"
    data = {
      type            = "inline"
      runtime_context = { runtime = "quickjs", version = "ES2023" }
      code            = "function handler(spanData) { return { text: String(spanData.input || '') }; }"
    }
  })
}

resource "braintrust_function" "product_area" {
  project_id    = braintrust_project.app.id
  name          = "Product area"
  slug          = "product-area"
  function_type = "facet"

  function_data_json = jsonencode({
    type             = "facet"
    prompt           = "Which product area is the user asking about? Answer in two to four words, or NONE if unclear."
    no_match_pattern = "^NONE$"
    preprocessor     = { type = "function", id = braintrust_function.user_message.id }
  })
}

# Backfilling Topics works for the project_logs (default) and
# project_experiments data scopes, not a single experiment.
resource "braintrust_project_automation" "topics" {
  project_id    = braintrust_project.app.id
  name          = "Topics"
  start_xact_id = "0"

  config_json = jsonencode({
    event_type          = "topic"
    sampling_rate       = 0.25
    facet_functions     = [{ type = "function", id = braintrust_function.product_area.id }]
    topic_map_functions = []
    # Braintrust fills these in when omitted, so set them to avoid a diff.
    rerun_seconds       = 86400
    backfill_time_range = "259200s"
  })
}

# =============================================================================
# Patterns
# =============================================================================

# Patterns backfills by answering pattern questions on past traces, so it
# requires classification (a daily_target_usd above 0).
resource "braintrust_project_automation" "patterns" {
  project_id    = braintrust_project.app.id
  name          = "Pattern discovery"
  start_xact_id = "0"

  config_json = jsonencode({
    event_type     = "windowed"
    product_origin = "patterns"
    status         = "active"
    window = {
      window_seconds           = 2592000 # 30 days
      schedule                 = { type = "interval", evaluation_interval_seconds = 86400 }
      evaluation_delay_seconds = 0
    }
    loop = {
      prompt                = "Find recurring patterns in this project's traces."
      agent_slug            = "loop-chat"
      include_trigger_input = false
      auto_approve_tools    = ["new_pattern", "update_pattern", "create_preprocessor"]
    }
    patterns = {
      classification = { daily_target_usd = 5 }
    }
    actions = []
  })
}
