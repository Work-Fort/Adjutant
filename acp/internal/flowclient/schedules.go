// SPDX-License-Identifier: Apache-2.0

package flowclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	"github.com/Work-Fort/Proto/wire"
)

// CreateSchedule creates a schedule for the caller: POST /v1/schedules.
//
// Flow's ScheduleBody allows no other properties, so only the request fields of
// s are sent: name, prompt, enabled and the timing. agent_id is left out, so
// Flow schedules the authenticated caller.
func (c *Client) CreateSchedule(ctx context.Context, s *flowv1.Schedule) (*flowv1.Schedule, error) {
	req := &flowv1.Schedule{
		Name:     s.GetName(),
		Prompt:   s.GetPrompt(),
		Enabled:  s.GetEnabled(),
		CronExpr: s.GetCronExpr(),
		Interval: s.GetInterval(),
		RunAt:    s.GetRunAt(),
	}
	body, err := wire.Marshal(req)
	if err != nil {
		return nil, err
	}
	data, err := c.do(ctx, http.MethodPost, "/v1/schedules", nil, body, http.StatusCreated)
	if err != nil {
		return nil, err
	}
	out := &flowv1.Schedule{}
	if err := wire.Unmarshal(data, out); err != nil {
		return nil, fmt.Errorf("flow: decode schedule: %w", err)
	}
	return out, nil
}

// ListSchedules returns the caller's schedules: GET /v1/schedules. With
// enabledOnly, one-time schedules that already fired (and were disabled) are
// left out.
func (c *Client) ListSchedules(ctx context.Context, enabledOnly bool) ([]*flowv1.Schedule, error) {
	q := url.Values{}
	if enabledOnly {
		q.Set("enabled", "true")
	}
	data, err := c.do(ctx, http.MethodGet, "/v1/schedules", q, nil, http.StatusOK)
	if err != nil {
		return nil, err
	}
	var list struct {
		Schedules []json.RawMessage `json:"schedules"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("flow: decode schedules: %w", err)
	}
	out := make([]*flowv1.Schedule, 0, len(list.Schedules))
	for _, raw := range list.Schedules {
		s := &flowv1.Schedule{}
		if err := wire.Unmarshal(raw, s); err != nil {
			return nil, fmt.Errorf("flow: decode schedule: %w", err)
		}
		out = append(out, s)
	}
	return out, nil
}

// DeleteSchedule deletes a schedule: DELETE /v1/schedules/{id}.
func (c *Client) DeleteSchedule(ctx context.Context, id string) error {
	_, err := c.do(ctx, http.MethodDelete, "/v1/schedules/"+url.PathEscape(id), nil, nil, http.StatusNoContent)
	return err
}

// AckWake acknowledges a wake: POST /v1/wakes/{wake_id}/ack. It is idempotent.
func (c *Client) AckWake(ctx context.Context, wakeID string) error {
	_, err := c.do(ctx, http.MethodPost, "/v1/wakes/"+url.PathEscape(wakeID)+"/ack", nil, nil, http.StatusNoContent)
	return err
}
