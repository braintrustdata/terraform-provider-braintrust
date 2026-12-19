package provider

import (
	"context"
	"encoding/json"

	"github.com/braintrustdata/braintrust-sdk-go/openapi"
	"github.com/braintrustdata/terraform-provider-braintrust/internal/client"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/objectvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/oapi-codegen/nullable"
)

var (
	_ resource.Resource                = &projectAutomationResource{}
	_ resource.ResourceWithConfigure   = &projectAutomationResource{}
	_ resource.ResourceWithImportState = &projectAutomationResource{}
	_ resource.ResourceWithModifyPlan  = &projectAutomationResource{}
)

// NewProjectAutomationResource returns a new project automation resource.
func NewProjectAutomationResource() resource.Resource {
	return &projectAutomationResource{}
}

type projectAutomationResource struct {
	client *client.Client
}

func (r *projectAutomationResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_project_automation"
}

// ---------------------------------------------------------------------------
// Schema helpers — reusable sub-schemas for webhook / slack action.
// ---------------------------------------------------------------------------

func webhookActionAttribute() schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Optional:    true,
		Description: "Send an HTTP POST to a webhook URL when the automation triggers.",
		Attributes: map[string]schema.Attribute{
			"url": schema.StringAttribute{
				Required:    true,
				Description: "The webhook URL to send the request to.",
			},
		},
	}
}

func slackActionAttribute() schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Optional:    true,
		Description: "Post a message to a Slack channel when the automation triggers.",
		Attributes: map[string]schema.Attribute{
			"workspace_id": schema.StringAttribute{
				Required:    true,
				Description: "The Slack workspace ID.",
			},
			"channel": schema.StringAttribute{
				Required:    true,
				Description: "The Slack channel ID to post to.",
			},
			"message_template": schema.StringAttribute{
				Optional:    true,
				Description: "Custom message template for the alert.",
			},
		},
	}
}

func (r *projectAutomationResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: 0,
		MarkdownDescription: "Manages a Braintrust project automation rule. Automations allow you to " +
			"set up alerts (webhook or Slack), scheduled data exports, data retention policies, " +
			"and environment-update notifications for a project.\n\n" +
			"Exactly one of `logs_config`, `export_config`, `retention_config`, " +
			"`environment_update_config`, or `config_json` must be specified. " +
			"Use `config_json` for API automation variants not modeled by the structured attributes.",
		Attributes: map[string]schema.Attribute{
			"id": computedStringAttribute("Unique identifier for the project automation."),
			"project_id": schema.StringAttribute{
				Required:    true,
				Description: "The project this automation belongs to.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"name": schema.StringAttribute{
				Required:    true,
				Description: "Name of the project automation.",
			},
			"description": schema.StringAttribute{
				Optional:    true,
				Description: "Textual description of the project automation.",
			},
			"user_id": computedStringAttribute("The user who created this automation."),
			"created": computedStringAttribute("Date of creation."),
			"config_json": schema.StringAttribute{
				Optional: true,
				Description: "Raw project automation config JSON. Use for API event types without a structured config attribute, such as topic. Mutually exclusive with all structured config attributes. " +
					"Keys left out are not reported as drift, so defaults Braintrust fills in for them are ignored. " +
					"Changing config_json replaces the whole config, resetting keys it leaves out.",
				Validators: []validator.String{
					stringvalidator.ExactlyOneOf(
						path.MatchRoot("logs_config"),
						path.MatchRoot("export_config"),
						path.MatchRoot("retention_config"),
						path.MatchRoot("environment_update_config"),
					),
				},
			},

			"start_xact_id": schema.StringAttribute{
				Optional: true,
				Description: "Opt in to processing historical data from this transaction ID, as a non-negative decimal string. " +
					"Set to \"0\" to process all available history. Omit to process only data written after creation. " +
					"Supported for Brainstore-backed btql_export (`export_config`), topic, and Patterns automations " +
					"(the latter two via `config_json`). Topics must use the project_logs or project_experiments data_scope, " +
					"and Patterns must have classification enabled (patterns.classification.daily_target_usd > 0). " +
					"Applied only during creation; refresh, import, and ordinary updates never rewind processing. " +
					"Changing this value replaces the automation with a new ID and may re-export data or run paid " +
					"classification again. Import leaves this unset because the original starting position cannot be recovered.",
				Validators: []validator.String{
					startXactIDValidator{},
				},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},

			// ---------------------------------------------------------------
			// Config variant 1: logs — alert on log events matching a filter.
			// ---------------------------------------------------------------
			"logs_config": schema.SingleNestedAttribute{
				Optional: true,
				Description: "Alert when log events match a BTQL filter. " +
					"Exactly one of `webhook_action` or `slack_action` must be specified.",
				Validators: []validator.Object{
					objectvalidator.ExactlyOneOf(
						path.MatchRoot("export_config"),
						path.MatchRoot("retention_config"),
						path.MatchRoot("environment_update_config"),
						path.MatchRoot("config_json"),
					),
				},
				Attributes: map[string]schema.Attribute{
					"btql_filter": schema.StringAttribute{
						Required:    true,
						Description: "BTQL filter expression to match log rows.",
					},
					"interval_seconds": schema.Int64Attribute{
						Required:    true,
						Description: "Fire the action at most once per this many seconds (1–2592000).",
						Validators: []validator.Int64{
							int64validator.Between(1, 2592000),
						},
					},
					"webhook_action": webhookActionAttribute(),
					"slack_action":   slackActionAttribute(),
				},
			},

			// ---------------------------------------------------------------
			// Config variant 2: btql_export — scheduled data export to S3.
			// ---------------------------------------------------------------
			"export_config": schema.SingleNestedAttribute{
				Optional:    true,
				Description: "Schedule periodic data exports to cloud storage (e.g. S3).",
				Attributes: map[string]schema.Attribute{
					"export_type": schema.StringAttribute{
						Required:    true,
						Description: "What to export. " + oneOfDescription("log_traces", "log_spans", "btql_query"),
						Validators: []validator.String{
							stringvalidator.OneOf("log_traces", "log_spans", "btql_query"),
						},
					},
					"btql_query": schema.StringAttribute{
						Optional:    true,
						Description: "The BTQL query to export. Required when `export_type` is `btql_query`.",
					},
					"export_path": schema.StringAttribute{
						Required:    true,
						Description: "Storage path including protocol, e.g. \"s3://bucket/prefix\".",
					},
					"format": schema.StringAttribute{
						Required:    true,
						Description: "Export format. " + oneOfDescription("jsonl", "parquet"),
						Validators: []validator.String{
							stringvalidator.OneOf("jsonl", "parquet"),
						},
					},
					"interval_seconds": schema.Int64Attribute{
						Required:    true,
						Description: "Export interval in seconds (1–2592000).",
						Validators: []validator.Int64{
							int64validator.Between(1, 2592000),
						},
					},
					"batch_size": schema.Int64Attribute{
						Optional:    true,
						Description: "Number of rows to export in each batch.",
					},
					"aws_iam_credentials": schema.SingleNestedAttribute{
						Required:    true,
						Description: "AWS IAM role credentials for cross-account S3 access. The API requires these for S3 exports.",
						Attributes: map[string]schema.Attribute{
							"role_arn": schema.StringAttribute{
								Required:    true,
								Description: "The ARN of the IAM role to assume.",
							},
							"external_id": schema.StringAttribute{
								Required:    true,
								Description: "The external ID for the role trust policy. The API requires this value at creation.",
							},
						},
					},
				},
			},

			// ---------------------------------------------------------------
			// Config variant 3: retention — data retention policy.
			// ---------------------------------------------------------------
			"retention_config": schema.SingleNestedAttribute{
				Optional:    true,
				Description: "Set a data retention policy for the project.",
				Attributes: map[string]schema.Attribute{
					"object_type": schema.StringAttribute{
						Required:    true,
						Description: "The type of data to apply retention to. " + oneOfDescription("project_logs", "experiment", "dataset"),
						Validators: []validator.String{
							stringvalidator.OneOf("project_logs", "experiment", "dataset"),
						},
					},
					"retention_days": schema.Int64Attribute{
						Required:    true,
						Description: "Number of days to retain data. 0 means delete immediately.",
						Validators: []validator.Int64{
							int64validator.AtLeast(0),
						},
					},
				},
			},

			// ---------------------------------------------------------------
			// Config variant 4: environment_update — notify on env changes.
			// ---------------------------------------------------------------
			"environment_update_config": schema.SingleNestedAttribute{
				Optional: true,
				Description: "Notify when an environment is updated. " +
					"Exactly one of `webhook_action` or `slack_action` must be specified.",
				Attributes: map[string]schema.Attribute{
					"environment_filter": schema.ListAttribute{
						Optional:    true,
						ElementType: types.StringType,
						Description: "Optional list of environment slugs to filter by. If empty, all environments trigger the action.",
					},
					"webhook_action": webhookActionAttribute(),
					"slack_action":   slackActionAttribute(),
				},
			},
		},
	}
}

// ModifyPlan checks backfill support only when an automation will be created,
// so a remembered starting cursor never blocks later changes to its config.
// It reads attributes individually: config blocks may be unknown until apply,
// and the model's nested structs cannot hold unknown values.
func (r *projectAutomationResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var startXactID, projectID types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("start_xact_id"), &startXactID)...)
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("project_id"), &projectID)...)
	if resp.Diagnostics.HasError() || startXactID.IsNull() || startXactID.IsUnknown() {
		return
	}
	if !req.State.Raw.IsNull() {
		var stateStartXactID, stateProjectID types.String
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("start_xact_id"), &stateStartXactID)...)
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("project_id"), &stateProjectID)...)
		if resp.Diagnostics.HasError() {
			return
		}
		// These are the only attributes that replace the automation.
		if startXactID.Equal(stateStartXactID) && projectID.Equal(stateProjectID) {
			return
		}
	}

	// Config computed during apply is validated by Create once it is known.
	var attrs map[string]tftypes.Value
	if err := req.Plan.Raw.As(&attrs); err != nil {
		return
	}
	for _, name := range automationConfigAttributes {
		if !attrs[name].IsFullyKnown() {
			return
		}
	}
	var plan projectAutomationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	configJSON, err := buildConfigJSON(&plan)
	if err != nil {
		// Create reports config errors with full context.
		return
	}
	if _, err := automationBackfillFor(projectID.ValueString(), configJSON); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("start_xact_id"), "Invalid Automation Backfill", err.Error())
	}
}

// automationConfigAttributes are the mutually exclusive config attributes.
var automationConfigAttributes = []string{
	"config_json", "logs_config", "export_config", "retention_config", "environment_update_config",
}

func (r *projectAutomationResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = clientFromProviderData(req.ProviderData, &resp.Diagnostics)
}

// ---------------------------------------------------------------------------
// CRUD
// ---------------------------------------------------------------------------

func (r *projectAutomationResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan projectAutomationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !requireClient(r.client, &resp.Diagnostics) {
		return
	}

	configJSON, err := buildConfigJSON(&plan)
	if err != nil {
		resp.Diagnostics.AddError("Invalid Config", err.Error())
		return
	}

	var backfill *automationBackfill
	if !plan.StartXactID.IsNull() {
		target, err := automationBackfillFor(plan.ProjectID.ValueString(), configJSON)
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("start_xact_id"), "Invalid Automation Backfill", err.Error())
			return
		}
		backfill = &target
	}

	projectID, err := parseUUID(plan.ProjectID, "project_id")
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("project_id"), "Invalid Project ID", err.Error())
		return
	}
	createReq := openapi.CreateProjectAutomation{
		ProjectId:   projectID,
		Name:        plan.Name.ValueString(),
		Description: tfStringToNullable(plan.Description),
	}
	body, err := client.JSONBody(createReq, map[string]json.RawMessage{"config": configJSON})
	if err != nil {
		resp.Diagnostics.AddError("Error Creating Project Automation", err.Error())
		return
	}

	tflog.Debug(ctx, "Creating project automation", map[string]any{
		"project_id": plan.ProjectID.ValueString(),
		"name":       createReq.Name,
	})

	createResp, err := client.Write(r.client.API.PostProjectAutomationWithBodyWithResponse(ctx, client.JSONContentType, body))
	var created *projectAutomation
	if err == nil {
		var createdBody *openapi.ProjectAutomation
		createdBody, err = client.Created(createResp.HTTPResponse, createResp.JSON200, "project automation")
		if err == nil {
			created, err = client.WrittenRaw(createdBody, createResp.Body)
		}
	}
	if err != nil {
		resp.Diagnostics.AddError("Error Creating Project Automation", err.Error())
		return
	}

	if backfill != nil {
		if err := r.startAutomationBackfill(ctx, created.Value.Id.String(), *backfill, plan.StartXactID.ValueString()); err != nil {
			// Keep the created ID even when initialization may have committed.
			// Terraform can then replace the failed creation without orphaning it.
			mapProjectAutomationToModel(ctx, created, &plan)
			resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
			resp.Diagnostics.AddError("Error Initializing Automation Cursor",
				"Automation was created (ID: "+created.Value.Id.String()+") but its starting cursor could not be confirmed: "+err.Error()+
					". The automation remains tracked in Terraform state; inspect its progress before retrying, as historical data may already have been exported or processed.")
			return
		}
	}

	// Read back to ensure state is consistent.
	automation, err := getProjectAutomation(ctx, r.client, created.Value.Id.String())
	if err != nil {
		mapProjectAutomationToModel(ctx, created, &plan)
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		resp.Diagnostics.AddError("Error Reading Project Automation After Create", "Automation was created (ID: "+created.Value.Id.String()+") but could not be read: "+err.Error())
		return
	}

	mapProjectAutomationToModel(ctx, automation, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// startAutomationBackfill rewinds a newly created automation to startXactID.
func (r *projectAutomationResource) startAutomationBackfill(ctx context.Context, automationID string, backfill automationBackfill, startXactID string) error {
	if backfill.seedObjectCursor {
		if err := r.client.UpsertAutomationObjectCursor(ctx, automationID, backfill.objectID); err != nil {
			return err
		}
	}
	return r.client.ResetAutomationCursors(ctx, automationID, backfill.objectID, startXactID)
}

func (r *projectAutomationResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state projectAutomationModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !requireClient(r.client, &resp.Diagnostics) {
		return
	}

	automation, err := getProjectAutomation(ctx, r.client, state.ID.ValueString())
	if err != nil {
		if client.IsNotFoundError(err) {
			tflog.Warn(ctx, "Project automation not found, removing from state", map[string]any{
				"id": state.ID.ValueString(),
			})
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Error Reading Project Automation", err.Error())
		return
	}

	mapProjectAutomationToModel(ctx, automation, &state)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *projectAutomationResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state projectAutomationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !requireClient(r.client, &resp.Diagnostics) {
		return
	}

	configJSON, err := buildConfigJSON(&plan)
	if err != nil {
		resp.Diagnostics.AddError("Invalid Config", err.Error())
		return
	}

	name := plan.Name.ValueString()
	updateReq := openapi.PatchProjectAutomation{
		Name:        nullable.NewNullableWithValue(name),
		Description: tfStringToNullable(plan.Description),
	}
	// PATCH replaces the whole config. Leave it out when the managed config is
	// unchanged, so updates such as renames keep remote values of keys the
	// configuration omits.
	if stateConfig, err := buildConfigJSON(&state); err == nil && jsonEquivalent(configJSON, stateConfig) {
		configJSON = nil
	}
	body, err := client.JSONBody(updateReq, map[string]json.RawMessage{"config": configJSON})
	if err != nil {
		resp.Diagnostics.AddError("Error Updating Project Automation", err.Error())
		return
	}

	tflog.Debug(ctx, "Updating project automation", map[string]any{
		"id":   state.ID.ValueString(),
		"name": name,
	})

	updateResp, err := client.Write(r.client.API.PatchProjectAutomationIdWithBodyWithResponse(ctx, state.ID.ValueString(), client.JSONContentType, body))
	var automation *projectAutomation
	if err == nil {
		automation, err = client.WrittenRaw(updateResp.JSON200, updateResp.Body)
	}
	if err != nil {
		resp.Diagnostics.AddError("Error Updating Project Automation", err.Error())
		return
	}

	mapProjectAutomationToModel(ctx, automation, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *projectAutomationResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state projectAutomationModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !requireClient(r.client, &resp.Diagnostics) {
		return
	}

	tflog.Debug(ctx, "Deleting project automation", map[string]any{
		"id": state.ID.ValueString(),
	})

	_, err := client.Write(r.client.API.DeleteProjectAutomationIdWithResponse(ctx, state.ID.ValueString()))
	if err != nil && !client.IsNotFoundError(err) {
		resp.Diagnostics.AddError("Error Deleting Project Automation", err.Error())
	}
}

func (r *projectAutomationResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// ---------------------------------------------------------------------------
// Mapping: API response → Terraform model
// ---------------------------------------------------------------------------

// projectAutomation keeps config as raw JSON, which the resource parses into
// its own model and builds from plan values.
type projectAutomation = client.Raw[openapi.ProjectAutomation]

func getProjectAutomation(ctx context.Context, c *client.Client, id string) (*projectAutomation, error) {
	resp, err := c.API.GetProjectAutomationIdWithResponse(ctx, id)
	if err != nil {
		return nil, err
	}
	return client.DecodeRaw(resp.JSON200, resp.Body)
}

func mapProjectAutomationToModel(ctx context.Context, raw *projectAutomation, model *projectAutomationModel) {
	a := raw.Value
	model.ID = types.StringValue(a.Id.String())
	model.ProjectID = types.StringValue(a.ProjectId.String())
	model.Name = types.StringValue(a.Name)
	model.Description = nullableStringToTF(a.Description)
	model.UserID = nullableUUIDToTF(a.UserId)
	model.Created = nullableTimeToTF(a.Created, model.Created)

	if config := raw.Fields["config"]; len(config) > 0 {
		// Errors here are logged but don't block — state will be partially
		// populated and a subsequent plan will detect drift.
		if err := parseConfigToModel(config, model); err != nil {
			tflog.Warn(ctx, "failed to parse project_automation config", map[string]any{"error": err.Error()})
		}
	}
}
