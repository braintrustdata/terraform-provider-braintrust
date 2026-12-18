package provider

import (
	"encoding/json"
	"fmt"
)

// automationBackfill describes how to start an automation from an earlier
// transaction. New automations otherwise process only data written after
// creation, so backfilling is always an explicit opt-in.
type automationBackfill struct {
	// objectID is the Brainstore object whose segment cursors are rewound.
	objectID string
	// seedObjectCursor upserts the automation's object cursor first, matching
	// how the Braintrust UI and MCP rewind topic automations.
	seedObjectCursor bool
}

const automationBackfillSupport = "start_xact_id is supported only for btql_export, topic, and Patterns " +
	"(event_type = \"windowed\" with product_origin = \"patterns\") automations"

// automationBackfillFor validates that config can start from a transaction
// and returns the cursor to rewind. config is the JSON sent to the API.
//
// Other automation types are rejected rather than ignored: Brainstore skips
// rewound cursors for logs alerts and fails on them for other windowed
// automations, and the remaining types have no transaction cursor at all.
func automationBackfillFor(projectID string, config json.RawMessage) (automationBackfill, error) {
	var cfg struct {
		EventType     string  `json:"event_type"`
		ProductOrigin *string `json:"product_origin"`
		DataScope     *struct {
			Type string `json:"type"`
		} `json:"data_scope"`
		Patterns *struct {
			Classification *struct {
				DailyTargetUSD float64 `json:"daily_target_usd"`
			} `json:"classification"`
		} `json:"patterns"`
	}
	if err := json.Unmarshal(config, &cfg); err != nil {
		return automationBackfill{}, fmt.Errorf("parsing automation config: %w", err)
	}
	projectLogs := "project_logs:" + projectID

	switch cfg.EventType {
	case "btql_export":
		return automationBackfill{objectID: projectLogs}, nil
	case "topic":
		target := automationBackfill{objectID: projectLogs, seedObjectCursor: true}
		if cfg.DataScope == nil {
			return target, nil
		}
		switch cfg.DataScope.Type {
		case "project_logs":
			return target, nil
		case "project_experiments":
			target.objectID = "project_experiments:" + projectID
			return target, nil
		case "experiment":
			// Braintrust only accepts experiment cursor resets from experiment
			// scoring automations, so the reset would be rejected after creation.
			return automationBackfill{}, fmt.Errorf("start_xact_id does not support topic automations with data_scope.type = \"experiment\"; " +
				"use \"project_logs\" or \"project_experiments\"")
		default:
			return automationBackfill{}, fmt.Errorf("start_xact_id does not support topic data_scope.type %q", cfg.DataScope.Type)
		}
	case "windowed":
		if cfg.ProductOrigin == nil || *cfg.ProductOrigin != "patterns" {
			return automationBackfill{}, fmt.Errorf("%s; other windowed automations look back over their own window instead", automationBackfillSupport)
		}
		// Patterns only processes past traces while classification is on. Without
		// it, a rewind would be accepted and then silently do nothing.
		if cfg.Patterns == nil || cfg.Patterns.Classification == nil || cfg.Patterns.Classification.DailyTargetUSD <= 0 {
			return automationBackfill{}, fmt.Errorf("start_xact_id requires Patterns classification " +
				"(patterns.classification.daily_target_usd > 0) to process past traces")
		}
		return automationBackfill{objectID: projectLogs}, nil
	default:
		return automationBackfill{}, fmt.Errorf("%s, not event_type %q", automationBackfillSupport, cfg.EventType)
	}
}
