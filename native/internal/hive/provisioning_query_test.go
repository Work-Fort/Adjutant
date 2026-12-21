package hive

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
)

func fetchRaw(t *testing.T, reply string, q ProvisioningQuery) (ProvisioningResponse, string) {
	t.Helper()
	var rawQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	defer srv.Close()
	got, err := FetchProvisioningFor(context.Background(), srv.URL, "tok", config.TLSConfig{}, 1, time.Millisecond, q)
	if err != nil {
		t.Fatalf("FetchProvisioningFor: %v", err)
	}
	return got, rawQuery
}

func TestProvisioningQueryParams(t *testing.T) {
	for name, tc := range map[string]struct {
		q    ProvisioningQuery
		want string
	}{
		"none":            {ProvisioningQuery{}, ""},
		"model":           {ProvisioningQuery{Model: "claude-opus-5-5"}, "model=claude-opus-5-5"},
		"escaped":         {ProvisioningQuery{Model: "a b&c/d"}, "model=a+b%26c%2Fd"},
		"window":          {ProvisioningQuery{Model: "m", ContextWindow: 200000}, "context_window=200000&model=m"},
		"zero window":     {ProvisioningQuery{Model: "m", ContextWindow: 0}, "model=m"},
		"negative window": {ProvisioningQuery{ContextWindow: -5}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, got := fetchRaw(t, "{}", tc.q)
			if got != tc.want {
				t.Fatalf("query = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProvisioningEchoDecoded(t *testing.T) {
	got, _ := fetchRaw(t, `{"model":"m","tier":"small","context_window":32000,"memory_budget_tokens":4000,"memory_tokens":3100,"scaffold_dropped":["a","b"]}`, ProvisioningQuery{})
	if got.Model != "m" || got.Tier != "small" || got.ContextWindow != 32000 || got.MemoryBudgetTokens != 4000 || got.MemoryTokens != 3100 || got.ScaffoldDropped != 2 {
		t.Fatalf("echo = %+v", got)
	}
	n, _ := fetchRaw(t, `{"scaffold_dropped":3}`, ProvisioningQuery{})
	if n.ScaffoldDropped != 3 {
		t.Fatalf("number form = %d", n.ScaffoldDropped)
	}
	if want := `model="m" tier="small" context_window=32000 memory_budget_tokens=4000 memory_tokens=3100 scaffold_dropped=2`; got.LogLine() != want {
		t.Fatalf("LogLine = %q", got.LogLine())
	}
}

func TestProvisioningOlderHiveWithoutEcho(t *testing.T) {
	got, _ := fetchRaw(t, `{"agent":{"Name":"x"}}`, ProvisioningQuery{Model: "m", ContextWindow: 1000})
	if got.Agent.Name != "x" || got.Model != "" || got.ScaffoldDropped != 0 {
		t.Fatalf("got %+v", got)
	}
}
