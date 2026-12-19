package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/braintrustdata/terraform-provider-braintrust/internal/client"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	resourcetest "github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

const (
	topicConfig            = `{"event_type":"topic","facet_functions":[],"sampling_rate":1,"topic_map_functions":[]}`
	topicExperimentsConfig = `{"event_type":"topic","facet_functions":[],"sampling_rate":1,"topic_map_functions":[],"data_scope":{"type":"project_experiments"}}`
	topicExperimentConfig  = `{"event_type":"topic","facet_functions":[],"sampling_rate":1,"topic_map_functions":[],"data_scope":{"type":"experiment","experiment_id":"e"}}`
	patternsConfig         = `{"event_type":"windowed","product_origin":"patterns","window_seconds":3600,"patterns":{"classification":{"daily_target_usd":5}}}`
	patternsOffConfig      = `{"event_type":"windowed","product_origin":"patterns","window_seconds":3600,"patterns":{}}`
	windowedAlertConfig    = `{"event_type":"windowed","window_seconds":3600}`
	logsAlertConfig        = `{"event_type":"logs","btql_filter":"true","interval_seconds":60,"action":{"type":"webhook","url":"https://example.com"}}`
	retentionConfig        = `{"event_type":"retention","object_type":"project_logs","retention_days":30}`
)

func TestAutomationBackfillFor(t *testing.T) {
	logs, experiments := "project_logs:"+exportProjectID, "project_experiments:"+exportProjectID
	for _, tc := range []struct {
		name, config string
		want         automationBackfill
		wantErr      string
	}{
		{name: "export", config: `{"event_type":"btql_export"}`, want: automationBackfill{objectID: logs}},
		{name: "topic default scope", config: topicConfig, want: automationBackfill{objectID: logs, seedObjectCursor: true}},
		{name: "topic logs scope", config: `{"event_type":"topic","data_scope":{"type":"project_logs"}}`, want: automationBackfill{objectID: logs, seedObjectCursor: true}},
		{name: "topic experiments scope", config: topicExperimentsConfig, want: automationBackfill{objectID: experiments, seedObjectCursor: true}},
		{name: "topic single experiment", config: topicExperimentConfig, wantErr: `data_scope.type = "experiment"`},
		{name: "patterns", config: patternsConfig, want: automationBackfill{objectID: logs}},
		{name: "patterns without classification", config: patternsOffConfig, wantErr: "classification"},
		{name: "patterns with zero budget", config: `{"event_type":"windowed","product_origin":"patterns","patterns":{"classification":{"daily_target_usd":0}}}`, wantErr: "classification"},
		{name: "windowed alert", config: windowedAlertConfig, wantErr: "windowed automations look back"},
		{name: "digest", config: `{"event_type":"windowed","product_origin":"digest"}`, wantErr: "windowed automations look back"},
		{name: "logs alert", config: logsAlertConfig, wantErr: `not event_type "logs"`},
		{name: "retention", config: retentionConfig, wantErr: `not event_type "retention"`},
		{name: "environment update", config: `{"event_type":"environment_update"}`, wantErr: "supported only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := automationBackfillFor(exportProjectID, []byte(tc.config))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want it to mention %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func configJSONAutomationPlan(cursor types.String, config string) projectAutomationModel {
	return projectAutomationModel{
		ProjectID: types.StringValue(exportProjectID), Name: types.StringValue("automation"),
		ConfigJSON: types.StringValue(config), StartXactID: cursor,
	}
}

func automationTestResource(t *testing.T, api *exportAutomationAPI) (*projectAutomationResource, resource.SchemaResponse) {
	t.Helper()
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	c, err := client.NewClient(server.URL, "fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	r := &projectAutomationResource{client: c}
	var s resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &s)
	return r, s
}

func TestProjectAutomationBackfillLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		objectID     string
		seed         bool
	}{
		{name: "topic", config: topicConfig, objectID: "project_logs:" + exportProjectID, seed: true},
		{name: "topic experiments", config: topicExperimentsConfig, objectID: "project_experiments:" + exportProjectID, seed: true},
		{name: "patterns", config: patternsConfig, objectID: "project_logs:" + exportProjectID},
	} {
		for _, cursor := range []types.String{types.StringNull(), types.StringValue("0"), types.StringValue("9007199254740993")} {
			t.Run(tc.name+"/"+cursor.String(), func(t *testing.T) {
				ctx := context.Background()
				api := &exportAutomationAPI{t: t}
				r, s := automationTestResource(t, api)
				plan := configJSONAutomationPlan(cursor, tc.config)
				create := resource.CreateResponse{State: tfsdk.State{Schema: s.Schema}}
				r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: s.Schema, Raw: automationState(t, s.Schema, plan).Raw}}, &create)
				if create.Diagnostics.HasError() {
					t.Fatal(create.Diagnostics)
				}

				wantCalls := []string{"POST /v1/project_automation"}
				wantUpserts, wantResets := 0, 0
				if !cursor.IsNull() {
					wantResets = 1
					if tc.seed {
						wantUpserts = 1
						wantCalls = append(wantCalls, "POST /brainstore/automation/upsert-object-cursor")
					}
					wantCalls = append(wantCalls, "POST /brainstore/automation/reset-cursors")
				}
				wantCalls = append(wantCalls, "GET /v1/project_automation/"+exportAutomationID)
				if strings.Join(api.calls, ",") != strings.Join(wantCalls, ",") {
					t.Fatalf("calls = %v, want %v", api.calls, wantCalls)
				}
				if wantUpserts == 1 && (api.upserts[0]["automation_id"] != exportAutomationID || api.upserts[0]["object_id"] != tc.objectID) {
					t.Fatalf("unexpected object cursor seed: %v", api.upserts)
				}
				if wantResets == 1 && (api.resets[0]["automation_id"] != exportAutomationID || api.resets[0]["object_id"] != tc.objectID ||
					api.resets[0]["start_xact_id"] != cursor.ValueString()) {
					t.Fatalf("unexpected cursor reset: %v", api.resets)
				}

				assertCursor := func(state tfsdk.State, want types.String) projectAutomationModel {
					t.Helper()
					var model projectAutomationModel
					if diags := state.Get(ctx, &model); diags.HasError() {
						t.Fatal(diags)
					}
					if model.ID.ValueString() != exportAutomationID || model.ConfigJSON.IsNull() || !model.StartXactID.Equal(want) {
						t.Fatalf("state lost the automation ID, config, or starting cursor: %+v", model)
					}
					return model
				}
				assertCursor(create.State, cursor)
				read := resource.ReadResponse{State: create.State}
				r.Read(ctx, resource.ReadRequest{State: create.State}, &read)
				updated := assertCursor(read.State, cursor)
				updated.Name = types.StringValue("renamed")
				update := resource.UpdateResponse{State: read.State}
				r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: tfsdk.Plan{Schema: s.Schema, Raw: automationState(t, s.Schema, updated).Raw}}, &update)
				if update.Diagnostics.HasError() {
					t.Fatal(update.Diagnostics)
				}
				assertCursor(update.State, cursor)
				imported := resource.ImportStateResponse{State: automationState(t, s.Schema, projectAutomationModel{})}
				r.ImportState(ctx, resource.ImportStateRequest{ID: exportAutomationID}, &imported)
				importRead := resource.ReadResponse{State: imported.State}
				r.Read(ctx, resource.ReadRequest{State: imported.State}, &importRead)
				assertCursor(importRead.State, types.StringNull())
				if len(api.upserts) != wantUpserts || len(api.resets) != wantResets {
					t.Fatalf("refresh, update, or import touched cursors: upserts=%v resets=%v", api.upserts, api.resets)
				}
			})
		}
	}
}

func TestProjectAutomationBackfillFailures(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		config                  string
		upsert, reset           int
		wantUpserts, wantResets int
	}{
		{name: "topic seed rejected", config: topicConfig, upsert: 400, wantUpserts: 1},
		{name: "topic seed uncertain", config: topicConfig, upsert: 500, wantUpserts: 1},
		{name: "topic reset rejected", config: topicConfig, reset: 400, wantUpserts: 1, wantResets: 1},
		{name: "patterns reset uncertain", config: patternsConfig, reset: 500, wantResets: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			api := &exportAutomationAPI{t: t, upsertStatus: tc.upsert, resetStatus: tc.reset}
			r, s := automationTestResource(t, api)
			plan := configJSONAutomationPlan(types.StringValue("0"), tc.config)
			resp := resource.CreateResponse{State: tfsdk.State{Schema: s.Schema}}
			r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: s.Schema, Raw: automationState(t, s.Schema, plan).Raw}}, &resp)
			if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics[0].Detail(), "inspect its progress") {
				t.Fatalf("want a failure with recovery guidance, got %v", resp.Diagnostics)
			}
			if len(api.upserts) != tc.wantUpserts || len(api.resets) != tc.wantResets {
				t.Fatalf("upserts=%d resets=%d, want %d and %d", len(api.upserts), len(api.resets), tc.wantUpserts, tc.wantResets)
			}
			var state projectAutomationModel
			if diags := resp.State.Get(ctx, &state); diags.HasError() {
				t.Fatal(diags)
			}
			if state.ID.ValueString() != exportAutomationID || state.StartXactID.ValueString() != "0" {
				t.Fatalf("failed initialization lost its state: %+v", state)
			}
		})
	}
}

// Unsupported configs must fail before anything is created.
func TestProjectAutomationBackfillRejectedBeforeCreate(t *testing.T) {
	for _, config := range []string{logsAlertConfig, retentionConfig, windowedAlertConfig, patternsOffConfig, topicExperimentConfig} {
		t.Run(config, func(t *testing.T) {
			ctx := context.Background()
			api := &exportAutomationAPI{t: t}
			r, s := automationTestResource(t, api)
			plan := configJSONAutomationPlan(types.StringValue("0"), config)
			raw := automationState(t, s.Schema, plan).Raw

			modify := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Schema: s.Schema, Raw: raw}}
			noState := tfsdk.State{Schema: s.Schema, Raw: tftypes.NewValue(s.Schema.Type().TerraformType(ctx), nil)}
			r.ModifyPlan(ctx, resource.ModifyPlanRequest{Plan: tfsdk.Plan{Schema: s.Schema, Raw: raw}, State: noState}, &modify)
			if !modify.Diagnostics.HasError() {
				t.Fatal("plan accepted an unsupported backfill")
			}

			create := resource.CreateResponse{State: tfsdk.State{Schema: s.Schema}}
			r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: s.Schema, Raw: raw}}, &create)
			if !create.Diagnostics.HasError() || len(api.calls) != 0 {
				t.Fatalf("unsupported backfill reached the API: calls=%v diags=%v", api.calls, create.Diagnostics)
			}
		})
	}
}

func TestProjectAutomationBackfillTerraformPlan(t *testing.T) {
	api := &exportAutomationAPI{t: t}
	server := httptest.NewServer(api)
	defer server.Close()
	config := func(automationConfig, cursor string) string {
		return fmt.Sprintf(`
provider "braintrust" {
  api_key = "fixture"
  api_url = %q
}
resource "braintrust_project_automation" "topics" {
  project_id  = %q
  name        = "topics"
  config_json = %q
  %s
}
`, server.URL, exportProjectID, automationConfig, cursor)
	}
	const address = "braintrust_project_automation.topics"
	pausedTopic := strings.Replace(topicConfig, `"sampling_rate":1`, `"sampling_rate":1,"status":"paused"`, 1)
	resourcetest.UnitTest(t, resourcetest.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resourcetest.TestStep{
			{Config: config(logsAlertConfig, `start_xact_id = "0"`), PlanOnly: true, ExpectError: regexp.MustCompile(`Invalid Automation Backfill`)},
			{Config: config(topicConfig, `start_xact_id = "0"`), Check: resourcetest.TestCheckResourceAttr(address, "start_xact_id", "0")},
			// Ordinary updates neither replace nor re-validate the automation.
			{Config: config(pausedTopic, `start_xact_id = "0"`), ConfigPlanChecks: resourcetest.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(address, plancheck.ResourceActionUpdate)},
			}},
			{ResourceName: address, ImportState: true, ImportStateVerify: true, ImportStateVerifyIgnore: []string{"start_xact_id"}},
			// Replacing into an unsupported config is caught at plan time.
			{Config: config(topicExperimentConfig, `start_xact_id = "1"`), PlanOnly: true, ExpectError: regexp.MustCompile(`does not support topic automations`)},
			{Config: config(pausedTopic, ""), ConfigPlanChecks: resourcetest.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(address, plancheck.ResourceActionDestroyBeforeCreate)},
			}, Check: resourcetest.TestCheckNoResourceAttr(address, "start_xact_id")},
		},
	})
	if len(api.upserts) != 1 || len(api.resets) != 1 || api.resets[0]["start_xact_id"] != "0" {
		t.Fatalf("cursor initialization did not match explicit creations: upserts=%v resets=%v", api.upserts, api.resets)
	}
}

// Config computed during apply must still plan, with or without a backfill;
// Create validates the backfill once the config is known.
func TestProjectAutomationBackfillComputedConfigPlans(t *testing.T) {
	for _, cursor := range []string{"", `start_xact_id = "0"`} {
		t.Run(cursor, func(t *testing.T) {
			resourcetest.UnitTest(t, resourcetest.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resourcetest.TestStep{{
					Config: fmt.Sprintf(`
provider "braintrust" {
  api_key = "fixture"
  api_url = "http://127.0.0.1:1"
}
resource "terraform_data" "export" {
  input = {
    export_type      = "log_spans"
    export_path      = "s3://test-bucket/export"
    format           = "jsonl"
    interval_seconds = 3600
    aws_iam_credentials = {
      role_arn    = "arn:aws:iam::000000000000:role/export"
      external_id = "fixture"
    }
  }
}
resource "braintrust_project_automation" "export" {
  project_id    = %q
  name          = "export"
  export_config = terraform_data.export.output
  %s
}
`, exportProjectID, cursor),
					PlanOnly:           true,
					ExpectNonEmptyPlan: true,
				}},
			})
		})
	}
}

// Braintrust fills in topic defaults the user left out. Applying must not
// report an inconsistent result, and refreshes must not show drift, while a
// real change to a configured key still does.
func TestProjectAutomationConfigJSONServerDefaults(t *testing.T) {
	api := &exportAutomationAPI{t: t, configDefaults: map[string]json.RawMessage{
		"rerun_seconds": json.RawMessage(`86400`), "backfill_time_range": json.RawMessage(`"259200s"`),
	}}
	server := httptest.NewServer(api)
	defer server.Close()
	config := func(name string, samplingRate float64) string {
		return fmt.Sprintf(`
provider "braintrust" {
  api_key = "fixture"
  api_url = %q
}
resource "braintrust_project_automation" "topics" {
  project_id  = %q
  name        = %q
  config_json = jsonencode({
    event_type          = "topic"
    sampling_rate       = %v
    facet_functions     = []
    topic_map_functions = []
  })
}
`, server.URL, exportProjectID, name, samplingRate)
	}
	storedConfig := func() map[string]json.RawMessage {
		var stored map[string]json.RawMessage
		if err := json.Unmarshal(api.object["config"], &stored); err != nil {
			t.Fatal(err)
		}
		return stored
	}
	editStored := func(key, value string) {
		stored := storedConfig()
		stored[key] = json.RawMessage(value)
		api.object["config"], _ = json.Marshal(stored)
	}
	expectUpdate := resourcetest.ConfigPlanChecks{
		PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("braintrust_project_automation.topics", plancheck.ResourceActionUpdate)},
	}
	resourcetest.UnitTest(t, resourcetest.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resourcetest.TestStep{
			// Server defaults neither break apply nor show as drift.
			{Config: config("topics", 0.25)},
			// A remote edit to an omitted key is not drift, and a rename keeps it.
			{
				PreConfig:        func() { editStored("rerun_seconds", "3600") },
				Config:           config("renamed", 0.25),
				ConfigPlanChecks: expectUpdate,
				Check: func(*terraform.State) error {
					if got := string(storedConfig()["rerun_seconds"]); got != "3600" {
						return fmt.Errorf("rename reset an omitted key: rerun_seconds = %s", got)
					}
					if len(api.patchedConfig) != 1 || api.patchedConfig[0] {
						return fmt.Errorf("rename sent config: %v", api.patchedConfig)
					}
					return nil
				},
			},
			// A remote change to a configured key is drift and is restored.
			{
				PreConfig:        func() { editStored("sampling_rate", "0.5") },
				Config:           config("renamed", 0.25),
				ConfigPlanChecks: expectUpdate,
				Check: func(*terraform.State) error {
					if got := string(storedConfig()["sampling_rate"]); got != "0.25" {
						return fmt.Errorf("drift was not restored: sampling_rate = %s", got)
					}
					if len(api.patchedConfig) != 2 || !api.patchedConfig[1] {
						return fmt.Errorf("config change did not send config: %v", api.patchedConfig)
					}
					return nil
				},
			},
		},
	})
}
