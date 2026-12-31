// SPDX-License-Identifier: Apache-2.0

package flowclient_test

import (
	"bytes"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	flowv1 "github.com/Work-Fort/Proto/gen/go/workfort/flow/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Work-Fort/Adjutant/native/internal/flowclient"
)

func TestFlowClientCreateWorkerToolVmAndCrossAttemptDenial(t *testing.T) {
	const secret = "nxe_flow-secret"
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)

	expires := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	good := &flowv1.CreateWorkerToolVmResponse{
		VmId: "vm-1", VmName: "tool", Node: "https://node.example:8443/", ExecToken: secret, ExecTokenExpiresAt: timestamppb.New(expires),
	}
	encode := func(m proto.Message) string {
		b, err := wire.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	with := func(change func(*flowv1.CreateWorkerToolVmResponse)) string {
		m := proto.Clone(good).(*flowv1.CreateWorkerToolVmResponse)
		change(m)
		return encode(m)
	}

	var minted, elsewhere int
	status, answer := http.StatusCreated, encode(good)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			elsewhere++
			return
		}
		body, _ := io.ReadAll(r.Body)
		req := &flowv1.CreateWorkerToolVmRequest{}
		if r.Method != http.MethodPost || r.URL.EscapedPath() != "/v1/items/wi_1/worker/tool-vm" ||
			r.Header.Get("Authorization") != "Bearer flow-token" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s %s %v", r.Method, r.URL.EscapedPath(), r.Header)
		}
		if err := wire.Unmarshal(body, req); err != nil {
			t.Errorf("body %s: %v", body, err)
		}
		switch req.GetSpawnAttemptId() {
		case "att_current":
		case "att_stale":
			http.Error(w, "stale attempt "+secret, http.StatusForbidden)
			return
		default:
			http.Error(w, "no such attempt "+secret, http.StatusNotFound)
			return
		}
		minted++
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	c, err := flowclient.New(flowclient.Config{URL: srv.URL, Token: "flow-token"})
	if err != nil {
		t.Fatal(err)
	}

	got, err := c.CreateWorkerToolVm(t.Context(), "wi_1", "att_current")
	if err != nil {
		t.Fatal(err)
	}
	if got.GetVmId() != "vm-1" || got.GetNode() != "https://node.example:8443" || got.GetExecToken() != secret || !got.GetExecTokenExpiresAt().AsTime().Equal(expires) {
		t.Error("the answer was not read as sent")
	}

	for attempt, code := range map[string]int{"att_stale": http.StatusForbidden, "att_other": http.StatusNotFound} {
		_, err := c.CreateWorkerToolVm(t.Context(), "wi_1", attempt)
		var se *flowclient.StatusError
		if !errors.As(err, &se) || se.Code != code || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v", attempt, err)
		}
	}
	if minted != 1 {
		t.Errorf("%d tokens were made, want 1", minted)
	}

	for name, tc := range map[string]struct {
		status int
		answer string
	}{
		"200":          {http.StatusOK, encode(good)},
		"redirect":     {http.StatusTemporaryRedirect, encode(good)},
		"broken":       {http.StatusCreated, `{"exec_token":"` + secret + `"`},
		"wrong type":   {http.StatusCreated, `{"vm_id":{"x":"` + secret + `"}}`},
		"no VM":        {http.StatusCreated, with(func(m *flowv1.CreateWorkerToolVmResponse) { m.VmId = "" })},
		"no token":     {http.StatusCreated, with(func(m *flowv1.CreateWorkerToolVmResponse) { m.ExecToken = "" })},
		"no expiry":    {http.StatusCreated, with(func(m *flowv1.CreateWorkerToolVmResponse) { m.ExecTokenExpiresAt = nil })},
		"no node":      {http.StatusCreated, with(func(m *flowv1.CreateWorkerToolVmResponse) { m.Node = "" })},
		"node name":    {http.StatusCreated, with(func(m *flowv1.CreateWorkerToolVmResponse) { m.Node = "node-1" })},
		"other scheme": {http.StatusCreated, with(func(m *flowv1.CreateWorkerToolVmResponse) { m.Node = "ws://node.example" })},
		"too large":    {http.StatusCreated, with(func(m *flowv1.CreateWorkerToolVmResponse) { m.VmName = strings.Repeat("x", 1<<20) })},
	} {
		status, answer = tc.status, tc.answer
		if got, err := c.CreateWorkerToolVm(t.Context(), "wi_1", "att_current"); err == nil || got != nil || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: error %v", name, err)
		}
	}
	if elsewhere != 0 {
		t.Error("a redirect was followed")
	}
	if _, err := c.CreateWorkerToolVm(t.Context(), "wi_1", ""); err == nil {
		t.Error("an empty attempt ID was accepted")
	}
	if strings.Contains(logs.String(), secret) {
		t.Error("the token is in the log")
	}
}
