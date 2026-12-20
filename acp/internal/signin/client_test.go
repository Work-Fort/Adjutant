// SPDX-License-Identifier: Apache-2.0

package signin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

func TestClientRoutesAndErrors(t *testing.T) {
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
	c, err := NewClient(srv.URL+"/", "tok", config.TLSConfig{})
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
	err = c.PutState(ctx, "a", State{State: StateFailed, StartID: "s1"})
	var se *StatusError
	if !errors.As(err, &se) || se.Status != 409 || strings.Contains(err.Error(), "BODY-SECRET") {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(got[len(got)-1], `PUT /v1/catalog/accounts/a/sign-in/state Bearer tok {"state":"failed","connected":false,"reason":"","start_id":"s1"}`) {
		t.Fatalf("%q", got[len(got)-1])
	}
}

func TestMalformedListIsAnError(t *testing.T) {
	for _, body := range []string{``, `{}`, `[{"account":"a"}]`, `[{"account":"a","kind":"k"},{"account":"a","kind":"k"}]`, `"x"`} {
		if _, err := parseAccounts([]byte(body)); err == nil {
			t.Fatalf("accepted %q", body)
		}
	}
}
