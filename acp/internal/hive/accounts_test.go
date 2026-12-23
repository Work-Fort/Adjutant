// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
)

func TestCatalogAccountsOldAndNewFormat(t *testing.T) {
	want := []Account{{Name: "a", Kind: "claude-acp"}, {Name: "b", Kind: "openai-compatible"}}
	for _, body := range []string{
		// Hive today: a bare array with every field.
		`[{"name":"a","kind":"claude-acp","base_url":"","routable":false,"created_at":"2026-12-01T00:00:00Z"},{"name":"b","kind":"openai-compatible","routable":true}]`,
		// The wire helpers: the ListProviderAccountsResponse wrapper.
		`{"accounts":[{"name":"a","kind":"claude-acp","created_at":"2026-12-01T00:00:00Z"},{"name":"b","kind":"openai-compatible","routable":true}]}`,
		// Older Hive named the account "account"; a broken field is ignored.
		`[{"account":"a","kind":"claude-acp","routable":"no"},{"name":"b","kind":"openai-compatible"}]`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		c, err := NewCatalogClient(srv.URL, "tok", config.TLSConfig{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.Accounts(context.Background())
		srv.Close()
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: %+v %v", body, got, err)
		}
	}
}
