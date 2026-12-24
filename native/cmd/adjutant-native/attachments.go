// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"

	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"

	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
)

// listItemAttachments reads a work item's attachments. A variable, so that
// tests can answer.
var listItemAttachments = func(ctx context.Context, itemID string) ([]*flowv1.WorkItemAttachment, error) {
	return flowclient.ItemAttachmentsFromEnv(ctx, os.Getenv, itemID)
}

// itemAttachments lists the files attached to the worker's item for its
// prompt. It fails open: when the list cannot be read, the reason goes to the
// log (never Flow's answer) and the prompt says only that it is unavailable.
func itemAttachments(ctx context.Context, itemID string, logf func(string, ...any)) (atts []*flowv1.WorkItemAttachment, unavailable bool) {
	atts, err := listItemAttachments(ctx, itemID)
	if err != nil {
		logf("attachments of %s unavailable (continuing): %v", itemID, err)
		return nil, true
	}
	if len(atts) > 0 {
		logf("work item %s has %d attachment(s)", itemID, len(atts))
	}
	return atts, false
}
