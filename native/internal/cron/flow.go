// SPDX-License-Identifier: Apache-2.0

package cron

import (
	"context"
	"errors"
	"fmt"
	"time"

	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
)

// flowTimeout bounds one `adjutant cron` call to Flow.
const flowTimeout = 2 * flowclient.RequestTimeout

// callFlow runs req against Flow's schedule API (FLOW_URL is set) and returns
// the schedules to print, like the runner would.
func callFlow(req cliRequest, getenv func(string) string, now time.Time) ([]Schedule, error) {
	if getenv("FLOW_WORK_ITEM_ID") != "" {
		return nil, errors.New("one-shot workers have no schedules; finish the work item instead")
	}
	client, err := flowclient.NewFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), flowTimeout)
	defer cancel()
	switch req.Op {
	case "add":
		s := &flowv1.Schedule{Name: req.Name, Prompt: req.Prompt, Enabled: true}
		switch {
		case req.Every != 0:
			s.Interval = durationpb.New(req.Every)
		case req.Expr != "":
			s.CronExpr = req.Expr
		case req.In != 0:
			s.RunAt = timestamppb.New(now.Add(req.In).UTC())
		case !req.At.IsZero():
			s.RunAt = timestamppb.New(req.At.UTC())
		}
		created, err := client.CreateSchedule(ctx, s)
		if err != nil {
			return nil, err
		}
		return []Schedule{fromFlow(created)}, nil
	case "rm":
		if err := client.DeleteSchedule(ctx, req.ID); err != nil {
			var se *flowclient.StatusError
			if errors.As(err, &se) && se.Code == 404 {
				return nil, fmt.Errorf("no such schedule: %s (see `adjutant cron list`)", req.ID)
			}
			return nil, err
		}
		return []Schedule{{ID: req.ID}}, nil
	case "list":
		got, err := client.ListSchedules(ctx, true)
		if err != nil {
			return nil, err
		}
		list := make([]Schedule, 0, len(got))
		for _, s := range got {
			list = append(list, fromFlow(s))
		}
		return list, nil
	}
	return nil, fmt.Errorf("unknown schedule operation %q", req.Op)
}

// fromFlow converts a Flow schedule for printing.
func fromFlow(f *flowv1.Schedule) Schedule {
	s := Schedule{
		ID:     f.GetId(),
		Name:   f.GetName(),
		Expr:   f.GetCronExpr(),
		Prompt: oneLine(f.GetPrompt()),
	}
	if f.GetInterval() != nil {
		s.Every = f.GetInterval().AsDuration()
	}
	if f.GetRunAt() != nil {
		s.At = f.GetRunAt().AsTime().UTC()
	}
	if f.GetNextRunAt() != nil {
		s.Next = f.GetNextRunAt().AsTime().UTC()
	} else if s.Once() {
		s.Next = s.At
	}
	if f.GetLastFiredAt() != nil {
		s.LastFired = f.GetLastFiredAt().AsTime().UTC()
	}
	return s
}
