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

const backfillProjectID = "00000000-0000-0000-0000-000000000002"

type scoreBackfillAPI struct {
	t                         *testing.T
	object                    map[string]json.RawMessage
	id                        string
	creates                   int
	calls                     []string
	resets                    []map[string]string
	createStatus, resetStatus int
	readStatus                int
	existing                  bool
}

func (a *scoreBackfillAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.calls = append(a.calls, r.Method+" "+r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/brainstore/automation/reset-cursors":
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			a.t.Error(err)
		}
		a.resets = append(a.resets, body)
		if a.resetStatus != 0 {
			w.WriteHeader(a.resetStatus)
			fmt.Fprint(w, `{"error":"reset rejected"}`)
			return
		}
		fmt.Fprintf(w, `{"success":true,"automation_id":%q}`, a.id)
		return
	case r.Method == http.MethodPost && r.URL.Path == "/v1/project_score",
		r.Method == http.MethodPatch && r.URL.Path == "/v1/project_score/"+a.id:
		if r.Method == http.MethodPost && a.createStatus != 0 {
			w.WriteHeader(a.createStatus)
			fmt.Fprint(w, `{"error":"create rejected"}`)
			return
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			a.t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, ok := body["start_xact_id"]; ok {
			a.t.Error("creation-only cursor leaked into score payload")
		}
		if r.Method == http.MethodPost {
			a.creates++
			a.id = fmt.Sprintf("00000000-0000-0000-0000-%012d", a.creates)
			a.object = make(map[string]json.RawMessage)
			if a.existing {
				w.Header().Set("x-bt-found-existing", "true")
			}
		}
		for key, value := range body {
			a.object[key] = value
		}
		a.object["id"] = json.RawMessage(`"` + a.id + `"`)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/project_score/"+a.id:
		if a.readStatus != 0 {
			w.WriteHeader(a.readStatus)
			fmt.Fprint(w, `{"error":"read rejected"}`)
			return
		}
		if a.object == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
	case r.Method == http.MethodDelete && r.URL.Path == "/v1/project_score/"+a.id:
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

func backfillModel(cursor types.String, scoreType, config string) projectScoreModel {
	return projectScoreModel{
		ProjectID: types.StringValue(backfillProjectID), Name: types.StringValue("historical score"),
		ScoreType: types.StringValue(scoreType), ConfigJSON: types.StringValue(config), StartXactID: cursor,
	}
}

func backfillState(t *testing.T, s schema.Schema, model projectScoreModel) tfsdk.State {
	t.Helper()
	state := tfsdk.State{Schema: s}
	if diags := state.Set(context.Background(), &model); diags.HasError() {
		t.Fatal(diags)
	}
	return state
}

func backfillResource(t *testing.T, api *scoreBackfillAPI) (*projectScoreResource, schema.Schema) {
	t.Helper()
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	c, err := client.NewClient(server.URL, "fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	r := &projectScoreResource{client: c}
	var s resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &s)
	return r, s.Schema
}

func assertBackfillState(t *testing.T, state tfsdk.State, id string, cursor types.String) projectScoreModel {
	t.Helper()
	var model projectScoreModel
	if diags := state.Get(context.Background(), &model); diags.HasError() {
		t.Fatal(diags)
	}
	if model.ID.ValueString() != id || !model.StartXactID.Equal(cursor) {
		t.Fatalf("lost score identity or creation cursor: %+v", model)
	}
	return model
}

func TestProjectScoreBackfillLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, scoreType, config string
		cursor                  types.String
	}{
		{"active without cursor", "online", `{"online":{"status":"active"}}`, types.StringNull()},
		{"paused without cursor", "online", `{"online":{"status":"paused"}}`, types.StringNull()},
		{"manual without cursor", "slider", `{}`, types.StringNull()},
		{"zero", "online", `{"online":{"status":"active"}}`, types.StringValue("0")},
		{"exact large integer", "online", `{"online":{"status":"active"}}`, types.StringValue("9007199254740993")},
		{"maximum", "online", `{"online":{"status":"active"}}`, types.StringValue("18446744073709551615")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			api := &scoreBackfillAPI{t: t}
			r, s := backfillResource(t, api)
			model := backfillModel(tc.cursor, tc.scoreType, tc.config)
			create := resource.CreateResponse{State: tfsdk.State{Schema: s}}
			r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: backfillState(t, s, model).Raw}}, &create)
			if create.Diagnostics.HasError() {
				t.Fatal(create.Diagnostics)
			}
			wantCalls := []string{"POST /v1/project_score"}
			wantResets := 0
			if !tc.cursor.IsNull() {
				wantResets = 1
				wantCalls = append(wantCalls, "POST /brainstore/automation/reset-cursors")
				if len(api.resets) != 1 || api.resets[0]["automation_id"] != api.id || api.resets[0]["object_id"] != "project_logs:"+backfillProjectID || api.resets[0]["start_xact_id"] != tc.cursor.ValueString() {
					t.Fatalf("incorrect cursor payload: %v", api.resets)
				}
			}
			wantCalls = append(wantCalls, "GET /v1/project_score/"+api.id)
			if strings.Join(api.calls, ",") != strings.Join(wantCalls, ",") {
				t.Fatalf("calls = %v, want %v", api.calls, wantCalls)
			}
			assertBackfillState(t, create.State, api.id, tc.cursor)
			read := resource.ReadResponse{State: create.State}
			r.Read(ctx, resource.ReadRequest{State: create.State}, &read)
			if read.Diagnostics.HasError() {
				t.Fatal(read.Diagnostics)
			}
			model = assertBackfillState(t, read.State, api.id, tc.cursor)
			model.Name = types.StringValue("updated score")
			if tc.scoreType == "online" {
				model.ConfigJSON = types.StringValue(`{"online":{"status":"paused"}}`)
			}
			update := resource.UpdateResponse{State: read.State}
			r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: tfsdk.Plan{Schema: s, Raw: backfillState(t, s, model).Raw}}, &update)
			if update.Diagnostics.HasError() {
				t.Fatal(update.Diagnostics)
			}
			assertBackfillState(t, update.State, api.id, tc.cursor)
			imported := resource.ImportStateResponse{State: backfillState(t, s, projectScoreModel{})}
			r.ImportState(ctx, resource.ImportStateRequest{ID: api.id}, &imported)
			if imported.Diagnostics.HasError() {
				t.Fatal(imported.Diagnostics)
			}
			importRead := resource.ReadResponse{State: imported.State}
			r.Read(ctx, resource.ReadRequest{State: imported.State}, &importRead)
			if importRead.Diagnostics.HasError() {
				t.Fatal(importRead.Diagnostics)
			}
			assertBackfillState(t, importRead.State, api.id, types.StringNull())
			if len(api.resets) != wantResets {
				t.Fatalf("refresh/update/import reset cursor: %v", api.resets)
			}
		})
	}
}

func TestProjectScoreBackfillFailures(t *testing.T) {
	for _, tc := range []struct {
		name                string
		create, reset, read int
		existing, tracked   bool
	}{
		{name: "create rejected", create: 400},
		{name: "duplicate", existing: true},
		{name: "reset rejected", reset: 400, tracked: true},
		{name: "reset unsupported", reset: 404, tracked: true},
		{name: "reset uncertain", reset: 500, tracked: true},
		{name: "read after reset", read: 403, tracked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &scoreBackfillAPI{t: t, createStatus: tc.create, resetStatus: tc.reset, readStatus: tc.read, existing: tc.existing}
			r, s := backfillResource(t, api)
			model := backfillModel(types.StringValue("0"), "online", `{"online":{"status":"active"}}`)
			resp := resource.CreateResponse{State: tfsdk.State{Schema: s}}
			r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: backfillState(t, s, model).Raw}}, &resp)
			if !resp.Diagnostics.HasError() {
				t.Fatal("failed creation reported success")
			}
			if !tc.tracked {
				if len(api.resets) != 0 || !resp.State.Raw.IsNull() {
					t.Fatalf("unsuccessful create adopted or reset score: state=%s resets=%v", resp.State.Raw, api.resets)
				}
				return
			}
			assertBackfillState(t, resp.State, api.id, model.StartXactID)
			if len(api.resets) != 1 {
				t.Fatalf("reset retried or skipped: %v", api.resets)
			}
			var details string
			for _, d := range resp.Diagnostics {
				details += strings.ToLower(d.Detail())
			}
			if (!strings.Contains(details, "cost") && !strings.Contains(details, "paid")) || !strings.Contains(details, "inspect") {
				t.Fatalf("partial failure omitted scoring cost/recovery guidance: %s", details)
			}
			for _, call := range api.calls {
				if strings.HasPrefix(call, "DELETE ") {
					t.Fatal("partial creation was automatically deleted")
				}
			}
		})
	}
}

func TestProjectScoreBackfillNumericValidation(t *testing.T) {
	ctx := context.Background()
	var s resource.SchemaResponse
	(&projectScoreResource{}).Schema(ctx, resource.SchemaRequest{}, &s)
	attr := s.Schema.Attributes["start_xact_id"].(schema.StringAttribute)
	for _, tc := range []struct {
		value types.String
		valid bool
	}{
		{types.StringNull(), true}, {types.StringUnknown(), true},
		{types.StringValue("0"), true}, {types.StringValue("9007199254740993"), true},
		{types.StringValue("18446744073709551615"), true},
		{types.StringValue(""), false}, {types.StringValue("-1"), false},
		{types.StringValue("+1"), false}, {types.StringValue("1.5"), false},
		{types.StringValue("1e3"), false}, {types.StringValue(" 1"), false},
		{types.StringValue("1 "), false}, {types.StringValue("abc"), false},
		{types.StringValue("18446744073709551616"), false},
	} {
		t.Run(tc.value.String(), func(t *testing.T) {
			var resp validator.StringResponse
			for _, v := range attr.Validators {
				v.ValidateString(ctx, validator.StringRequest{Path: path.Root("start_xact_id"), ConfigValue: tc.value}, &resp)
			}
			if resp.Diagnostics.HasError() == tc.valid {
				t.Fatalf("valid=%t diagnostics=%v", tc.valid, resp.Diagnostics)
			}
		})
	}
}

func TestProjectScoreBackfillPrerequisites(t *testing.T) {
	for _, tc := range []struct {
		name, scoreType string
		config          types.String
	}{
		{"manual", "slider", types.StringValue(`{"online":{"status":"active"}}`)},
		{"paused", "online", types.StringValue(`{"online":{"status":"paused"}}`)},
		{"missing status", "online", types.StringValue(`{"online":{}}`)},
		{"missing online", "online", types.StringValue(`{}`)},
		{"null config", "online", types.StringNull()},
		{"JSON null", "online", types.StringValue(`null`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			api := &scoreBackfillAPI{t: t}
			r, s := backfillResource(t, api)
			model := backfillModel(types.StringValue("0"), tc.scoreType, "")
			model.ConfigJSON = tc.config
			plan := tfsdk.Plan{Schema: s, Raw: backfillState(t, s, model).Raw}
			modifier := any(r).(resource.ResourceWithModifyPlan)
			planned := resource.ModifyPlanResponse{Plan: plan}
			modifier.ModifyPlan(ctx, resource.ModifyPlanRequest{Plan: plan, State: tfsdk.State{Schema: s}, Config: tfsdk.Config{Schema: s, Raw: plan.Raw}}, &planned)
			if !planned.Diagnostics.HasError() {
				t.Fatal("planning accepted invalid backfill prerequisites")
			}
			created := resource.CreateResponse{State: tfsdk.State{Schema: s}}
			r.Create(ctx, resource.CreateRequest{Plan: plan}, &created)
			if !created.Diagnostics.HasError() || len(api.calls) != 0 {
				t.Fatalf("invalid create reached API: calls=%v diagnostics=%v", api.calls, created.Diagnostics)
			}
		})
	}
}

func TestProjectScoreBackfillReplacementPrerequisites(t *testing.T) {
	ctx := context.Background()
	r := &projectScoreResource{}
	var s resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &s)
	for _, field := range []string{"unchanged", "start_xact_id", "project_id", "score_type"} {
		t.Run(field, func(t *testing.T) {
			old := backfillModel(types.StringValue("0"), "online", `{"online":{"status":"active"}}`)
			old.ID = types.StringValue("00000000-0000-0000-0000-000000000001")
			next := old
			next.ConfigJSON = types.StringValue(`{"online":{"status":"paused"}}`)
			switch field {
			case "start_xact_id":
				next.StartXactID = types.StringValue("1")
			case "project_id":
				next.ProjectID = types.StringValue("00000000-0000-0000-0000-000000000003")
			case "score_type":
				next.ScoreType = types.StringValue("slider")
			}
			plan := tfsdk.Plan{Schema: s.Schema, Raw: backfillState(t, s.Schema, next).Raw}
			resp := resource.ModifyPlanResponse{Plan: plan}
			any(r).(resource.ResourceWithModifyPlan).ModifyPlan(ctx, resource.ModifyPlanRequest{
				Plan: plan, State: backfillState(t, s.Schema, old), Config: tfsdk.Config{Schema: s.Schema, Raw: plan.Raw},
			}, &resp)
			if resp.Diagnostics.HasError() != (field != "unchanged") {
				t.Fatalf("replacement prerequisites: field=%s diagnostics=%v", field, resp.Diagnostics)
			}
		})
	}
}

func TestProjectScoreBackfillUnknownPlan(t *testing.T) {
	ctx := context.Background()
	r := &projectScoreResource{}
	var s resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &s)
	for _, field := range []string{"start_xact_id", "score_type", "config_json"} {
		t.Run(field, func(t *testing.T) {
			model := backfillModel(types.StringValue("0"), "online", `{"online":{"status":"active"}}`)
			switch field {
			case "start_xact_id":
				model.StartXactID = types.StringUnknown()
			case "score_type":
				model.ScoreType = types.StringUnknown()
			case "config_json":
				model.ConfigJSON = types.StringUnknown()
			}
			plan := tfsdk.Plan{Schema: s.Schema, Raw: backfillState(t, s.Schema, model).Raw}
			resp := resource.ModifyPlanResponse{Plan: plan}
			any(r).(resource.ResourceWithModifyPlan).ModifyPlan(ctx, resource.ModifyPlanRequest{
				Plan: plan, State: tfsdk.State{Schema: s.Schema}, Config: tfsdk.Config{Schema: s.Schema, Raw: plan.Raw},
			}, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("unknown input was not deferred: %v", resp.Diagnostics)
			}
		})
	}
}

func TestProjectScoreBackfillTerraformPlan(t *testing.T) {
	api := &scoreBackfillAPI{t: t}
	server := httptest.NewServer(api)
	defer server.Close()
	config := func(cursor, status string) string {
		return fmt.Sprintf(`
provider "braintrust" {
  api_key = "fixture"
  api_url = %q
}
resource "braintrust_project_score" "backfill" {
  project_id = %q
  name = "historical score"
  score_type = "online"
  config_json = jsonencode({online = {status = %q}})
  %s
}
`, server.URL, backfillProjectID, status, cursor)
	}
	const address = "braintrust_project_score.backfill"
	replace := resourcetest.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
		plancheck.ExpectResourceAction(address, plancheck.ResourceActionDestroyBeforeCreate),
	}}
	resourcetest.UnitTest(t, resourcetest.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resourcetest.TestStep{
			{Config: config("", "paused"), Check: resourcetest.TestCheckResourceAttr(address, "id", "00000000-0000-0000-0000-000000000001")},
			{Config: config("start_xact_id = null", "paused"), ConfigPlanChecks: resourcetest.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction(address, plancheck.ResourceActionNoop),
			}}},
			{Config: config(`start_xact_id = "0"`, "active"), ConfigPlanChecks: replace, Check: resourcetest.TestCheckResourceAttr(address, "id", "00000000-0000-0000-0000-000000000002")},
			{Config: config(`start_xact_id = "0"`, "paused"), ConfigPlanChecks: resourcetest.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction(address, plancheck.ResourceActionUpdate),
			}}, Check: resourcetest.ComposeTestCheckFunc(
				resourcetest.TestCheckResourceAttr(address, "id", "00000000-0000-0000-0000-000000000002"),
				resourcetest.TestCheckResourceAttr(address, "start_xact_id", "0"),
			)},
			{ResourceName: address, ImportState: true, ImportStateVerify: true, ImportStateVerifyIgnore: []string{"start_xact_id"}},
			{Config: config(`start_xact_id = "9007199254740993"`, "active"), ConfigPlanChecks: replace, Check: resourcetest.TestCheckResourceAttr(address, "id", "00000000-0000-0000-0000-000000000003")},
			{Config: config("", "paused"), ConfigPlanChecks: replace, Check: resourcetest.ComposeTestCheckFunc(
				resourcetest.TestCheckResourceAttr(address, "id", "00000000-0000-0000-0000-000000000004"),
				resourcetest.TestCheckNoResourceAttr(address, "start_xact_id"),
			)},
		},
	})
	if len(api.resets) != 2 || api.resets[0]["start_xact_id"] != "0" || api.resets[1]["start_xact_id"] != "9007199254740993" {
		t.Fatalf("reset did not match explicit backfill creations: %v", api.resets)
	}
}
