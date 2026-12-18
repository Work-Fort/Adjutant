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

	"github.com/Work-Fort/Adjutant/openai/internal/config"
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
