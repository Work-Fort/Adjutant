// SPDX-License-Identifier: Apache-2.0

package websearch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

// The runner hands the agent's Hive tool bindings to its tools in these
// variables. They name where a credential is, never the credential.
const (
	// BindingsEnv holds the bindings as the ProtoJSON of a
	// workfort.hive.v1.ListToolBindingsResponse. The runner sets it, to "{}"
	// at least, whenever Hive is configured; then a tool without a usable
	// binding fails closed. Unset means no Hive (single host): the provider's
	// fixed key paths apply.
	BindingsEnv = "ADJUTANT_TOOL_BINDINGS_JSON"
	// CredentialDirEnv is the read-only auth share (the runner's
	// ADJUTANT_AUTH_SHARE_DIR) where a binding of kind "file" finds its key:
	// <dir>/<ref>/api-key, the plain key, like a model credential_ref
	// (decision 0062). Unset or not absolute: DefaultCredentialDir.
	CredentialDirEnv = "ADJUTANT_TOOL_CREDENTIALS_DIR"
	// DefaultCredentialDir is the default of CredentialDirEnv and of
	// ADJUTANT_AUTH_SHARE_DIR.
	DefaultCredentialDir = "/run/workfort-auth"
	// CredentialFile is the key file's name in its ref folder.
	CredentialFile = "api-key"
	// CredentialKindFile is the only kind of credential_source known today.
	CredentialKindFile = "file"
)

// BindingsEnviron is the environment that hands bindings to the tools:
// nothing without Hive, else BindingsEnv and CredentialDirEnv. dir is the
// runner's auth share ("" = DefaultCredentialDir).
func BindingsEnviron(hive bool, bindings []ToolBinding, dir string) []string {
	if !hive {
		return nil
	}
	list := &hivev1.ListToolBindingsResponse{}
	for _, b := range bindings {
		list.Bindings = append(list.Bindings, b.proto())
	}
	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(list)
	var compact bytes.Buffer
	if err != nil || json.Compact(&compact, raw) != nil {
		compact.Reset()
		compact.WriteString("{}") // fails every tool closed
	}
	raw = compact.Bytes() // protojson's spacing varies on purpose
	if !filepath.IsAbs(dir) {
		dir = DefaultCredentialDir
	}
	return []string{BindingsEnv + "=" + string(raw), CredentialDirEnv + "=" + dir}
}

// proto is b as the wire type of BindingsEnv.
func (b ToolBinding) proto() *hivev1.ToolBinding {
	out := &hivev1.ToolBinding{Tool: b.Tool, ToolAccountId: b.ToolAccountID}
	if src := b.CredentialSource; src != nil {
		out.CredentialSource = &hivev1.ToolCredentialSource{Kind: src.Kind, Ref: src.Ref}
	}
	return out
}

// toolCredential is where a tool's key file is, from its Hive binding or,
// without Hive, from the provider's fixed paths.
type toolCredential struct {
	Path string
	// AccountID is the binding's tool_account_id, "" without Hive.
	AccountID string
	// Hive reports that the credential comes from a binding: Path is then a
	// file with the plain key, not a bx config.
	Hive bool
}

// refName is Hive's credential_ref contract, also for tool bindings: a bare
// folder name.
var refName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// accountID is the allowlist for a tool_account_id put in the usage log line.
var accountID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// boundCredential finds the binding of tool in env. hive is false when the
// runner has no Hive (BindingsEnv unset): the caller then uses fixed paths.
// With Hive every failure is a CodeNoKey error, so the tool makes no request.
func boundCredential(env Env, tool string) (cred toolCredential, hive bool, e *Error) {
	raw := strings.TrimSpace(env.Getenv(BindingsEnv))
	if raw == "" {
		return toolCredential{}, false, nil
	}
	noKey := func(format string, a ...any) (toolCredential, bool, *Error) {
		return toolCredential{}, true, &Error{Code: CodeNoKey, Message: fmt.Sprintf(format, a...)}
	}
	var list hivev1.ListToolBindingsResponse
	// The parse error is not shown.
	if (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal([]byte(raw), &list) != nil {
		return noKey("the Hive tool bindings in %s are not readable; no request was made", BindingsEnv)
	}
	var b *hivev1.ToolBinding
	for _, c := range list.GetBindings() {
		if c.GetTool() == tool {
			b = c
			break
		}
	}
	if b == nil {
		return noKey("Hive grants this agent no %s tool account; ask for one to be granted", tool)
	}
	src := b.GetCredentialSource()
	if kind := src.GetKind(); kind != CredentialKindFile {
		return noKey("the %s tool account has a credential of kind %q, which this websearch does not know", tool, kind)
	}
	ref := src.GetRef()
	if len(ref) > 128 || !refName.MatchString(ref) || strings.Contains(ref, "..") {
		return noKey("the %s tool account's credential ref is not a bare name; refused", tool)
	}
	dir := env.Getenv(CredentialDirEnv)
	if !filepath.IsAbs(dir) {
		dir = DefaultCredentialDir
	}
	id := b.GetToolAccountId()
	if !accountID.MatchString(id) {
		id = ""
	}
	return toolCredential{Path: filepath.Join(dir, ref, CredentialFile), AccountID: id, Hive: true}, true, nil
}
