// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

func TestSignInClient(t *testing.T) {
	var got []string
	var bodies []map[string]any
	sealed := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.EscapedPath()+" "+r.Header.Get("Authorization"))
		if r.Body != nil {
			var b map[string]any
			if json.NewDecoder(r.Body).Decode(&b) == nil {
				bodies = append(bodies, b)
			}
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/sealed") && sealed == "":
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/sealed"):
			_, _ = io.WriteString(w, `{"request_id":"r1","sealed":"`+sealed+`"}`)
		case strings.HasSuffix(r.URL.Path, "/state"):
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"secret body"}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	c, err := NewSignInClient(srv.URL+"/", "keeper-key", config.TLSConfig{}, "chat gpt")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, found, err := c.GetSealed(ctx); found || err != nil {
		t.Fatalf("204: found %v, %v", found, err)
	}
	sealed = "YWdl"
	if s, found, err := c.GetSealed(ctx); !found || err != nil || s != (SealedSignIn{RequestID: "r1", Sealed: "YWdl"}) {
		t.Fatalf("sealed %+v %v %v", s, found, err)
	}
	if err := c.PutRequest(ctx, SignInRequest{Version: 1, RequestID: "r2", AccountID: "chat gpt"}); err != nil {
		t.Fatal(err)
	}
	err = c.PutState(ctx, SignInState{State: SignInRequired})
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusConflict || strings.Contains(err.Error(), "secret") {
		t.Fatalf("state error %v", err)
	}
	if want := "GET /v1/catalog/accounts/chat%20gpt/sign-in/sealed Bearer keeper-key"; got[0] != want {
		t.Errorf("call %q, want %q", got[0], want)
	}
	if _, ok := bodies[0]["client_id"]; ok {
		t.Errorf("empty client_id sent: %v", bodies[0])
	}
	if _, ok := bodies[1]["request_id"]; ok {
		t.Errorf("empty request_id sent with a state: %v", bodies[1])
	}
}

func TestSignInLister(t *testing.T) {
	status, body := http.StatusOK, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/catalog/sign-ins" || r.Header.Get("Authorization") != "Bearer keeper-key" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	l, err := NewSignInLister(srv.URL+"/", "keeper-key", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	entry := `{"account":"a","kind":"openai-chatgpt","credential_ref":"r","state":"connected","connected":true,"new":1}`
	for _, body = range []string{`[` + entry + `]`, `{"$schema":"x","sign_ins":[` + entry + `]}`, ` {"accounts":[` + entry + `]}`, `{"items":[` + entry + `]}`} {
		got, err := l.SignIns(context.Background())
		if err != nil || len(got) != 1 || got[0] != (SignInAccount{Account: "a", Kind: "openai-chatgpt", CredentialRef: "r", State: "connected", Connected: true}) {
			t.Errorf("%s: %+v, %v", body, got, err)
		}
	}
	body = `[]`
	if got, err := l.SignIns(context.Background()); err != nil || len(got) != 0 {
		t.Errorf("empty list: %v, %v", got, err)
	}
	for _, body = range []string{``, `null`, `{}`, `{"error":"x"}`, `{"sign_ins":null}`, `<html>`, `[` + entry, `[{"name":"a"}]`, `["a"]`, `[` + entry + `,` + entry + `]`, `[{"account":1}]`} {
		if got, err := l.SignIns(context.Background()); err == nil {
			t.Errorf("%q accepted as %v", body, got)
		}
	}
	body = `[]`
	for _, status = range []int{403, 404, 500} {
		_, err := l.SignIns(context.Background())
		var se *StatusError
		if !errors.As(err, &se) || se.Status != status {
			t.Errorf("HTTP %d: %v", status, err)
		}
	}
}

func TestSignInsCarryBaseURL(t *testing.T) {
	got, err := parseSignIns([]byte(`[{"account":"a","kind":"openai-compatible","credential_ref":"r","base_url":"https://gw.example/v1"},{"account":"b","kind":"anthropic-api","credential_ref":"s"}]`))
	if err != nil || len(got) != 2 || got[0].BaseURL != "https://gw.example/v1" || got[1].BaseURL != "" {
		t.Fatalf("%+v, %v", got, err)
	}
}

func TestSignInsOldAndNewFormat(t *testing.T) {
	want := SignInAccount{Account: "a", Kind: "chatgpt", CredentialRef: "a", State: "connected", Connected: true}
	for _, body := range []string{
		// Hive today: a bare array with every field.
		`[{"account":"a","kind":"chatgpt","credential_ref":"a","base_url":"","state":"connected","connected":true,"start_id":"","start_requested_at":null}]`,
		// The wire helpers: the ListSignInsResponse wrapper, defaults left out.
		`{"sign_ins":[{"account":"a","kind":"chatgpt","credential_ref":"a","state":"connected","connected":true}]}`,
		// A field that does not decode is left out, the entry kept.
		`{"sign_ins":[{"account":"a","kind":"chatgpt","credential_ref":"a","state":"connected","connected":true,"start_requested_at":"soon","later":1}]}`,
	} {
		got, err := parseSignIns([]byte(body))
		if err != nil || len(got) != 1 || got[0] != want {
			t.Fatalf("%s: %+v %v", body, got, err)
		}
	}
}
