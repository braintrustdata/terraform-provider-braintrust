package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// ResetAutomationCursors rewinds an automation's segment cursors on objectID
// (for example "project_logs:<project_id>") to startXactID. A failed response
// may follow a committed reset; callers must not retry uncertain writes.
func (c *Client) ResetAutomationCursors(ctx context.Context, automationID, objectID, startXactID string) error {
	return c.postBrainstoreAutomation(ctx, "reset-cursors", struct {
		AutomationID string `json:"automation_id"`
		ObjectID     string `json:"object_id"`
		StartXactID  string `json:"start_xact_id"`
	}{automationID, objectID, startXactID})
}

// UpsertAutomationObjectCursor ensures an automation's object-level cursor on
// objectID exists and is scheduled to run. Topic automations use it to
// recompute topic maps; it does not rewind processing by itself.
func (c *Client) UpsertAutomationObjectCursor(ctx context.Context, automationID, objectID string) error {
	return c.postBrainstoreAutomation(ctx, "upsert-object-cursor", struct {
		AutomationID string `json:"automation_id"`
		ObjectID     string `json:"object_id"`
	}{automationID, objectID})
}

// postBrainstoreAutomation sends a write to /brainstore/automation/<action>,
// which reports success as {"success": true, ...}. Anything else is uncertain.
func (c *Client) postBrainstoreAutomation(ctx context.Context, action string, payload any) error {
	endpoint, err := url.JoinPath(c.baseURL, "brainstore/automation", action)
	if err != nil {
		return fmt.Errorf("building automation %s URL: %w", action, err)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encoding automation %s request: %w", action, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("building automation %s request: %w", action, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.doer.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	var result struct {
		Success bool `json:"success"`
	}
	decoder := json.NewDecoder(resp.Body)
	if err := decoder.Decode(&result); err != nil {
		return &UncertainWriteError{Method: http.MethodPost, Cause: fmt.Errorf("decoding automation %s response: %w", action, err)}
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return &UncertainWriteError{Method: http.MethodPost, Cause: errUnexpectedBody}
	}
	if !result.Success {
		return &UncertainWriteError{Method: http.MethodPost, Cause: fmt.Errorf("automation %s response did not report success", action)}
	}
	return nil
}
