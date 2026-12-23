// SPDX-License-Identifier: Apache-2.0

package protoread

import (
	"reflect"
	"testing"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"
)

func TestDecodeInt64StringOrNumber(t *testing.T) {
	for _, body := range []string{`{"context_window":"200000"}`, `{"context_window":200000}`} {
		var p hivev1.ProvisioningResponse
		dropped, err := Decode([]byte(body), &p)
		if err != nil || len(dropped) != 0 || p.GetContextWindow() != 200000 {
			t.Fatalf("%s: got %d dropped=%v err=%v", body, p.GetContextWindow(), dropped, err)
		}
	}
}

func TestDecodeJSONNameAndProtoName(t *testing.T) {
	for _, body := range []string{`{"ID":"d1","Title":"t","UpdatedAt":"2026-12-18T15:00:00Z"}`, `{"id":"d1","title":"t","updated_at":"2026-12-18T09:00:00-06:00"}`} {
		var d hivev1.ProvisionedDocument
		dropped, err := Decode([]byte(body), &d)
		if err != nil || len(dropped) != 0 {
			t.Fatalf("%s: dropped=%v err=%v", body, dropped, err)
		}
		if d.GetId() != "d1" || d.GetTitle() != "t" || d.GetUpdatedAt().AsTime().Unix() != 1797606000 {
			t.Fatalf("%s: got %v", body, &d)
		}
	}
}

func TestDecodeMissingDefaults(t *testing.T) {
	var p hivev1.ProvisioningResponse
	dropped, err := Decode([]byte(`{"agent":{"name":"lead"}}`), &p)
	if err != nil || len(dropped) != 0 {
		t.Fatalf("dropped=%v err=%v", dropped, err)
	}
	if p.GetAgent().GetName() != "lead" || p.GetContextWindow() != 0 || p.Wakeable != nil || p.GetProfile() != nil {
		t.Fatalf("got %v", &p)
	}
}

func TestDecodeDropsBrokenFieldsOnly(t *testing.T) {
	body := `{
		"agent": {"name": "lead", "runtime": 7},
		"model": "m",
		"scaffold_dropped": 3,
		"roles": [{"priority": "high", "chain": [{"role": "r"}]}, 5],
		"base_prompts": [{"id": "b", "priority": 1}],
		"unknown": {"x": 1}
	}`
	var p hivev1.ProvisioningResponse
	dropped, err := Decode([]byte(body), &p)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"agent.runtime", "roles[0]", "roles[1]", "scaffold_dropped"}
	if !reflect.DeepEqual(dropped, want) {
		t.Fatalf("dropped = %v, want %v", dropped, want)
	}
	if p.GetAgent().GetName() != "lead" || p.GetModel() != "m" || len(p.GetRoles()) != 0 || len(p.GetBasePrompts()) != 1 {
		t.Fatalf("got %v", &p)
	}
	if Summary(dropped) == "" || Summary(nil) != "" {
		t.Fatal("Summary")
	}
}

func TestDecodeNotAnObject(t *testing.T) {
	var p hivev1.ProvisioningResponse
	if _, err := Decode([]byte(`[1]`), &p); err == nil {
		t.Fatal("want an error for an array")
	}
	if _, err := Decode([]byte(`null`), &p); err != nil {
		t.Fatalf("null: %v", err)
	}
}

func TestList(t *testing.T) {
	for _, body := range []string{`[{"a":1},{"a":2}]`, `{"sign_ins":[{"a":1},{"a":2}]}`, `{"items":[{},{}]}`} {
		items, ok := List([]byte(body), "sign_ins", "items")
		if !ok || len(items) != 2 {
			t.Fatalf("%s: %d %v", body, len(items), ok)
		}
	}
	for _, body := range []string{`{}`, `{"sign_ins":{}}`, `"x"`, `{`} {
		if _, ok := List([]byte(body), "sign_ins"); ok {
			t.Fatalf("%s: want no list", body)
		}
	}
}

func TestDecodeKeysIgnoringCase(t *testing.T) {
	var p hivev1.ProvisioningResponse
	body := `{"Agent":{"Name":"x","name":"y"},"Roles":[{"Chain":[{"Documents":[{"title":"t","CONTENT":"c"}]}]}]}`
	dropped, err := Decode([]byte(body), &p)
	if err != nil || len(dropped) != 0 {
		t.Fatalf("dropped=%v err=%v", dropped, err)
	}
	d := p.GetRoles()[0].GetChain()[0].GetDocuments()[0]
	if p.GetAgent().GetName() != "y" || d.GetTitle() != "t" || d.GetContent() != "c" {
		t.Fatalf("got %v", &p)
	}
}
