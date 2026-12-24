// SPDX-License-Identifier: Apache-2.0

package flowclient_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
)

const signedURL = "https://files.example/att_1?sig=SECRETSIG"

// bareAttachments is Flow's answer today: a bare array, size_bytes a number.
const bareAttachments = `[
 {"id":"att_1","work_item_id":"wi_1","filename":"spec.pdf","content_type":"application/pdf","size_bytes":2048,
  "source":"upload","created_by":"kaz","created_at":"2026-12-20T10:00:00Z",
  "url":"` + signedURL + `","download_url":"` + signedURL + `&dl=1","url_expires_at":"2026-12-20T11:00:00Z"},
 {"id":"att_2","filename":"shot.png","content_type":"image/png","size_bytes":17}
]`

// wrappedAttachments is the generated ListWorkItemAttachmentsResponse, as
// protojson writes it: size_bytes (int64) as a string.
const wrappedAttachments = `{"attachments":[
 {"id":"att_1","workItemId":"wi_1","filename":"spec.pdf","contentType":"application/pdf","sizeBytes":"2048",
  "downloadUrl":"` + signedURL + `","urlExpiresAt":"2026-12-20T11:00:00Z"},
 {"id":"att_2","filename":"shot.png","content_type":"image/png","size_bytes":"17"}
]}`

func TestDecodeAttachmentsBothForms(t *testing.T) {
	for name, body := range map[string]string{"bare": bareAttachments, "wrapped": wrappedAttachments} {
		t.Run(name, func(t *testing.T) {
			got, err := flowclient.DecodeAttachments([]byte(body))
			if err != nil || len(got) != 2 {
				t.Fatalf("got %v, %v", got, err)
			}
			a := got[0]
			if a.GetId() != "att_1" || a.GetFilename() != "spec.pdf" || a.GetContentType() != "application/pdf" || a.GetSizeBytes() != 2048 || a.GetWorkItemId() != "wi_1" {
				t.Fatalf("first: %v", a)
			}
			if got[1].GetSizeBytes() != 17 || got[1].GetContentType() != "image/png" {
				t.Fatalf("second: %v", got[1])
			}
			for _, a := range got {
				if a.GetUrl() != "" || a.GetDownloadUrl() != "" || a.UrlExpiresAt != nil {
					t.Fatalf("signed link kept: %v", a)
				}
			}
		})
	}
}

func TestDecodeAttachmentsEmptyAndOdd(t *testing.T) {
	for _, body := range []string{`[]`, `{}`, `{"attachments":null}`, `{"attachments":[]}`} {
		got, err := flowclient.DecodeAttachments([]byte(body))
		if err != nil || len(got) != 0 {
			t.Errorf("%s: %v, %v", body, got, err)
		}
	}
	// One element that is not an object is left out; one field of the wrong
	// type is dropped, the rest of its attachment kept.
	got, err := flowclient.DecodeAttachments([]byte(`[42, {"id":"att_3","filename":"a.txt","size_bytes":"lots"}]`))
	if err != nil || len(got) != 1 || got[0].GetId() != "att_3" || got[0].GetFilename() != "a.txt" || got[0].GetSizeBytes() != 0 {
		t.Fatalf("odd: %v, %v", got, err)
	}
	for _, body := range []string{``, `null`, `"x"`, `{"attachments":"x"}`, `[1,`, `<html>` + signedURL} {
		_, err := flowclient.DecodeAttachments([]byte(body))
		if !errors.Is(err, flowclient.ErrAttachmentsResponse) || strings.Contains(err.Error(), "SECRETSIG") {
			t.Errorf("%q: %v", body, err)
		}
	}
}

func TestListItemAttachments(t *testing.T) {
	status, body := http.StatusOK, bareAttachments
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.EscapedPath()
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c, err := flowclient.New(flowclient.Config{URL: srv.URL, Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.ListItemAttachments(context.Background(), "wi_1")
	if err != nil || len(got) != 2 || path != "/v1/items/wi_1/attachments" {
		t.Fatalf("got %v, %v at %s", got, err, path)
	}

	// A refusal names only the status, never Flow's answer.
	status, body = http.StatusForbidden, `{"title":"Forbidden","detail":"see `+signedURL+`"}`
	_, err = c.ListItemAttachments(context.Background(), "wi_1")
	if err == nil || !strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "SECRETSIG") || strings.Contains(err.Error(), "see") {
		t.Fatalf("403: %v", err)
	}
	status, body = http.StatusOK, `{"items":"`+signedURL+`"}`
	// An object without "attachments" is read as an empty wrapper.
	if got, err = c.ListItemAttachments(context.Background(), "wi_1"); err != nil || len(got) != 0 {
		t.Fatalf("unknown wrapper: %v, %v", got, err)
	}
	status, body = http.StatusOK, `not json `+signedURL
	if _, err = c.ListItemAttachments(context.Background(), "wi_1"); !errors.Is(err, flowclient.ErrAttachmentsResponse) || strings.Contains(err.Error(), "SECRETSIG") {
		t.Fatalf("malformed: %v", err)
	}
}

func TestItemAttachmentsFromEnv(t *testing.T) {
	if _, err := flowclient.ItemAttachmentsFromEnv(context.Background(), env(nil), "wi_1"); err == nil {
		t.Fatal("no FLOW_URL: want an error")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(wrappedAttachments))
	}))
	defer srv.Close()
	got, err := flowclient.ItemAttachmentsFromEnv(context.Background(), env(map[string]string{"FLOW_URL": srv.URL}), "wi_1")
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v, %v", got, err)
	}
}
