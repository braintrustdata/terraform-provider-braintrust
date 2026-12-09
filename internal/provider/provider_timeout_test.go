package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braintrustdata/braintrust-sdk-go/openapi"
	"github.com/braintrustdata/terraform-provider-braintrust/internal/client"
	frameworkprovider "github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func configureTimeoutTestProvider(ctx context.Context, url string, timeout any) frameworkprovider.ConfigureResponse {
	p := New("test")()
	var schemaResponse frameworkprovider.SchemaResponse
	p.Schema(ctx, frameworkprovider.SchemaRequest{}, &schemaResponse)
	var resp frameworkprovider.ConfigureResponse
	p.Configure(ctx, frameworkprovider.ConfigureRequest{
		TerraformVersion: "crossTF000",
		Config: tfsdk.Config{
			Schema: schemaResponse.Schema,
			Raw: tftypes.NewValue(schemaResponse.Schema.Type().TerraformType(ctx), map[string]tftypes.Value{
				"api_key":      tftypes.NewValue(tftypes.String, "fixture-owner"),
				"api_url":      tftypes.NewValue(tftypes.String, url),
				"http_timeout": tftypes.NewValue(tftypes.String, timeout),
			}),
		},
	}, &resp)
	return resp
}

func TestProviderConfigureHTTPTimeout(t *testing.T) {
	for _, tc := range []struct {
		name        string
		config      any
		env         string
		wantInvalid bool
		stall       bool
	}{
		{name: "default"},
		{name: "longer timeout", config: "2m"},
		{name: "environment", env: "20ms", stall: true},
		{name: "configuration", config: "20ms", stall: true},
		{name: "configuration overrides environment", config: "20ms", env: "2m", stall: true},
		{name: "configuration overrides invalid environment", config: "20ms", env: "invalid", stall: true},
		{name: "unknown uses environment", config: tftypes.UnknownValue, env: "20ms", stall: true},
		{name: "invalid environment", env: "invalid", wantInvalid: true},
		{name: "invalid configuration overrides valid environment", config: "invalid", env: "2m", wantInvalid: true},
		{name: "empty configuration", config: "", env: "2m", wantInvalid: true},
		{name: "unit required", config: "30", wantInvalid: true},
		{name: "zero", config: "0s", wantInvalid: true},
		{name: "negative", config: "-1s", wantInvalid: true},
		{name: "overflow", config: "999999999999999999999h", wantInvalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(client.EnvHTTPTimeout, tc.env)
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				requests.Add(1)
				_, _ = io.Copy(io.Discard, req.Body)
				if tc.stall {
					<-req.Context().Done()
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"00000000-0000-0000-0000-000000000001","name":"fixture","key":"fixture-key"}`))
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			configured := configureTimeoutTestProvider(ctx, server.URL, tc.config)
			if tc.wantInvalid {
				if len(configured.Diagnostics) != 1 || !configured.Diagnostics.HasError() || configured.Diagnostics[0].Summary() != "Invalid HTTP Timeout" {
					t.Fatalf("expected invalid timeout diagnostic, got %v", configured.Diagnostics)
				}
				if configured.ResourceData != nil || configured.DataSourceData != nil || configured.EphemeralResourceData != nil || requests.Load() != 0 {
					t.Fatal("invalid timeout configured a client or contacted the API")
				}
				return
			}
			if configured.Diagnostics.HasError() {
				t.Fatal(configured.Diagnostics)
			}
			c := configured.ResourceData.(*client.Client)
			resp, err := client.Write(c.API.PostServiceTokenWithResponse(ctx, openapi.PostServiceTokenJSONRequestBody{
				Name: "fixture", ServiceAccountId: ephemeralTestAccount,
			}))
			if tc.stall {
				var timeoutError net.Error
				if !client.IsUncertainWriteError(err) || !errors.As(err, &timeoutError) || !timeoutError.Timeout() || ctx.Err() != nil {
					t.Fatalf("expected configured HTTP timeout with an uncertain write, got %v (context: %v)", err, ctx.Err())
				}
			} else if err != nil || resp.JSON200 == nil || resp.JSON200.Key != "fixture-key" {
				t.Fatalf("expected successful token creation, got response=%v error=%v", resp, err)
			}
			if requests.Load() != 1 {
				t.Fatalf("token creation must not be retried; got %d requests", requests.Load())
			}
		})
	}
}

func TestProviderTimeoutParallelServiceTokenCreates(t *testing.T) {
	t.Setenv(client.EnvHTTPTimeout, "")
	const count = 6
	var posts atomic.Int64
	allStarted := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"objects":[]}`))
			return
		}
		var body openapi.PostServiceTokenJSONRequestBody
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		id := posts.Add(1)
		if id == count {
			close(allStarted)
		}
		select {
		case <-allStarted:
		case <-req.Context().Done():
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":"00000000-0000-0000-0000-%012d","name":%q,"key":%q,"service_account_id":%q}`,
			id, body.Name, "key-"+body.Name, body.ServiceAccountId)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	configured := configureTimeoutTestProvider(ctx, server.URL, "2m")
	if configured.Diagnostics.HasError() {
		t.Fatal(configured.Diagnostics)
	}

	responses := make(chan resource.CreateResponse, count)
	for i := range count {
		r := &serviceTokenResource{}
		var configureResponse resource.ConfigureResponse
		r.Configure(ctx, resource.ConfigureRequest{ProviderData: configured.ResourceData}, &configureResponse)
		if configureResponse.Diagnostics.HasError() {
			t.Fatal(configureResponse.Diagnostics)
		}
		var schemaResponse resource.SchemaResponse
		r.Schema(ctx, resource.SchemaRequest{}, &schemaResponse)
		state := tfsdk.State{Schema: schemaResponse.Schema}
		if diags := state.Set(ctx, serviceTokenModel{
			ID: types.StringUnknown(), Key: types.StringUnknown(),
			Name: types.StringValue(fmt.Sprintf("fixture-%d", i)), ServiceAccountID: types.StringValue(ephemeralTestAccount),
		}); diags.HasError() {
			t.Fatal(diags)
		}
		go func() {
			resp := resource.CreateResponse{State: state}
			r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan(state)}, &resp)
			responses <- resp
		}()
	}
	ids := make(map[string]bool)
	names := make(map[string]bool)
	for range count {
		resp := <-responses
		if resp.Diagnostics.HasError() {
			t.Error(resp.Diagnostics)
			continue
		}
		var model serviceTokenModel
		if diags := resp.State.Get(ctx, &model); diags.HasError() {
			t.Error(diags)
			continue
		}
		id, name := model.ID.ValueString(), model.Name.ValueString()
		if id == "" || ids[id] || names[name] || model.Key.ValueString() != "key-"+name || model.ServiceAccountID.ValueString() != ephemeralTestAccount {
			t.Error("parallel create lost or mixed up token identity or key")
		}
		ids[id], names[name] = true, true
	}
	if posts.Load() != count || len(ids) != count {
		t.Fatalf("expected six distinct tokens without retries; posts=%d tokens=%d", posts.Load(), len(ids))
	}
}
