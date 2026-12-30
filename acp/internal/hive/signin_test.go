// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/signin"
)

func TestSignInClientRoutesAndErrors(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization")+" "+string(b))
		switch {
		case r.URL.Path == "/v1/catalog/sign-ins":
			w.Write([]byte(`{"sign_ins":[{"account":"a","kind":"claude-acp","credential_ref":"a","start_id":"s1"}]}`))
		case strings.HasSuffix(r.URL.Path, "/sealed"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte("BODY-SECRET"))
		}
	}))
	defer srv.Close()
	c, err := NewSignInClient(srv.URL+"/", "tok", config.TLSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	list, err := c.SignIns(ctx)
	if err != nil || len(list) != 1 || list[0].StartID != "s1" {
		t.Fatalf("%v %+v", err, list)
	}
	if _, found, err := c.GetSealed(ctx, "a"); err != nil || found {
		t.Fatalf("%v %v", found, err)
	}
	err = c.PutState(ctx, "a", signin.State{State: signin.StateFailed, StartID: "s1"})
	var se *signin.StatusError
	if !errors.As(err, &se) || se.Status != 409 || strings.Contains(err.Error(), "BODY-SECRET") {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(got[len(got)-1], `PUT /v1/catalog/accounts/a/sign-in/state Bearer tok {"state":"failed","connected":false,"reason":"","start_id":"s1"}`) {
		t.Fatalf("%q", got[len(got)-1])
	}
}

func TestMalformedSignInListIsAnError(t *testing.T) {
	for _, body := range []string{``, `{}`, `[{"account":"a"}]`, `[{"account":"a","kind":"k"},{"account":"a","kind":"k"}]`, `"x"`} {
		if _, err := parseSignIns([]byte(body)); err == nil {
			t.Fatalf("accepted %q", body)
		}
	}
}

func TestSignInsOldAndNewFormat(t *testing.T) {
	for _, body := range []string{
		// Hive today: a bare array with every field.
		`[{"account":"a","kind":"claude-acp","credential_ref":"a","base_url":"","state":"connected","connected":true,"start_id":"","start_requested_at":null}]`,
		// The wire helpers: the ListSignInsResponse wrapper, defaults left out.
		`{"sign_ins":[{"account":"a","kind":"claude-acp","credential_ref":"a","state":"connected","connected":true}]}`,
		// A field that does not decode is left out, the entry kept.
		`{"sign_ins":[{"account":"a","kind":"claude-acp","credential_ref":"a","state":"connected","connected":true,"start_requested_at":"soon","later":1}]}`,
	} {
		list, err := parseSignIns([]byte(body))
		want := signin.Account{Account: "a", Kind: "claude-acp", CredentialRef: "a", State: "connected", Connected: true}
		if err != nil || len(list) != 1 || list[0] != want {
			t.Fatalf("%s: %+v %v", body, list, err)
		}
	}
}
