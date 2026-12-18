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

// ResetAutomationCursors sets an automation's project-log cursor. A failed
// response may follow a committed reset; callers must not retry uncertain writes.
func (c *Client) ResetAutomationCursors(ctx context.Context, automationID, projectID, startXactID string) error {
	endpoint, err := url.JoinPath(c.baseURL, "brainstore/automation/reset-cursors")
	if err != nil {
		return fmt.Errorf("building automation cursor reset URL: %w", err)
	}
	body, err := json.Marshal(struct {
		AutomationID string `json:"automation_id"`
		ObjectID     string `json:"object_id"`
		StartXactID  string `json:"start_xact_id"`
	}{
		AutomationID: automationID,
		ObjectID:     "project_logs:" + projectID,
		StartXactID:  startXactID,
	})
	if err != nil {
		return fmt.Errorf("encoding automation cursor reset: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("building automation cursor reset request: %w", err)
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
		return &UncertainWriteError{Method: http.MethodPost, Cause: fmt.Errorf("decoding automation cursor reset response: %w", err)}
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return &UncertainWriteError{Method: http.MethodPost, Cause: errUnexpectedBody}
	}
	if !result.Success {
		return &UncertainWriteError{Method: http.MethodPost, Cause: fmt.Errorf("automation cursor reset response did not report success")}
	}
	return nil
}
