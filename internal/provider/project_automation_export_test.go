package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braintrustdata/terraform-provider-braintrust/internal/client"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	resourcetest "github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

const (
	exportAutomationID = "00000000-0000-0000-0000-000000000001"
	exportProjectID    = "00000000-0000-0000-0000-000000000002"
)

type exportAutomationAPI struct {
	t                         *testing.T
	object                    map[string]json.RawMessage
	calls                     []string
	resets, upserts           []map[string]string
	createStatus, resetStatus int
	upsertStatus              int
	// configDefaults are added to stored configs that omit them, as Braintrust
	// does for topic automations.
	configDefaults map[string]json.RawMessage
	// patchedConfig records, per PATCH, whether it sent config.
	patchedConfig []bool
	readStatus    int
	existing      bool
}

func (a *exportAutomationAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.calls = append(a.calls, r.Method+" "+r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/project_automation",
		r.Method == http.MethodPatch && r.URL.Path == "/v1/project_automation/"+exportAutomationID:
		if r.Method == http.MethodPost && a.createStatus != 0 {
			w.WriteHeader(a.createStatus)
			fmt.Fprint(w, `{"error":"creation rejected"}`)
			return
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			a.t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, hasConfig := body["config"]
		if r.Method == http.MethodPatch {
			a.patchedConfig = append(a.patchedConfig, hasConfig)
		}
		if !hasConfig {
			if r.Method == http.MethodPost {
				a.t.Error("creation omitted config")
			}
			// PATCH keeps the stored config.
			for key, value := range body {
				a.object[key] = value
			}
			break
		}
		var config map[string]json.RawMessage
		if err := json.Unmarshal(body["config"], &config); err != nil {
			a.t.Error(err)
		}
		if _, ok := config["start_xact_id"]; ok {
			a.t.Error("creation-only cursor leaked into automation config")
		}
		if len(a.configDefaults) > 0 {
			for key, value := range a.configDefaults {
				if _, ok := config[key]; !ok {
					config[key] = value
				}
			}
			withDefaults, err := json.Marshal(config)
			if err != nil {
				a.t.Error(err)
			}
			body["config"] = withDefaults
		}
		if a.object == nil {
			a.object = make(map[string]json.RawMessage)
		}
		for key, value := range body {
			a.object[key] = value
		}
		a.object["id"] = json.RawMessage(`"` + exportAutomationID + `"`)
		if a.existing {
			w.Header().Set("x-bt-found-existing", "true")
		}
	case r.Method == http.MethodGet && r.URL.Path == "/v1/project_automation/"+exportAutomationID:
		if a.readStatus != 0 {
			w.WriteHeader(a.readStatus)
			fmt.Fprint(w, `{"error":"read rejected"}`)
			return
		}
		if a.object == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
	case r.Method == http.MethodPost && r.URL.Path == "/brainstore/automation/reset-cursors":
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			a.t.Error(err)
		}
		a.resets = append(a.resets, body)
		if a.resetStatus != 0 {
			w.WriteHeader(a.resetStatus)
			fmt.Fprint(w, `{"error":"cursor initialization rejected"}`)
			return
		}
		fmt.Fprintf(w, `{"success":true,"automation_id":%q}`, exportAutomationID)
		return
	case r.Method == http.MethodPost && r.URL.Path == "/brainstore/automation/upsert-object-cursor":
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			a.t.Error(err)
		}
		a.upserts = append(a.upserts, body)
		if a.upsertStatus != 0 {
			w.WriteHeader(a.upsertStatus)
			fmt.Fprint(w, `{"error":"object cursor rejected"}`)
			return
		}
		fmt.Fprintf(w, `{"success":true,"automation_id":%q}`, exportAutomationID)
		return
	case r.Method == http.MethodDelete && r.URL.Path == "/v1/project_automation/"+exportAutomationID:
		a.object = nil
		w.WriteHeader(http.StatusNoContent)
		return
	default:
		a.t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if err := json.NewEncoder(w).Encode(a.object); err != nil {
		a.t.Error(err)
	}
}

func exportAutomationPlan(cursor types.String, exportType string) projectAutomationModel {
	config := &exportConfigModel{
		ExportType: types.StringValue(exportType), ExportPath: types.StringValue("s3://test-bucket/export"),
		Format: types.StringValue("jsonl"), IntervalSeconds: types.Int64Value(3600),
		AWSIAMCredentials: &awsIAMCredentialsModel{
			RoleARN: types.StringValue("arn:aws:iam::000000000000:role/export"), ExternalID: types.StringValue("fixture"),
		},
	}
	if exportType == "btql_query" {
		config.BtqlQuery = types.StringValue("select: * from: project_logs('" + exportProjectID + "')")
	}
	return projectAutomationModel{
		ProjectID: types.StringValue(exportProjectID), Name: types.StringValue("export"), ExportConfig: config, StartXactID: cursor,
	}
}

func automationState(t *testing.T, s schema.Schema, model projectAutomationModel) tfsdk.State {
	t.Helper()
	state := tfsdk.State{Schema: s}
	if diags := state.Set(context.Background(), &model); diags.HasError() {
		t.Fatal(diags)
	}
	return state
}

func TestProjectAutomationExportCursorLifecycle(t *testing.T) {
	for _, exportType := range []string{"log_spans", "log_traces", "btql_query"} {
		for _, cursor := range []types.String{types.StringNull(), types.StringValue("0"), types.StringValue("9007199254740993")} {
			t.Run(exportType+"/"+cursor.String(), func(t *testing.T) {
				ctx := context.Background()
				api := &exportAutomationAPI{t: t}
				server := httptest.NewServer(api)
				defer server.Close()
				c, err := client.NewClient(server.URL, "fixture", "")
				if err != nil {
					t.Fatal(err)
				}
				r := &projectAutomationResource{client: c}
				var s resource.SchemaResponse
				r.Schema(ctx, resource.SchemaRequest{}, &s)
				plan := exportAutomationPlan(cursor, exportType)
				create := resource.CreateResponse{State: tfsdk.State{Schema: s.Schema}}
				r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: s.Schema, Raw: automationState(t, s.Schema, plan).Raw}}, &create)
				if create.Diagnostics.HasError() {
					t.Fatal(create.Diagnostics)
				}
				wantCalls := []string{"POST /v1/project_automation"}
				if !cursor.IsNull() {
					wantCalls = append(wantCalls, "POST /brainstore/automation/reset-cursors")
					if len(api.resets) != 1 || api.resets[0]["automation_id"] != exportAutomationID || api.resets[0]["object_id"] != "project_logs:"+exportProjectID || api.resets[0]["start_xact_id"] != cursor.ValueString() {
						t.Fatalf("unexpected cursor initialization: %v", api.resets)
					}
				}
				wantCalls = append(wantCalls, "GET /v1/project_automation/"+exportAutomationID)
				if strings.Join(api.calls, ",") != strings.Join(wantCalls, ",") {
					t.Fatalf("calls = %v, want %v", api.calls, wantCalls)
				}
				assertCursor := func(state tfsdk.State, want types.String) projectAutomationModel {
					t.Helper()
					var model projectAutomationModel
					if diags := state.Get(ctx, &model); diags.HasError() {
						t.Fatal(diags)
					}
					if model.ID.ValueString() != exportAutomationID || model.ExportConfig == nil || !model.StartXactID.Equal(want) {
						t.Fatalf("state lost the automation ID or starting cursor: %+v", model)
					}
					return model
				}
				assertCursor(create.State, cursor)
				read := resource.ReadResponse{State: create.State}
				r.Read(ctx, resource.ReadRequest{State: create.State}, &read)
				if read.Diagnostics.HasError() {
					t.Fatal(read.Diagnostics)
				}
				updated := assertCursor(read.State, cursor)
				updated.Name = types.StringValue("updated export")
				updated.ExportConfig.IntervalSeconds = types.Int64Value(7200)
				update := resource.UpdateResponse{State: read.State}
				r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: tfsdk.Plan{Schema: s.Schema, Raw: automationState(t, s.Schema, updated).Raw}}, &update)
				if update.Diagnostics.HasError() {
					t.Fatal(update.Diagnostics)
				}
				assertCursor(update.State, cursor)
				imported := resource.ImportStateResponse{State: automationState(t, s.Schema, projectAutomationModel{})}
				r.ImportState(ctx, resource.ImportStateRequest{ID: exportAutomationID}, &imported)
				if imported.Diagnostics.HasError() {
					t.Fatal(imported.Diagnostics)
				}
				importRead := resource.ReadResponse{State: imported.State}
				r.Read(ctx, resource.ReadRequest{State: imported.State}, &importRead)
				if importRead.Diagnostics.HasError() {
					t.Fatal(importRead.Diagnostics)
				}
				assertCursor(importRead.State, types.StringNull())
				wantResets := 1
				if cursor.IsNull() {
					wantResets = 0
				}
				if len(api.resets) != wantResets {
					t.Fatalf("refresh, update, or import reset the cursor: %v", api.resets)
				}
			})
		}
	}
}

func TestProjectAutomationExportCursorFailure(t *testing.T) {
	for _, tc := range []struct {
		name                string
		create, reset, read int
		existing, tracked   bool
		wantResets          int
	}{
		{name: "create rejected", create: 400},
		{name: "existing object", existing: true},
		{name: "reset rejected", reset: 400, tracked: true, wantResets: 1},
		{name: "unsupported data plane", reset: 404, tracked: true, wantResets: 1},
		{name: "uncertain reset", reset: 500, tracked: true, wantResets: 1},
		{name: "read after reset failed", read: 403, tracked: true, wantResets: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			api := &exportAutomationAPI{t: t, createStatus: tc.create, resetStatus: tc.reset, readStatus: tc.read, existing: tc.existing}
			server := httptest.NewServer(api)
			defer server.Close()
			c, err := client.NewClient(server.URL, "fixture", "")
			if err != nil {
				t.Fatal(err)
			}
			r := &projectAutomationResource{client: c}
			var s resource.SchemaResponse
			r.Schema(ctx, resource.SchemaRequest{}, &s)
			plan := exportAutomationPlan(types.StringValue("0"), "log_spans")
			resp := resource.CreateResponse{State: tfsdk.State{Schema: s.Schema}}
			r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: s.Schema, Raw: automationState(t, s.Schema, plan).Raw}}, &resp)
			if !resp.Diagnostics.HasError() {
				t.Fatal("creation falsely succeeded")
			}
			if len(api.resets) != tc.wantResets {
				t.Fatalf("reset count = %d, want %d", len(api.resets), tc.wantResets)
			}
			if !tc.tracked {
				if !resp.State.Raw.IsNull() {
					t.Fatalf("unsuccessful creation adopted a resource: %s", resp.State.Raw)
				}
				return
			}
			var state projectAutomationModel
			if diags := resp.State.Get(ctx, &state); diags.HasError() {
				t.Fatal(diags)
			}
			if state.ID.ValueString() != exportAutomationID || state.StartXactID.ValueString() != "0" {
				t.Fatalf("failed initialization lost its state: %+v", state)
			}
			if tc.reset != 0 && !strings.Contains(resp.Diagnostics[0].Detail(), "inspect its progress") {
				t.Fatal("initialization failure omitted recovery guidance")
			}
			var deleted resource.DeleteResponse
			r.Delete(ctx, resource.DeleteRequest{State: resp.State}, &deleted)
			if deleted.Diagnostics.HasError() || api.object != nil {
				t.Fatalf("failed creation cannot be cleaned up: %v", deleted.Diagnostics)
			}
		})
	}
}

func TestProjectAutomationExportCursorValidation(t *testing.T) {
	ctx := context.Background()
	var s resource.SchemaResponse
	(&projectAutomationResource{}).Schema(ctx, resource.SchemaRequest{}, &s)
	attr := s.Schema.Attributes["start_xact_id"].(schema.StringAttribute)
	for _, tc := range []struct {
		value types.String
		valid bool
	}{
		{types.StringNull(), true}, {types.StringUnknown(), true},
		{types.StringValue("0"), true}, {types.StringValue("9007199254740993"), true},
		{types.StringValue("18446744073709551615"), true},
		{types.StringValue(""), false}, {types.StringValue("-1"), false},
		{types.StringValue("1.5"), false}, {types.StringValue("1e3"), false},
		{types.StringValue(" 1"), false}, {types.StringValue("abc"), false},
		{types.StringValue("18446744073709551616"), false},
	} {
		t.Run(tc.value.String(), func(t *testing.T) {
			var resp validator.StringResponse
			for _, v := range attr.Validators {
				v.ValidateString(ctx, validator.StringRequest{Path: path.Root("start_xact_id"), ConfigValue: tc.value}, &resp)
			}
			if resp.Diagnostics.HasError() == tc.valid {
				t.Fatalf("valid = %t, diagnostics: %v", tc.valid, resp.Diagnostics)
			}
		})
	}
}

func TestProjectAutomationExportCursorTerraformPlan(t *testing.T) {
	api := &exportAutomationAPI{t: t}
	server := httptest.NewServer(api)
	defer server.Close()
	config := func(cursor string, interval int) string {
		return fmt.Sprintf(`
provider "braintrust" {
  api_key = "fixture"
  api_url = %q
}
resource "braintrust_project_automation" "export" {
  project_id = %q
  name = "export"
  %s
  export_config = {
    export_type = "log_spans"
    export_path = "s3://test-bucket/export"
    format = "jsonl"
    interval_seconds = %d
    aws_iam_credentials = {
      role_arn = "arn:aws:iam::000000000000:role/export"
      external_id = "fixture"
    }
  }
}
`, server.URL, exportProjectID, cursor, interval)
	}
	const address = "braintrust_project_automation.export"
	resourcetest.UnitTest(t, resourcetest.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resourcetest.TestStep{
			{Config: config(`start_xact_id = "0"`, 3600), Check: resourcetest.TestCheckResourceAttr(address, "start_xact_id", "0")},
			{Config: config(`start_xact_id = "0"`, 7200), ConfigPlanChecks: resourcetest.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(address, plancheck.ResourceActionUpdate)},
			}},
			{ResourceName: address, ImportState: true, ImportStateVerify: true, ImportStateVerifyIgnore: []string{"start_xact_id"}},
			{Config: config(`start_xact_id = "9007199254740993"`, 7200), ConfigPlanChecks: resourcetest.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(address, plancheck.ResourceActionDestroyBeforeCreate)},
			}, Check: resourcetest.TestCheckResourceAttr(address, "start_xact_id", "9007199254740993")},
			{Config: config("", 7200), ConfigPlanChecks: resourcetest.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(address, plancheck.ResourceActionDestroyBeforeCreate)},
			}, Check: resourcetest.TestCheckNoResourceAttr(address, "start_xact_id")},
			{Config: config(`start_xact_id = "0"`, 7200), ConfigPlanChecks: resourcetest.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(address, plancheck.ResourceActionDestroyBeforeCreate)},
			}},
		},
	})
	if len(api.resets) != 3 || api.resets[0]["start_xact_id"] != "0" || api.resets[1]["start_xact_id"] != "9007199254740993" || api.resets[2]["start_xact_id"] != "0" {
		t.Fatalf("cursor initialization did not match explicit creations: %v", api.resets)
	}
}
