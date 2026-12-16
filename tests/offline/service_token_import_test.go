package offline

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestServiceTokenImport(t *testing.T) {
	for _, method := range []string{"terraform", "import", "genimport"} {
		for _, expiring := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/expiring=%t", method, expiring), func(t *testing.T) {
				t.Parallel()
				h := newHarness(t)
				token := h.api.fixtures["/v1/service_token"][0]
				token["preview_name"] = "bt-st-preview"
				token["created"] = "2026-01-01T00:00:00Z"
				if expiring {
					token["expires_at"] = "2099-01-01T00:00:00Z"
				}
				h.writeFile("provider.tf", providerConfig)
				if method == "terraform" {
					h.writeFile("token.tf", fmt.Sprintf("resource \"braintrust_service_token\" \"test\" {\n  name = %q\n  service_account_id = %q\n}\n", token["name"], token["service_account_id"]))
					stdout, stderr, code := h.run("terraform", "import", "-input=false", "-no-color", "braintrust_service_token.test", token["id"].(string))
					if code != 0 {
						t.Fatalf("import failed:\n%s%s", stdout, stderr)
					}
				} else {
					commands := []string{method}
					if method == "import" {
						commands = append(commands, "generate")
					}
					for _, command := range commands {
						config, stderr, code := h.run(exporterPath, command, "--resource-types", "braintrust_service_token", "--org-id", org)
						if code != 0 {
							t.Fatalf("%s failed:\n%s", command, stderr)
						}
						h.writeFile(command+".tf", config)
					}
					stdout, stderr, code := h.run("terraform", "plan", "-input=false", "-no-color", "-out=import.tfplan")
					if code != 0 || !strings.Contains(stdout, "Plan: 1 to import, 0 to add, 0 to change, 0 to destroy.") {
						t.Fatalf("import would change the token:\n%s%s", stdout, stderr)
					}
					stdout, stderr, code = h.run("terraform", "apply", "-input=false", "-no-color", "import.tfplan")
					if code != 0 {
						t.Fatalf("import apply failed:\n%s%s", stdout, stderr)
					}
				}

				stdout, stderr, code := h.run("terraform", "plan", "-input=false", "-no-color", "-detailed-exitcode")
				if code != 0 {
					t.Fatalf("imported token did not refresh to a no-op plan:\n%s%s", stdout, stderr)
				}
				state := h.serviceTokenState()
				for _, field := range []string{"id", "name", "service_account_id", "org_id", "preview_name", "created", "expires_at"} {
					if state[field] == token[field] {
						continue
					}
					if field == "created" || field == "expires_at" {
						got, gotErr := time.Parse(time.RFC3339Nano, fmt.Sprint(state[field]))
						want, wantErr := time.Parse(time.RFC3339Nano, fmt.Sprint(token[field]))
						if gotErr == nil && wantErr == nil && got.Equal(want) {
							continue
						}
					}
					t.Errorf("%s: got %v, want %v", field, state[field], token[field])
				}
				if state["key"] != nil || state["expires_in_seconds"] != nil {
					t.Fatal("import populated an unrecoverable key or creation-time lifetime")
				}
				h.assertTokenCounts(0, 0)

				stdout, stderr, code = h.run("terraform", "destroy", "-auto-approve", "-input=false", "-no-color")
				if code != 0 {
					t.Fatalf("destroy failed:\n%s%s", stdout, stderr)
				}
				h.assertTokenCounts(0, 1)
				h.api.mu.Lock()
				defer h.api.mu.Unlock()
				if h.api.tokenDeletes[0] != token["id"] || h.api.find("/v1/service_token", token["id"].(string)) != nil {
					t.Fatal("destroy did not revoke the imported token")
				}
			})
		}
	}
}

func TestServiceTokenCreatedKeySurvivesRefresh(t *testing.T) {
	h := newHarness(t)
	h.writeFile("main.tf", providerConfig+fmt.Sprintf("resource \"braintrust_service_token\" \"test\" {\n  name = \"new-token\"\n  service_account_id = %q\n}\n", serviceUser))
	stdout, stderr, code := h.run("terraform", "apply", "-auto-approve", "-input=false", "-no-color")
	if code != 0 {
		t.Fatalf("create failed:\n%s%s", stdout, stderr)
	}
	h.assertTokenCounts(1, 0)
	h.api.mu.Lock()
	key := h.api.tokenCreations[0]["key"]
	h.api.mu.Unlock()
	stdout, stderr, code = h.run("terraform", "apply", "-refresh-only", "-auto-approve", "-input=false", "-no-color")
	if code != 0 {
		t.Fatalf("refresh failed:\n%s%s", stdout, stderr)
	}
	if key == nil || h.serviceTokenState()["key"] != key {
		t.Fatal("refresh lost the creation-time key")
	}
	h.assertTokenCounts(1, 0)
}

func TestServiceTokenImportMissing(t *testing.T) {
	h := newHarness(t)
	h.writeFile("main.tf", providerConfig+fmt.Sprintf("resource \"braintrust_service_token\" \"test\" {\n  name = \"missing-token\"\n  service_account_id = %q\n}\n", serviceUser))
	stdout, stderr, code := h.run("terraform", "import", "-input=false", "-no-color", "braintrust_service_token.test", "00000000-0000-4000-8000-000000000099")
	if code == 0 || !strings.Contains(stdout+stderr, "Cannot import non-existent remote object") {
		t.Fatalf("missing token was not rejected:\n%s%s", stdout, stderr)
	}
	h.assertTokenCounts(0, 0)
}

func (h *harness) serviceTokenState() map[string]any {
	h.t.Helper()
	stdout, stderr, code := h.run("terraform", "show", "-json")
	if code != 0 {
		h.t.Fatalf("read state failed:\n%s", stderr)
	}
	var state struct {
		Values struct {
			RootModule struct {
				Resources []struct {
					Type   string         `json:"type"`
					Values map[string]any `json:"values"`
				} `json:"resources"`
			} `json:"root_module"`
		} `json:"values"`
	}
	if err := json.Unmarshal([]byte(stdout), &state); err != nil {
		h.t.Fatal(err)
	}
	resources := state.Values.RootModule.Resources
	if len(resources) != 1 || resources[0].Type != "braintrust_service_token" {
		h.t.Fatal("expected exactly one service token in state")
	}
	return resources[0].Values
}
