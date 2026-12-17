package provider

import (
	"context"
	"encoding/json"

	"github.com/braintrustdata/braintrust-sdk-go/openapi"
	"github.com/braintrustdata/terraform-provider-braintrust/internal/client"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/oapi-codegen/nullable"
)

var (
	_ resource.Resource                 = &envVarResource{}
	_ resource.ResourceWithConfigure    = &envVarResource{}
	_ resource.ResourceWithImportState  = &envVarResource{}
	_ resource.ResourceWithUpgradeState = &envVarResource{}
)

// NewEnvVarResource returns a new env var resource.
func NewEnvVarResource() resource.Resource {
	return &envVarResource{}
}

type envVarResource struct {
	client *client.Client
}

func (r *envVarResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_env_var"
}

func (r *envVarResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version:     1,
		Description: "Manages a Braintrust environment variable.",
		MarkdownDescription: "Manages a Braintrust environment variable. Environment variables can be scoped " +
			"to an organization, project, or function. Values are encrypted at rest.\n\n" +
			"This resource also manages **project-level AI provider credentials**. To configure a " +
			"project-scoped AI provider key (visible in the Braintrust UI under Project Settings > " +
			"\"Project AI providers\"), set `secret_type` to the provider name (e.g. `\"openai\"`, " +
			"`\"anthropic\"`). The API will automatically categorize it as an AI provider.\n\n" +
			"For **organization-level** AI provider credentials (visible under Organization > " +
			"\"AI providers\"), use `braintrust_ai_secret` instead.\n\n" +
			"`value` is write-only and is never stored in the " +
			"resource's plan or state. Pass it through a variable with both `ephemeral = true` and " +
			"`sensitive = true` to keep the input out of saved plans as well. `value_version` must " +
			"be a non-ephemeral positive integer and is stored in state.\n\n" +
			"A configured value requires `value_version`. Change the version to write a new value; " +
			"changing only the value does nothing. To explicitly clear the remote value on update, " +
			"change the version and set `value = null` or omit `value`. Metadata-only updates and " +
			"removing the version leave the remote value untouched. External value changes cannot be detected.\n\n" +
			"After import, omit both fields to manage metadata without rotation. Configuring a version " +
			"then writes or clears the value. Upgrading older state discards its stored value and starts " +
			"with no version, without changing the remote value. Historical state snapshots and backups " +
			"may still contain plaintext and must be protected.\n\n" +
			"Creating an environment variable whose name and scope already exist in Braintrust **overwrites** it. " +
			"Import existing variables before managing them.",
		Attributes: map[string]schema.Attribute{
			"id": computedStringAttribute("Unique identifier for the environment variable (UUID)."),
			"object_type": schema.StringAttribute{
				Required:    true,
				Description: "The type of the object the environment variable is scoped for. " + oneOfDescription("organization", "project", "function"),
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
				Validators: []validator.String{
					stringvalidator.OneOf("organization", "project", "function"),
				},
			},
			"object_id": schema.StringAttribute{
				Required:    true,
				Description: "The ID of the object the environment variable is scoped for.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"name": schema.StringAttribute{
				Required:    true,
				Description: "The name of the environment variable.",
				Validators: []validator.String{
					stringvalidator.LengthAtLeast(1),
				},
			},
			"value": schema.StringAttribute{
				Optional:    true,
				Sensitive:   true,
				WriteOnly:   true,
				Description: "Write-only environment variable value. Requires value_version when non-null. Use an ephemeral, sensitive input variable; changing this value alone does not update it.",
				Validators: []validator.String{
					stringvalidator.AlsoRequires(path.MatchRoot("value_version")),
				},
			},
			"value_version": schema.Int64Attribute{
				Optional:    true,
				Description: "Non-sensitive, non-ephemeral positive version stored in state. Change it to write value, or to explicitly clear the remote value on update when value is null or omitted. Omitting this version leaves the remote value untouched on update.",
				Validators:  []validator.Int64{int64validator.AtLeast(1)},
			},
			"metadata":    secretMetadataAttribute("value"),
			"created":     computedStringAttribute("Date of environment variable creation."),
			"used":        computedStringAttribute("Date the environment variable was last used."),
			"secret_type": optionalComputedStringAttribute("The AI provider name (e.g. \"openai\", \"anthropic\"). When set, the env var appears under \"Project AI providers\" in the Braintrust UI."),
			"secret_category": schema.StringAttribute{
				Computed:    true,
				Description: "The category of the secret: env_var for regular environment variables, ai_provider for AI provider API keys.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
		},
	}
}

func (r *envVarResource) UpgradeState(context.Context) map[int64]resource.StateUpgrader {
	return map[int64]resource.StateUpgrader{0: envVarWriteOnly.stateUpgrader()}
}

func (r *envVarResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = clientFromProviderData(req.ProviderData, &resp.Diagnostics)
}

func (r *envVarResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan envVarModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	var config envVarModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	envVarWriteOnly.validate(config.Value, plan.ValueVersion, &resp.Diagnostics)
	if config.Value.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("value"), "Missing Environment Variable Value",
			"value must be configured when creating an environment variable. Import an existing variable to manage it without supplying a value.")
	}
	if resp.Diagnostics.HasError() {
		return
	}
	metadata, err := functionJSONObject(plan.Metadata, "metadata")
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("metadata"), "Invalid Metadata", err.Error())
		return
	}
	if !requireClient(r.client, &resp.Diagnostics) {
		return
	}

	// Use PUT (replace) so that if an env var with this name already exists
	// in the same scope, we update it rather than silently returning the old one.
	objectID, err := parseUUID(plan.ObjectID, "object_id")
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("object_id"), "Invalid Object ID", err.Error())
		return
	}
	replaceReq := openapi.PutEnvVarJSONRequestBody{
		ObjectType: openapi.PutEnvVarJSONBodyObjectType(plan.ObjectType.ValueString()),
		ObjectId:   objectID,
		Name:       plan.Name.ValueString(),
		Value:      config.Value.ValueString(),
		SecretType: tfStringToNullable(plan.SecretType),
	}
	planned := plan.Metadata
	body, err := client.JSONBody(replaceReq, map[string]json.RawMessage{"metadata": metadata})
	if err != nil {
		resp.Diagnostics.AddError("Error Creating Braintrust Env Var", err.Error())
		return
	}

	tflog.Debug(ctx, "Creating env var", map[string]any{
		"object_type": replaceReq.ObjectType,
		"object_id":   plan.ObjectID.ValueString(),
		"name":        replaceReq.Name,
	})

	replaceResp, err := client.Write(r.client.API.PutEnvVarWithBodyWithResponse(ctx, client.JSONContentType, body))
	var created *rawEnvVar
	if err == nil {
		created, err = client.WrittenRaw(replaceResp.JSON200, replaceResp.Body)
	}
	if err != nil {
		resp.Diagnostics.AddError(
			"Error Creating Braintrust Env Var",
			"Could not create env var, unexpected error: "+err.Error(),
		)
		return
	}

	// Re-read to get full state.
	fetched, err := getEnvVar(ctx, r.client, created.Value.Id.String())
	if err != nil {
		mapEnvVarToModel(created, &plan)
		resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
		resp.Diagnostics.AddError(
			"Error Reading Braintrust Env Var After Create",
			"Env var was created (ID: "+created.Value.Id.String()+") but could not be read: "+err.Error(),
		)
		return
	}

	mapEnvVarToModel(fetched, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
	checkSecretMetadataApplied(planned, plan.Metadata, &resp.Diagnostics)
}

func (r *envVarResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state envVarModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !requireClient(r.client, &resp.Diagnostics) {
		return
	}

	fetched, err := getEnvVar(ctx, r.client, state.ID.ValueString())
	if err != nil {
		if client.IsNotFoundError(err) {
			tflog.Warn(ctx, "Env var not found, removing from state", map[string]any{
				"id": state.ID.ValueString(),
			})
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError(
			"Error Reading Braintrust Env Var",
			"Could not read env var ID "+state.ID.ValueString()+": "+err.Error(),
		)
		return
	}

	mapEnvVarToModel(fetched, &state)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *envVarResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan envVarModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var state envVarModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	var config envVarModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	envVarWriteOnly.validate(config.Value, plan.ValueVersion, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	metadata, changed, err := secretMetadataPatch(plan.Metadata, state.Metadata)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("metadata"), "Invalid Metadata", err.Error())
		return
	}
	if !requireClient(r.client, &resp.Diagnostics) {
		return
	}

	// Metadata updates do not resend the write-only value.
	updateReq := openapi.PatchEnvVarIdJSONRequestBody{
		Name:       plan.Name.ValueString(),
		SecretType: patchString(plan.SecretType, state.SecretType),
	}
	if envVarWriteOnly.versionChanged(plan.ValueVersion, state.ValueVersion) {
		if config.Value.IsNull() {
			updateReq.Value = nullable.NewNullNullable[string]()
		} else {
			updateReq.Value = tfStringToNullable(config.Value)
		}
	}
	raw := map[string]json.RawMessage{}
	if changed {
		raw["metadata"] = metadata
	}
	planned := plan.Metadata
	body, err := client.JSONBody(updateReq, raw)
	if err != nil {
		resp.Diagnostics.AddError("Error Updating Braintrust Env Var", err.Error())
		return
	}

	tflog.Debug(ctx, "Updating env var", map[string]any{"id": state.ID.ValueString()})

	updateResp, err := client.Write(r.client.API.PatchEnvVarIdWithBodyWithResponse(ctx, state.ID.ValueString(), client.JSONContentType, body))
	var updated *rawEnvVar
	if err == nil {
		updated, err = client.WrittenRaw(updateResp.JSON200, updateResp.Body)
	}
	if err != nil {
		resp.Diagnostics.AddError(
			"Error Updating Braintrust Env Var",
			"Could not update env var ID "+state.ID.ValueString()+": "+err.Error(),
		)
		return
	}

	mapEnvVarToModel(updated, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
	checkSecretMetadataApplied(planned, plan.Metadata, &resp.Diagnostics)
}

func (r *envVarResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state envVarModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !requireClient(r.client, &resp.Diagnostics) {
		return
	}

	_, err := client.Write(r.client.API.DeleteEnvVarIdWithResponse(ctx, state.ID.ValueString()))
	if err != nil {
		if client.IsNotFoundError(err) {
			return
		}
		resp.Diagnostics.AddError(
			"Error Deleting Braintrust Env Var",
			"Could not delete env var ID "+state.ID.ValueString()+": "+err.Error(),
		)
	}
}

func (r *envVarResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}
