package provider

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestJSONStateNumberPrecision(t *testing.T) {
	for _, tc := range []struct {
		name, configured, remote string
		equal                    bool
	}{
		{"normalized number", `{"n":[1.0,1e3]}`, `{"n":[1,1000]}`, true},
		// The API stores numbers as float64; its rounding is not drift.
		{"large integer rounded by API", `{"n":9007199254740993}`, `{"n":9007199254740992}`, true},
		{"long decimal rounded by API", `{"n":0.1234567890123456789}`, `{"n":0.12345678901234568}`, true},
		{"number drift", `{"n":1}`, `{"n":2}`, false},
		{"nested drift", `{"n":[{"keep":true,"remove":null}]}`, `{"n":[{"keep":true}]}`, false},
		{"out of range spelling", `{"n":1e999999999}`, `{"n":1E999999999}`, false},
		{"trailing data", `{"n":1} junk`, `{"n":1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existing := types.StringValue(tc.configured)
			got := jsonState(json.RawMessage(tc.remote), existing)
			if got.Equal(existing) != tc.equal {
				t.Fatalf("state = %s, existing = %s, want equal %v", got, existing, tc.equal)
			}
			if scoreJSONEqual(existing, types.StringValue(tc.remote)) != tc.equal {
				t.Fatal("update equality disagrees with state mapping")
			}
			if !tc.equal && got.ValueString() != tc.remote {
				t.Fatalf("remote value not recorded: %s", got)
			}
		})
	}
}

func TestJSONRawToTFStringCanonical(t *testing.T) {
	const remote = `{"b":{"z":1,"a":9007199254740993},"a":0.1234567890123456789}`
	const want = `{"a":0.1234567890123456789,"b":{"a":9007199254740993,"z":1}}`
	if got := jsonRawToTFString(json.RawMessage(remote)); got.ValueString() != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestJSONValuesEqualHugeExponentIsFast(t *testing.T) {
	start := time.Now()
	a, _ := decodeJSONValue([]byte("1e999999999"))
	b, _ := decodeJSONValue([]byte("10e999999998"))
	if jsonValuesEqual(a, b) {
		t.Fatal("out-of-range numbers with different spellings compared equal")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("comparison took %s", elapsed)
	}
}

func TestJSONSubsetState(t *testing.T) {
	const existing = `{"event_type":"topic","facet_functions":[{"type":"function","id":"f"}],"sampling_rate":0.25}`
	for _, tc := range []struct {
		name, remote string
		keep         bool
	}{
		{name: "identical", remote: existing, keep: true},
		{name: "reordered", remote: `{"sampling_rate":0.25,"facet_functions":[{"id":"f","type":"function"}],"event_type":"topic"}`, keep: true},
		{name: "top-level defaults", remote: `{"event_type":"topic","facet_functions":[{"type":"function","id":"f"}],"sampling_rate":0.25,"rerun_seconds":86400,"backfill_time_range":"259200s"}`, keep: true},
		{name: "defaults inside array element", remote: `{"event_type":"topic","facet_functions":[{"type":"function","id":"f","version":"1"}],"sampling_rate":0.25}`, keep: true},
		{name: "equivalent number", remote: `{"event_type":"topic","facet_functions":[{"type":"function","id":"f"}],"sampling_rate":2.5e-1}`, keep: true},
		{name: "changed value", remote: `{"event_type":"topic","facet_functions":[{"type":"function","id":"f"}],"sampling_rate":0.5}`},
		{name: "missing key", remote: `{"event_type":"topic","facet_functions":[{"type":"function","id":"f"}]}`},
		{name: "extra array element", remote: `{"event_type":"topic","facet_functions":[{"type":"function","id":"f"},{"type":"function","id":"g"}],"sampling_rate":0.25}`},
		{name: "changed type", remote: `{"event_type":"topic","facet_functions":{},"sampling_rate":0.25}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := jsonSubsetState(json.RawMessage(tc.remote), types.StringValue(existing))
			if kept := got.ValueString() == existing; kept != tc.keep {
				t.Fatalf("kept = %t, want %t (got %s)", kept, tc.keep, got)
			}
			if !tc.keep && got.Equal(types.StringValue(existing)) {
				t.Fatal("drift was hidden")
			}
		})
	}
	if got := jsonSubsetState(json.RawMessage(`{"a":1}`), types.StringNull()); got.ValueString() != `{"a":1}` {
		t.Fatalf("import must store the remote value, got %s", got)
	}
}
