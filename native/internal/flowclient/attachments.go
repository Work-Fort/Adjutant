// SPDX-License-Identifier: Apache-2.0

package flowclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"time"

	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"

	"github.com/Work-Fort/Adjutant/native/internal/protoread"
	"github.com/Work-Fort/Adjutant/native/internal/worker"
)

// AttachmentsTimeout bounds the attachment list read at the start of a worker.
const AttachmentsTimeout = 10 * time.Second

// ErrAttachmentsResponse marks an attachment list answer that is neither a
// JSON array nor an object with an "attachments" array. The body is never
// part of the error.
var ErrAttachmentsResponse = errors.New("the answer is neither a list of attachments nor an object with one")

// ListItemAttachments returns the files attached to a work item: GET
// /v1/items/{id}/attachments. Flow answers with a bare JSON array of
// WorkItemAttachment objects, or (later) with the ListWorkItemAttachmentsResponse
// wrapper; both are read. Elements are decoded with the generated Proto type;
// an element that is not an object is left out and counted in the log.
//
// The signed links (url, download_url, url_expires_at) are left out of every
// attachment, so they cannot reach a prompt, a log or a report. Errors carry
// only the status code, never Flow's answer.
func (c *Client) ListItemAttachments(ctx context.Context, itemID string) ([]worker.Attachment, error) {
	path := "/v1/items/" + url.PathEscape(itemID) + "/attachments"
	data, err := c.do(ctx, http.MethodGet, path, nil, nil, http.StatusOK)
	if err != nil {
		var se *StatusError
		if errors.As(err, &se) {
			return nil, fmt.Errorf("flow: list attachments: %d %s", se.Code, http.StatusText(se.Code))
		}
		return nil, fmt.Errorf("flow: list attachments: %w", err)
	}
	return DecodeAttachments(data)
}

// DecodeAttachments reads an attachment list answer for ListItemAttachments.
func DecodeAttachments(data []byte) ([]worker.Attachment, error) {
	raw, ok := protoread.List(data, "attachments")
	if !ok && !emptyWrapper(data) {
		return nil, fmt.Errorf("flow: list attachments: %w", ErrAttachmentsResponse)
	}
	out := make([]worker.Attachment, 0, len(raw))
	skipped := 0
	for _, r := range raw {
		a := &flowv1.WorkItemAttachment{}
		if err := decode("attachment", r, a); err != nil {
			skipped++
			continue
		}
		out = append(out, worker.Attachment{
			ID: a.GetId(), WorkItemID: a.GetWorkItemId(), Filename: a.GetFilename(),
			ContentType: a.GetContentType(), SizeBytes: a.GetSizeBytes(),
		})
	}
	if skipped > 0 {
		log.Printf("flow: attachments: left out %d list entries that are not objects", skipped)
	}
	return out, nil
}

// emptyWrapper tells whether data is the wrapper object of an empty list:
// protojson leaves an empty "attachments" out, or it is null.
func emptyWrapper(data []byte) bool {
	data = bytes.TrimSpace(data)
	if !bytes.HasPrefix(data, []byte("{")) {
		return false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(data, &obj) != nil {
		return false
	}
	v, found := obj["attachments"]
	return !found || bytes.Equal(bytes.TrimSpace(v), []byte("null"))
}

// ItemAttachmentsFromEnv lists a work item's attachments with the Flow client
// of the environment (ConfigFromEnv), within AttachmentsTimeout.
func ItemAttachmentsFromEnv(ctx context.Context, getenv func(string) string, itemID string) ([]worker.Attachment, error) {
	if !Enabled(getenv) {
		return nil, errors.New("flow: FLOW_URL is not set")
	}
	c, err := NewFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, AttachmentsTimeout)
	defer cancel()
	return c.ListItemAttachments(ctx, itemID)
}
