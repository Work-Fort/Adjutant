// SPDX-License-Identifier: Apache-2.0

// Package combineread reads exact revisions of repositories over Combine's
// revision API (Work-Fort/Proto combine/v1/revision_read.proto), and offers
// that to a session as typed tools. It starts no process and touches no local
// file, so a process that hosts several Forts can use it.
//
// A revision is a repository ID with a commit ID, both from ResolveRevision.
// Listing and reading always send both. When Combine no longer has them, the
// call fails: nothing here resolves a name or ref again by itself.
package combineread

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	combinev1 "github.com/Work-Fort/Proto/gen/go/workfort/combine/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"
)

const (
	// DefaultMaxBytes and MaxBytes bound the window of one file read.
	DefaultMaxBytes = 64 << 10
	MaxBytes        = 256 << 10

	requestTimeout = 30 * time.Second
	// maxResponseBytes fits a page of 500 entries with the longest paths.
	maxResponseBytes = 16 << 20
)

var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Config is how one session reaches Combine.
type Config struct {
	// URL is Combine's base URL.
	URL string
	// TLS has the client certificate and roots for mTLS. Nil: Go's defaults.
	TLS *tls.Config
	// Token returns the session's bearer token for each request, so that a
	// renewed one is picked up. Nil: no token.
	Token func(context.Context) (string, error)
}

// Client calls Combine with the credentials of one session.
type Client struct {
	base  string
	token func(context.Context) (string, error)
	http  *http.Client
}

// New returns a Client for c.
func New(c Config) (*Client, error) {
	u, err := url.Parse(c.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("combine: invalid URL")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if c.TLS != nil {
		transport.TLSClientConfig = c.TLS.Clone()
	}
	return &Client{
		base:  strings.TrimRight(u.String(), "/"),
		token: c.Token,
		http: &http.Client{
			Transport: transport,
			Timeout:   requestTimeout,
			// A redirect could lead to another repository or host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// StatusError is a refusal by Combine.
type StatusError struct {
	Status int
	Code   string // ApiError.code, such as "not_found"
	Detail string
}

func (e *StatusError) Error() string {
	msg := fmt.Sprintf("combine: %d", e.Status)
	if e.Code != "" {
		msg += " " + e.Code
	}
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

// ResolveRevision asks which commit a ref points to now. An empty ref means
// the default branch.
func (c *Client) ResolveRevision(ctx context.Context, req *combinev1.ResolveRevisionRequest) (*combinev1.ResolveRevisionResponse, error) {
	q := url.Values{}
	if req.GetRef() != "" {
		q.Set("ref", req.GetRef())
	}
	resp := &combinev1.ResolveRevisionResponse{}
	if err := c.get(ctx, req.GetRepo(), "resolve", q, resp); err != nil {
		return nil, err
	}
	if resp.GetRepoId() == "" || !commitSHA.MatchString(resp.GetCommitSha()) {
		return nil, errors.New("combine: the answer has no repo_id and commit_sha to pin")
	}
	return resp, nil
}

// ListRevisionTree lists one page of a directory of a pinned revision.
func (c *Client) ListRevisionTree(ctx context.Context, req *combinev1.ListRevisionTreeRequest) (*combinev1.ListRevisionTreeResponse, error) {
	q, err := pinnedQuery(req)
	if err != nil {
		return nil, err
	}
	if req.GetLimit() < 0 {
		return nil, errors.New("limit must not be negative")
	}
	if req.GetLimit() > 0 {
		q.Set("limit", strconv.Itoa(int(req.GetLimit())))
	}
	if req.GetPageToken() != "" {
		q.Set("page_token", req.GetPageToken())
	}
	resp := &combinev1.ListRevisionTreeResponse{}
	if err := c.get(ctx, req.GetRepo(), req.GetCommitSha()+"/tree", q, resp); err != nil {
		return nil, err
	}
	if err := checkPin(req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// ReadRevisionFile reads one window of a file of a pinned revision. MaxBytes
// 0 means DefaultMaxBytes; more than MaxBytes means MaxBytes.
func (c *Client) ReadRevisionFile(ctx context.Context, req *combinev1.ReadRevisionFileRequest) (*combinev1.ReadRevisionFileResponse, error) {
	q, err := pinnedQuery(req)
	if err != nil {
		return nil, err
	}
	if req.GetPath() == "" && len(req.GetPathBytes()) == 0 {
		return nil, errors.New("path or path_bytes is required")
	}
	if req.GetOffsetBytes() < 0 || req.GetMaxBytes() < 0 {
		return nil, errors.New("offset_bytes and max_bytes must not be negative")
	}
	size := int(req.GetMaxBytes())
	if size == 0 {
		size = DefaultMaxBytes
	}
	size = min(size, MaxBytes)
	q.Set("offset_bytes", strconv.FormatInt(req.GetOffsetBytes(), 10))
	q.Set("max_bytes", strconv.Itoa(size))
	resp := &combinev1.ReadRevisionFileResponse{}
	if err := c.get(ctx, req.GetRepo(), req.GetCommitSha()+"/file", q, resp); err != nil {
		return nil, err
	}
	if err := checkPin(req, resp); err != nil {
		return nil, err
	}
	n := len(resp.GetContent())
	if resp.GetOffsetBytes() != req.GetOffsetBytes() || n > size || n == 0 && !resp.GetEof() {
		return nil, errors.New("combine: the answer is not the window that was asked for")
	}
	return resp, nil
}

// pinned is what both requests and answers about a revision have.
type pinned interface {
	GetRepoId() string
	GetCommitSha() string
	GetPath() string
	GetPathBytes() []byte
}

// pinnedQuery starts the query of a call about a pinned revision. It has path
// or path_bytes, never both keys.
func pinnedQuery(req pinned) (url.Values, error) {
	if req.GetRepoId() == "" {
		return nil, errors.New("repo_id is required: take it from the resolved revision")
	}
	if !commitSHA.MatchString(req.GetCommitSha()) {
		return nil, errors.New("commit_sha must be a full commit ID of 40 lowercase hex digits, not a ref")
	}
	q := url.Values{"repo_id": {req.GetRepoId()}}
	switch path, raw := req.GetPath(), req.GetPathBytes(); {
	case path != "" && len(raw) > 0:
		return nil, errors.New("give either path or path_bytes, not both")
	case len(raw) > 0:
		q.Set("path_bytes", base64.RawURLEncoding.EncodeToString(raw))
	case !utf8.ValidString(path):
		return nil, errors.New("path is not valid UTF-8: use path_bytes")
	case path != "":
		q.Set("path", path)
	}
	return q, nil
}

// checkPin refuses an answer about another revision than the pinned one.
func checkPin(req, resp pinned) error {
	if resp.GetRepoId() != req.GetRepoId() || resp.GetCommitSha() != req.GetCommitSha() {
		return errors.New("combine: the answer is for another revision than the pinned one")
	}
	return nil
}

func (c *Client) get(ctx context.Context, repo, route string, q url.Values, into proto.Message) error {
	// A repository name may have slashes, but must not lead to another route.
	segments := strings.Split(repo, "/")
	for i, s := range segments {
		if s == "" || s == "." || s == ".." {
			return errors.New("repo is not a repository name")
		}
		segments[i] = url.PathEscape(s)
	}
	target := c.base + "/api/v1/repos/" + strings.Join(segments, "/") + "/revisions/" + route
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return errors.New("combine: invalid request")
	}
	req.Header.Set("Accept", "application/json")
	if c.token != nil {
		token, err := c.token(ctx)
		if err != nil {
			return fmt.Errorf("combine: credentials: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("combine: %w", redact(err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("combine: %w", redact(err))
	}
	if resp.StatusCode != http.StatusOK {
		var e combinev1.ApiError
		if wire.Unmarshal(data, &e) != nil {
			return &StatusError{Status: resp.StatusCode}
		}
		return &StatusError{Status: resp.StatusCode, Code: e.GetCode(), Detail: e.GetError()}
	}
	if len(data) > maxResponseBytes {
		return errors.New("combine: the answer is too large")
	}
	if err := wire.Unmarshal(data, into); err != nil {
		return errors.New("combine: the answer does not decode")
	}
	return nil
}

// redact drops the URL from transport errors, so host names stay out of the
// conversation and logs.
func redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
