package main

import (
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

func TestNeedsModelRefetch(t *testing.T) {
	p := hive.ProvisioningResponse{Model: "profile-m"}
	if needsModelRefetch(p, "profile-m") || needsModelRefetch(p, "") {
		t.Fatal("refetch for the same or no model")
	}
	if !needsModelRefetch(p, "dispatch-m") {
		t.Fatal("no refetch for a dispatch model")
	}
	old := hive.ProvisioningResponse{}
	old.Agent.Model = "a"
	if needsModelRefetch(old, "a") || !needsModelRefetch(old, "b") {
		t.Fatal("older Hive: agent model is what was assumed")
	}
}
