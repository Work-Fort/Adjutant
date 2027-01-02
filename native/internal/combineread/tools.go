// SPDX-License-Identifier: Apache-2.0

package combineread

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	combinev1 "github.com/Work-Fort/Proto/gen/go/workfort/combine/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

const (
	pathText      = "Path from the top of the repository, with / between names. A backslash is an ordinary character."
	pathBytesText = "Instead of path: the exact path as base64, as given by repo_list_tree or repo_search for a name that is not valid UTF-8"
)

// RegisterTools adds repo_resolve_revision, repo_list_tree, repo_read_file and
// repo_search to registry. They read with the credentials of client.
func RegisterTools(registry *loop.ToolRegistry, client *Client) error {
	if client == nil {
		return errors.New("register repository tools: no client")
	}
	return errors.Join(
		registry.Register(tool("repo_resolve_revision",
			"Resolve a branch, tag or commit of a repository to an immutable revision. Use the repo_id and commit_sha of the answer in repo_search, repo_list_tree and repo_read_file.",
			map[string]any{
				"repo": property("string", "Repository name"),
				"ref":  property("string", "Branch, tag or full commit ID; the default branch if left out"),
			}, "repo"), client.resolveTool),
		registry.Register(tool("repo_list_tree",
			"List one directory of a resolved revision. When the answer has next_page_token, pass it as page_token for the next page. An entry has path_bytes only if its path is not exact as text.",
			pinnedProperties(map[string]any{
				"path":       property("string", pathText+" The top directory if left out."),
				"path_bytes": property("string", pathBytesText),
				"limit":      property("integer", "Entries per page, at most 500 (default 200)"),
				"page_token": property("string", "next_page_token of the previous page"),
			}), "repo", "repo_id", "commit_sha"), client.listTool),
		registry.Register(tool("repo_read_file",
			"Read a part of a text file of a resolved revision. When eof is false, continue with offset_bytes set to next_offset_bytes. For a binary file only its metadata is returned.",
			pinnedProperties(map[string]any{
				"path":         property("string", pathText),
				"path_bytes":   property("string", pathBytesText),
				"offset_bytes": property("integer", "Byte to start at (default 0)"),
				"max_bytes":    property("integer", "Bytes to read, at most 262144 (default 65536)"),
			}), "repo", "repo_id", "commit_sha"), client.readTool),
		registry.Register(tool("repo_search",
			"Find the lines that contain a text in the files of a resolved revision. Binary files are not searched. When the answer has next_page_token, pass it as page_token with the same query, path_prefix and case_sensitive for the next page. "+
				"truncated means that the search stopped at a limit or left out a large file, so matches can be missing: no matches then does not mean that there are none. A match has path_bytes only if its path is not exact as text.",
			pinnedProperties(map[string]any{
				"query":          property("string", "Literal text within one line, at most 256 bytes. Never a pattern."),
				"path_prefix":    property("string", "Only files whose path from the top of the repository starts with this, such as docs/ for that directory"),
				"case_sensitive": property("boolean", "Whether upper and lower case differ (default false)"),
				"limit":          property("integer", fmt.Sprintf("Matches per page, at most %d (default %d)", MaxSearchLimit, DefaultSearchLimit)),
				"page_token":     property("string", "next_page_token of the previous page"),
			}), "repo", "repo_id", "commit_sha", "query"), client.searchTool),
	)
}

func tool(name, description string, properties map[string]any, required ...string) llm.Tool {
	return llm.Tool{Type: "function", Function: llm.ToolFunction{
		Name:        name,
		Description: description,
		Parameters:  map[string]any{"type": "object", "properties": properties, "required": required},
	}}
}

func property(kind, description string) map[string]any {
	return map[string]any{"type": kind, "description": description}
}

func pinnedProperties(p map[string]any) map[string]any {
	p["repo"] = property("string", "Repository name")
	p["repo_id"] = property("string", "repo_id from repo_resolve_revision")
	p["commit_sha"] = property("string", "commit_sha from repo_resolve_revision")
	return p
}

func (c *Client) resolveTool(ctx context.Context, arguments string) llm.Message {
	req := &combinev1.ResolveRevisionRequest{}
	if err := wire.Unmarshal([]byte(arguments), req); err != nil {
		return badArguments("repo_resolve_revision", err)
	}
	resp, err := c.ResolveRevision(ctx, req)
	if err != nil {
		return failed(err)
	}
	return encoded(resp)
}

func (c *Client) listTool(ctx context.Context, arguments string) llm.Message {
	req := &combinev1.ListRevisionTreeRequest{}
	if err := wire.Unmarshal([]byte(arguments), req); err != nil {
		return badArguments("repo_list_tree", err)
	}
	resp, err := c.ListRevisionTree(ctx, req)
	if err != nil {
		return failedPinned(err)
	}
	// Leave out what repeats the path.
	resp.PathBytes = unlessExact(resp.GetPath(), resp.GetPathBytes())
	for _, e := range resp.GetEntries() {
		e.PathBytes = unlessExact(e.GetPath(), e.GetPathBytes())
		e.Name, e.NameBytes = "", nil
	}
	return encoded(resp)
}

// unlessExact is raw, or nil if text says the same.
func unlessExact(text string, raw []byte) []byte {
	if text == string(raw) {
		return nil
	}
	return raw
}

func (c *Client) readTool(ctx context.Context, arguments string) llm.Message {
	req := &combinev1.ReadRevisionFileRequest{}
	if err := wire.Unmarshal([]byte(arguments), req); err != nil {
		return badArguments("repo_read_file", err)
	}
	// A smaller window might not hold one character.
	if n := req.GetMaxBytes(); n > 0 && n < utf8.UTFMax {
		req.MaxBytes = utf8.UTFMax
	}
	resp, err := c.ReadRevisionFile(ctx, req)
	if err != nil {
		return failedPinned(err)
	}
	return llm.Message{Content: renderFile(resp)}
}

func (c *Client) searchTool(ctx context.Context, arguments string) llm.Message {
	var req SearchRevisionRequest
	d := json.NewDecoder(strings.NewReader(arguments))
	// A search without a filter that was asked for would mislead.
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil {
		return badArguments("repo_search", err)
	}
	resp, err := c.SearchRevision(ctx, req)
	if err != nil {
		return failedPinned(err)
	}
	for _, match := range resp.GetMatches() {
		match.PathBytes = unlessExact(match.GetPath(), match.GetPathBytes())
	}
	m := encoded(resp)
	if resp.GetTruncated() {
		m.Content += "\nThis is a partial search: matches can be missing, also if none are listed."
		if resp.GetNextPageToken() != "" {
			m.Content += " Continue with page_token."
		} else {
			m.Content += " A narrower path_prefix may cover more; read large files with repo_read_file."
		}
	}
	return m
}

// renderFile is a header of "key: value" lines and, for a text file, an empty
// line and the text. Offsets count the bytes of the file.
func renderFile(f *combinev1.ReadRevisionFileResponse) string {
	var b strings.Builder
	fmt.Fprintf(&b, "repo_id: %s\ncommit_sha: %s\npath: %q\n", f.GetRepoId(), f.GetCommitSha(), f.GetPath())
	fmt.Fprintf(&b, "blob_oid: %s\ntotal_size_bytes: %d\nis_binary: %t\n", f.GetBlobOid(), f.GetTotalSizeBytes(), f.GetIsBinary())
	if f.GetIsBinary() {
		return b.String()
	}
	content := f.GetContent()
	if !f.GetEof() {
		content = trimPartialRune(content)
	}
	fmt.Fprintf(&b, "offset_bytes: %d\nnext_offset_bytes: %d\neof: %t\n", f.GetOffsetBytes(), f.GetOffsetBytes()+int64(len(content)), f.GetEof())
	if !utf8.Valid(content) {
		b.WriteString("invalid_utf8: true (shown as \uFFFD)\n")
	}
	b.WriteByte('\n')
	b.WriteString(strings.ToValidUTF8(string(content), "\uFFFD"))
	return b.String()
}

// trimPartialRune drops the start of a character at the end of b whose other
// bytes are in the next window. It never drops everything, so that a reader
// always gets further.
func trimPartialRune(b []byte) []byte {
	for i := len(b) - 1; i > 0 && i > len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}
			break
		}
	}
	return b
}

func encoded(m proto.Message) llm.Message {
	data, err := wire.Marshal(m)
	if err != nil {
		return failed(err)
	}
	return llm.Message{Content: string(data)}
}

func badArguments(name string, err error) llm.Message {
	return llm.Message{Content: fmt.Sprintf("error: invalid %s arguments: %v", name, err)}
}

func failed(err error) llm.Message {
	return llm.Message{Content: "error: " + err.Error()}
}

// failedPinned is failed for a call about a pinned revision.
func failedPinned(err error) llm.Message {
	m := failed(err)
	var status *StatusError
	if !errors.As(err, &status) {
		return m
	}
	switch {
	case status.Status == http.StatusForbidden:
		m.Content += "\nYou may not read this repository (any more)."
	case status.Status == http.StatusNotFound && status.Code != "path_not_found":
		m.Content += "\nThis repo_id and commit_sha can't be read (any more). The repository name may now belong to another repository, so a newly resolved revision may have other content."
	}
	return m
}
