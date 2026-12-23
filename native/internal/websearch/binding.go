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
	// CredentialDirEnv is the folder where the credential files that a
	// binding of kind "file" names are mounted read-only, one file per bare
	// ref. Unset or not absolute: DefaultCredentialDir.
	CredentialDirEnv = "ADJUTANT_TOOL_CREDENTIALS_DIR"
	// DefaultCredentialDir is the default of CredentialDirEnv, the runner's
	// secrets folder (ADJUTANT_SECRETS_DIR).
	DefaultCredentialDir = "/run/secrets"
	// CredentialKindFile is the only kind of credential_source known today.
	CredentialKindFile = "file"
)

// BindingsEnviron is the environment that hands bindings to the tools:
// nothing without Hive, else BindingsEnv and CredentialDirEnv. dir is the
// runner's secrets folder ("" = DefaultCredentialDir).
func BindingsEnviron(hive bool, bindings []*hivev1.ToolBinding, dir string) []string {
	if !hive {
		return nil
	}
	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(&hivev1.ListToolBindingsResponse{Bindings: bindings})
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

// toolCredential is where a tool's key file is, from its Hive binding or,
// without Hive, from the provider's fixed paths.
type toolCredential struct {
	Path string
	// AccountID is the binding's tool_account_id, "" without Hive.
	AccountID string
	// Hive reports that the credential comes from a binding.
	Hive bool
}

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
	if ref == "" || ref == "." || strings.ContainsAny(ref, `/\`+"\x00") || strings.Contains(ref, "..") {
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
	return toolCredential{Path: filepath.Join(dir, ref), AccountID: id, Hive: true}, true, nil
}
