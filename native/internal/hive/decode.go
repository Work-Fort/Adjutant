// SPDX-License-Identifier: Apache-2.0

package hive

import (
	"encoding/json"
	"log"
	"time"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/protoread"
)

// The bodies Adjutant reads from Hive are decoded with their generated
// workfort.hive.v1 types (Proto docs/service-calls.md), then copied into the
// structs the runner uses. A field that does not decode is logged and left out;
// only a body that is not a JSON object is an error.

// decode decodes body into m and logs the fields it had to leave out.
func decode(what string, body []byte, m proto.Message) error {
	dropped, err := protoread.Decode(body, m)
	if err != nil {
		return err
	}
	if s := protoread.Summary(dropped); s != "" {
		log.Printf("hive: %s: %s", what, s)
	}
	return nil
}

// decodeAgentInfo reads GET /v1/agents/me, a workfort.hive.v1.AgentRecord.
func decodeAgentInfo(body []byte) (AgentInfo, error) {
	var rec hivev1.AgentRecord
	if err := decode("/v1/agents/me", body, &rec); err != nil {
		return AgentInfo{}, err
	}
	return AgentInfo{Name: rec.GetName(), Runtime: rec.GetRuntime(), Model: rec.GetModel()}, nil
}

// legacyProvisioning holds what older Hive servers sent outside the Proto
// type: "wakeable" inside "agent", and "scaffold_dropped" as a number.
type legacyProvisioning struct {
	Agent struct {
		Wakeable *bool `json:"wakeable"`
	} `json:"agent"`
	ScaffoldDropped json.RawMessage `json:"scaffold_dropped"`
	Handoff         json.RawMessage `json:"handoff"`
}

// decodeProvisioning reads GET /v1/agents/me/provisioning, a
// workfort.hive.v1.ProvisioningResponse.
func decodeProvisioning(body []byte) (ProvisioningResponse, error) {
	var in hivev1.ProvisioningResponse
	if err := decode("provisioning", body, &in); err != nil {
		return ProvisioningResponse{}, err
	}
	var legacy legacyProvisioning
	_ = json.Unmarshal(body, &legacy) // best effort: only fills the gaps below

	a := in.GetAgent()
	out := ProvisioningResponse{
		Agent: AgentIdentity{
			ID:       a.GetId(),
			Name:     a.GetName(),
			TeamID:   a.GetTeamId(),
			Model:    a.GetModel(),
			Runtime:  a.GetRuntime(),
			Provider: a.GetProvider(),
			Project:  a.GetProject(),
			Wakeable: legacy.Agent.Wakeable,
		},
		Memory:                documents(in.GetMemory()),
		TeamMemory:            documents(in.GetTeamMemory()),
		OrgMemory:             documents(in.GetOrgMemory()),
		ProjectMemory:         documents(in.GetProjectMemory()),
		ShutdownHandoffPrompt: in.GetShutdownHandoffPrompt(),
		HandoffContextRef:     in.GetHandoffContextRef(),
		Wakeable:              in.Wakeable,
		Model:                 in.GetModel(),
		Tier:                  in.GetTier(),
		ContextWindow:         int(in.GetContextWindow()),
		MemoryBudgetTokens:    int(in.GetMemoryBudgetTokens()),
		MemoryTokens:          int(in.GetMemoryTokens()),
		ScaffoldDropped:       DroppedCount(len(in.GetScaffoldDropped())),
		Profile:               profile(in.GetProfile()),
	}
	if out.ScaffoldDropped == 0 && len(legacy.ScaffoldDropped) > 0 {
		_ = json.Unmarshal(legacy.ScaffoldDropped, &out.ScaffoldDropped)
	}
	if as := in.GetCurrentAssignment(); as != nil {
		out.CurrentAssignment = &CurrentAssignment{
			Role:           as.GetRole(),
			Project:        as.GetProject(),
			WorkflowID:     as.GetWorkflowId(),
			LeaseExpiresAt: timeOf(as.GetLeaseExpiresAt()),
		}
	}
	for _, g := range in.GetRoles() {
		group := ProvisioningRoleGroup{Priority: int(g.GetPriority())}
		for _, c := range g.GetChain() {
			group.Chain = append(group.Chain, ProvisioningChainEntry{Role: c.GetRole(), Documents: documents(c.GetDocuments())})
		}
		out.Roles = append(out.Roles, group)
	}
	for _, bp := range in.GetBasePrompts() {
		out.BasePrompts = append(out.BasePrompts, ProvisioningBasePrompt{
			ID: bp.GetId(), Name: bp.GetName(), Priority: int(bp.GetPriority()), Content: bp.GetContent(),
		})
	}
	if rc := in.GetReferenceCounts(); rc != nil {
		out.ReferenceCounts = ReferenceCounts{
			Org: int(rc.GetOrg()), Team: int(rc.GetTeam()), Project: int(rc.GetProject()), Agent: int(rc.GetMemory()),
		}
	}
	out.ToolBindings = toolBindings(in.GetToolBindings())
	if st := in.GetAgentPause(); st != nil {
		if err := checkPause(st); err != nil {
			log.Printf("hive: provisioning: agent_pause left out: %v", err)
		} else {
			out.AgentPause = st
		}
	}
	if h := in.GetHandoff(); h != nil {
		out.Handoff = &HandoffNote{Content: h.GetContent(), UpdatedAt: rawStamp(legacy.Handoff, h.GetUpdatedAt()), Version: h.GetNoteVersion()}
	}
	return out, nil
}

func documents(in []*hivev1.ProvisionedDocument) []Document {
	if len(in) == 0 {
		return nil
	}
	out := make([]Document, 0, len(in))
	for _, d := range in {
		out = append(out, Document{
			ID:        d.GetId(),
			Kind:      d.GetKind(),
			Title:     d.GetTitle(),
			Content:   d.GetContent(),
			RoleID:    d.GetRoleId(),
			AgentID:   d.GetAgentId(),
			CreatedAt: timeOf(d.GetCreatedAt()),
			UpdatedAt: timeOf(d.GetUpdatedAt()),
			TeamID:    d.GetTeamId(),
			ProjectID: d.GetProjectId(),
			AuthorID:  d.GetAuthorId(),
			UpdatedBy: d.GetUpdatedBy(),
		})
	}
	return out
}

// profile copies the resolved profile. A setting that does not fit
// config.ProfileSettings is logged and left out; the rest still apply.
func profile(p *hivev1.ProfileRef) *config.Profile {
	if p == nil {
		return nil
	}
	out := &config.Profile{
		Account:                  p.GetAccount(),
		AllotAccount:             p.GetAllotAccount(),
		AllotProvider:            p.GetAllotProvider(),
		AccountKind:              p.GetAccountKind(),
		Runtime:                  p.GetRuntime(),
		Harness:                  p.GetHarness(),
		Provider:                 p.GetProvider(),
		Model:                    p.GetModel(),
		BaseURL:                  p.GetBaseUrl(),
		CredentialRef:            p.GetCredentialRef(),
		ModelContext:             modelContext(p.GetModelContext()),
		ProfileRevision:          int64(p.GetProfileRevision()),
		RestartRequestedRevision: int64(p.GetRestartRequestedRevision()),
	}
	if s := p.GetSettings(); s != nil {
		raw, err := wire.Marshal(s)
		if err == nil {
			err = json.Unmarshal(raw, &out.Settings)
		}
		if err != nil {
			log.Printf("hive: provisioning: profile settings: %v (left out)", err)
		}
	}
	return out
}

// modelContext copies the model's context limits, keeping which are present.
func modelContext(m *hivev1.ModelContextMetadata) *config.ModelContextMetadata {
	if m == nil {
		return nil
	}
	return &config.ModelContextMetadata{
		ContextWindow:                 m.ContextWindow,
		MaxContextWindow:              m.MaxContextWindow,
		AutoCompactTokenLimit:         m.AutoCompactTokenLimit,
		EffectiveContextWindowPercent: m.EffectiveContextWindowPercent,
	}
}

// decodeAppliedStatus reads the answer of PUT /v1/agents/me/applied-profile,
// a workfort.hive.v1.AppliedProfileStatus.
func decodeAppliedStatus(body []byte) (AppliedProfileStatus, error) {
	var in hivev1.AppliedProfileStatus
	if err := decode("applied-profile", body, &in); err != nil {
		return AppliedProfileStatus{}, err
	}
	return AppliedProfileStatus{
		AgentID:                in.GetAgentId(),
		AppliedProfileRevision: int64(in.GetAppliedProfileRevision()),
		AppliedRuntime:         in.GetAppliedRuntime(),
		AppliedHarness:         in.GetAppliedHarness(),
		AppliedModel:           in.GetAppliedModel(),
		AppliedAt:              stamp(in.GetAppliedAt()),
		ProfileRevision:        int64(in.GetProfileRevision()),
		InSync:                 in.GetInSync(),
	}, nil
}

// decodeHandoff reads /v1/agents/me/handoff, a workfort.hive.v1.AgentHandoff.
func decodeHandoff(body []byte) (HandoffNote, error) {
	var in hivev1.AgentHandoff
	if err := decode("handoff", body, &in); err != nil {
		return HandoffNote{}, err
	}
	return HandoffNote{Content: in.GetContent(), UpdatedAt: rawStamp(body, in.GetUpdatedAt()), Version: in.GetNoteVersion()}, nil
}

// rawStamp is the updated_at string of body exactly as Hive sent it, which
// identifies a version of the handoff note across boots (see HandoffNote).
// The Proto decode has checked that it is a valid timestamp; without one it
// is "".
func rawStamp(body []byte, ts *timestamppb.Timestamp) string {
	if ts == nil {
		return ""
	}
	var raw struct {
		UpdatedAt string `json:"updated_at"`
	}
	if json.Unmarshal(body, &raw) != nil || raw.UpdatedAt == "" {
		return stamp(ts)
	}
	return raw.UpdatedAt
}

func timeOf(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime()
}

// stamp formats ts as ProtoJSON does (RFC 3339, UTC), "" when absent.
func stamp(ts *timestamppb.Timestamp) string {
	if ts == nil {
		return ""
	}
	raw, err := wire.Marshal(ts)
	if err != nil {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}
