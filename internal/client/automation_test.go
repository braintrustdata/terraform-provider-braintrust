package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResetAutomationCursorsRequest(t *testing.T) {
	for _, prefix := range []string{"", "/proxy/api", "/proxy/api/"} {
		for _, cursor := range []string{"0", "18446744073709551615"} {
			t.Run(prefix+"/"+cursor, func(t *testing.T) {
				var requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					wantPath := strings.TrimSuffix(prefix, "/") + "/brainstore/automation/reset-cursors"
					if r.Method != http.MethodPost || r.URL.Path != wantPath || r.URL.RawQuery != "" {
						t.Errorf("request = %s %s, want POST %s", r.Method, r.URL, wantPath)
					}
					for header, want := range map[string]string{
						"Authorization": "Bearer fixture",
						"User-Agent":    "terraform-test",
						"Content-Type":  "application/json",
						"Accept":        "application/json",
					} {
						if got := r.Header.Get(header); got != want {
							t.Errorf("%s = %q, want %q", header, got, want)
						}
					}
					var payload map[string]string
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Errorf("decoding request: %v", err)
					}
					want := map[string]string{
						"automation_id": "automation-id",
						"object_id":     "project_logs:project-id",
						"start_xact_id": cursor,
					}
					if !reflect.DeepEqual(payload, want) {
						t.Errorf("payload = %#v, want %#v", payload, want)
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"success":true,"automation_id":"automation-id"}`)
				}))
				defer server.Close()
				c, err := NewClient(server.URL+prefix, "fixture", "terraform-test")
				if err != nil {
					t.Fatal(err)
				}
				if err := c.ResetAutomationCursors(context.Background(), "automation-id", "project_logs:project-id", cursor); err != nil {
					t.Fatal(err)
				}
				if got := requests.Load(); got != 1 {
					t.Fatalf("requests = %d, want 1", got)
				}
			})
		}
	}
}

func TestResetAutomationCursorsInvalidSuccessIsUncertain(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "empty", body: ""},
		{name: "missing success", body: `{"automation_id":"automation-id"}`},
		{name: "false success", body: `{"success":false}`},
		{name: "null", body: `null`},
		{name: "null success", body: `{"success":null}`},
		{name: "wrong success type", body: `{"success":"true"}`},
		{name: "malformed", body: `{"success":true`},
		{name: "legacy HTML", body: `<html>Not found</html>`},
		{name: "trailing JSON", body: `{"success":true} {}`},
		{name: "trailing garbage", body: `{"success":true} invalid`},
		{name: "no content", status: http.StatusNoContent},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if test.status != 0 {
					w.WriteHeader(test.status)
				}
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			c, err := NewClient(server.URL, "fixture", "")
			if err != nil {
				t.Fatal(err)
			}
			err = c.ResetAutomationCursors(context.Background(), "automation-id", "project_logs:project-id", "0")
			if !IsUncertainWriteError(err) || requests.Load() != 1 {
				t.Fatalf("want one uncertain write; got requests=%d error=%v", requests.Load(), err)
			}
		})
	}
}

func TestResetAutomationCursorsHTTPFailures(t *testing.T) {
	for _, status := range []int{
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusMethodNotAllowed,
		http.StatusUnprocessableEntity,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		http.StatusNotImplemented,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":"reset rejected"}`)
			}))
			defer server.Close()
			c, err := NewClient(server.URL, "fixture", "")
			if err != nil {
				t.Fatal(err)
			}
			err = c.ResetAutomationCursors(context.Background(), "automation-id", "project_logs:project-id", "0")
			if err == nil || requests.Load() != 1 {
				t.Fatalf("want one failed write; got requests=%d error=%v", requests.Load(), err)
			}
			wantUncertain := status == http.StatusInternalServerError ||
				status == http.StatusBadGateway ||
				status == http.StatusServiceUnavailable ||
				status == http.StatusGatewayTimeout
			if IsUncertainWriteError(err) != wantUncertain {
				t.Errorf("uncertain = %t for HTTP %d, want %t", IsUncertainWriteError(err), status, wantUncertain)
			}
			if status == http.StatusNotFound {
				var notFound *NotFoundError
				if !errors.As(err, &notFound) {
					t.Fatalf("want NotFoundError for unsupported endpoint; got %v", err)
				}
			} else {
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != status || !strings.Contains(apiErr.Message, "reset rejected") {
					t.Fatalf("want APIError preserving HTTP %d and body; got %v", status, err)
				}
			}
		})
	}
}

func TestResetAutomationCursorsDroppedResponseIsUncertain(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack response: %v", err)
			return
		}
		_ = conn.Close()
	}))
	defer server.Close()
	c, err := NewClient(server.URL, "fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	err = c.ResetAutomationCursors(context.Background(), "automation-id", "project_logs:project-id", "0")
	if !IsUncertainWriteError(err) || requests.Load() != 1 {
		t.Fatalf("want one uncertain write; got requests=%d error=%v", requests.Load(), err)
	}
}

func TestResetAutomationCursorsResponseTimeoutIsUncertain(t *testing.T) {
	var requests atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	c, err := NewClient(server.URL, "fixture", "", WithTimeout(200*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	err = c.ResetAutomationCursors(context.Background(), "automation-id", "project_logs:project-id", "0")
	if !IsUncertainWriteError(err) || !errors.Is(err, context.DeadlineExceeded) || requests.Load() != 1 {
		t.Fatalf("want one uncertain timed-out write; got requests=%d error=%v", requests.Load(), err)
	}
}

func TestResetAutomationCursorsCancellation(t *testing.T) {
	for _, alreadyCanceled := range []bool{false, true} {
		name := "in flight"
		if alreadyCanceled {
			name = "before request"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				cancel()
				<-r.Context().Done()
			}))
			defer server.Close()
			c, err := NewClient(server.URL, "fixture", "")
			if err != nil {
				t.Fatal(err)
			}
			wantRequests := int32(1)
			if alreadyCanceled {
				cancel()
				wantRequests = 0
			}
			err = c.ResetAutomationCursors(ctx, "automation-id", "project_logs:project-id", "0")
			if !errors.Is(err, context.Canceled) || requests.Load() != wantRequests {
				t.Fatalf("want cancellation after %d requests; got requests=%d error=%v", wantRequests, requests.Load(), err)
			}
		})
	}
}

func TestUpsertAutomationObjectCursor(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantErr    bool
	}{
		{name: "success", body: `{"success":true,"automation_id":"automation-id"}`},
		{name: "false success", body: `{"success":false}`, wantErr: true},
		{name: "malformed", body: `{"success":true`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/brainstore/automation/upsert-object-cursor" {
					t.Errorf("request = %s %s", r.Method, r.URL)
				}
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("decoding request: %v", err)
				}
				// Never send insert_if_missing or config: they change the server's mode.
				want := map[string]any{"automation_id": "automation-id", "object_id": "project_experiments:project-id"}
				if !reflect.DeepEqual(payload, want) {
					t.Errorf("payload = %#v, want %#v", payload, want)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			c, err := NewClient(server.URL, "fixture", "")
			if err != nil {
				t.Fatal(err)
			}
			err = c.UpsertAutomationObjectCursor(context.Background(), "automation-id", "project_experiments:project-id")
			if requests.Load() != 1 {
				t.Fatalf("requests = %d, want 1", requests.Load())
			}
			if tc.wantErr != (err != nil) || (err != nil && !IsUncertainWriteError(err)) {
				t.Fatalf("wantErr=%t (uncertain), got %v", tc.wantErr, err)
			}
		})
	}
}
