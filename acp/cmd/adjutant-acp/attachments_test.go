// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
)

func TestItemAttachmentsFailsOpen(t *testing.T) {
	saved := listItemAttachments
	defer func() { listItemAttachments = saved }()
	var logged []string
	logf := func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }

	listItemAttachments = func(context.Context, string) ([]*flowv1.WorkItemAttachment, error) {
		return nil, errors.New("flow: list attachments: 403 Forbidden")
	}
	atts, unavailable := itemAttachments(context.Background(), "wi_1", logf)
	if atts != nil || !unavailable || len(logged) != 1 || !strings.Contains(logged[0], "403") {
		t.Fatalf("got %v, %v, log %q", atts, unavailable, logged)
	}

	logged = nil
	listItemAttachments = func(_ context.Context, id string) ([]*flowv1.WorkItemAttachment, error) {
		return []*flowv1.WorkItemAttachment{{Id: "att_1"}}, nil
	}
	atts, unavailable = itemAttachments(context.Background(), "wi_1", logf)
	if len(atts) != 1 || unavailable || len(logged) != 1 {
		t.Fatalf("got %v, %v, log %q", atts, unavailable, logged)
	}
}
