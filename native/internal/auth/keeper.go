// SPDX-License-Identifier: Apache-2.0

// Package auth is the ChatGPT plan keeper (adjutant-native --auth-keeper). It
// receives a ChatGPT sign-in through Hive, keeps it on a private drive, renews
// it, and publishes only the short-lived access token to a file that agent
// VMs read through a read-only share. The refresh token never leaves the
// keeper.
//
// The handover follows #workfort#810, #workfort#816, #workfort#818 and the Hive
// API under /v1/catalog/accounts/{account}/sign-in: the keeper opens a request
// with a new X25519 key, the WorkFort app signs the user in and posts the
// result encrypted with age, and the keeper collects, checks, saves and then
// reports it.
package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"filippo.io/age"

	"github.com/Work-Fort/Adjutant/native/internal/catalog"
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

const (
	minRefreshBackoff = 30 * time.Second
	maxRefreshBackoff = 15 * time.Minute
	// requestRenewMargin: a request is replaced this long before it expires.
	requestRenewMargin = 10 * time.Minute
	// MaxRequestTTL is the longest life of a request that Hive accepts.
	MaxRequestTTL = 48 * time.Hour
)

// Kinds of account that the keeper serves (the kind of Hive's account). An
// empty kind in saved state is ChatGPT: state of earlier versions has none.
const (
	KindChatGPT      = "openai-chatgpt"
	KindAnthropicAPI = "anthropic-api"
	KindGoogleAPI    = "google-api"
	KindOpenAICompat = "openai-compatible"
	KindXAIAPI       = "xai-api"
)

// servedKind reports whether the keeper serves accounts of kind.
func servedKind(kind string) bool {
	return kind == KindChatGPT || isAPIKind(kind)
}

// isAPIKind reports whether accounts of kind hold an API key, not a ChatGPT
// sign-in.
func isAPIKind(kind string) bool {
	switch kind {
	case KindAnthropicAPI, KindGoogleAPI, KindOpenAICompat, KindXAIAPI:
		return true
	}
	return false
}

// normKind gives the kind of saved state; "" is ChatGPT.
func normKind(kind string) string {
	if kind == "" {
		return KindChatGPT
	}
	return kind
}

// File names in the private state directory.
const (
	hostIDFile  = "host_id"
	requestFile = "request.json"
	signInFile  = "sign-in.json"
)

// SignInAPI is Hive's sign-in API for one account (hive.SignInClient).
type SignInAPI interface {
	PutRequest(ctx context.Context, r hive.SignInRequest) error
	GetSealed(ctx context.Context) (hive.SealedSignIn, bool, error)
	PutState(ctx context.Context, s hive.SignInState) error
}

// KeeperConfig configures a Keeper.
type KeeperConfig struct {
	// Account is the Hive account name, also the account_id of requests.
	Account string
	// OutputPath receives the access token alone, for agents.
	OutputPath string
	// StateDir is the private directory (0700) of the host ID, the open
	// request with its private key, and the sign-in.
	StateDir string

	Interval       time.Duration // Hive poll and renewal check (default 5s)
	ProbeInterval  time.Duration // ChatGPT access token checks (0 disables)
	RefreshLead    time.Duration // renew this long before expiry (default 5m)
	RefreshTimeout time.Duration // per token or Hive request (default 30s)
	RequestTTL     time.Duration // life of a request (default 24h, max 48h)
	OutputMode     os.FileMode   // mode of OutputPath (default 0600)

	Hive SignInAPI
	// HTTPClient calls the token endpoint (default http.DefaultClient).
	HTTPClient *http.Client
	TokenURL   string // default DefaultTokenURL
	Resource   string // default DefaultResource

	Now  func() time.Time
	Logf func(format string, args ...any)

	// CheckKey asks the provider whether it accepts an API key before it is
	// stored (default: read the provider's model list, see apikey.go).
	CheckKey func(ctx context.Context, kind, baseURL, key string) error

	// Set by Multi for one of its accounts; empty in single-account mode.
	kind    string         // the account's kind; "" = ChatGPT
	baseURL string         // the account's endpoint; "" = the provider's default
	name    string         // named in every log line
	hostID  string         // the host ID shared by all accounts
	out     output         // replaces OutputPath and OutputMode
	legacy  *legacyRequest // an open request of the single-account mode
}

// setDefaults fills in the optional settings.
func (cfg *KeeperConfig) setDefaults() error {
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Second
	}
	if cfg.RefreshLead <= 0 {
		cfg.RefreshLead = 5 * time.Minute
	}
	if cfg.RefreshTimeout <= 0 {
		cfg.RefreshTimeout = 30 * time.Second
	}
	if cfg.RequestTTL <= 0 {
		cfg.RequestTTL = 24 * time.Hour
	}
	if cfg.RequestTTL > MaxRequestTTL {
		return fmt.Errorf("the request lifetime %s is longer than the %s Hive accepts", cfg.RequestTTL, MaxRequestTTL)
	}
	if cfg.OutputMode == 0 {
		cfg.OutputMode = 0o600
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	if cfg.TokenURL == "" {
		cfg.TokenURL = DefaultTokenURL
	}
	if cfg.Resource == "" {
		cfg.Resource = DefaultResource
	}
	if cfg.CheckKey == nil {
		cfg.CheckKey = httpKeyCheck(cfg.HTTPClient)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	return nil
}

// output is where a keeper publishes its access token. Both calls return the
// path concerned and whether they changed anything.
type output interface {
	publish(token string, expires time.Time) (path string, written bool, err error)
	remove() (path string, removed bool, err error)
}

// fileOutput is the one output file of the single-account mode.
type fileOutput struct {
	path string
	mode os.FileMode
}

func (o fileOutput) publish(token string, _ time.Time) (string, bool, error) {
	written, err := writeIfChanged(o.path, []byte(token), o.mode)
	return o.path, written, err
}

func (o fileOutput) remove() (string, bool, error) {
	removed, err := removeFile(o.path)
	return o.path, removed, err
}

// pendingRequest is the open request, kept on the private drive with its
// private key until it is completed or replaced, also across restarts: Hive
// may still hold a delivery for it.
type pendingRequest struct {
	RequestID  string    `json:"request_id"`
	PrivateKey string    `json:"private_key"`
	PublicKey  string    `json:"public_key"`
	ExpiresAt  time.Time `json:"expires_at"`
	ClientID   string    `json:"client_id,omitempty"`
	Subject    string    `json:"subject,omitempty"`
	// Kind is the account's kind when the request was opened; "" = ChatGPT.
	Kind string `json:"kind,omitempty"`
}

// signIn is the kept ChatGPT sign-in.
type signIn struct {
	RequestID         string    `json:"request_id"`
	AccountID         string    `json:"account_id"`
	HostID            string    `json:"host_id"`
	ClientID          string    `json:"client_id"`
	Subject           string    `json:"subject"`
	AccessToken       string    `json:"access_token"`
	RefreshToken      string    `json:"refresh_token"`
	IDToken           string    `json:"id_token"`
	Scope             string    `json:"scope"`
	ExpiresAt         time.Time `json:"expires_at"`
	EarliestRefreshAt time.Time `json:"earliest_refresh_at,omitzero"`
	// Kind is the account's kind; "" = ChatGPT. An API key has the kind of
	// its account and none of the ChatGPT fields.
	Kind   string `json:"kind,omitempty"`
	APIKey string `json:"api_key,omitempty"`
	// ReportedConnected: Hive knows that RequestID is connected.
	ReportedConnected bool `json:"reported_connected"`
	// SignInRequired: OpenAI refused the refresh token for good. The record
	// stays for the client ID and subject of the next sign-in.
	SignInRequired         bool   `json:"sign_in_required,omitempty"`
	SignInRequiredReason   string `json:"sign_in_required_reason,omitempty"`
	ReportedSignInRequired bool   `json:"reported_sign_in_required,omitempty"`
}

// usable reports whether the sign-in can still give access tokens.
func (s *signIn) usable() bool { return s != nil && !s.SignInRequired }

// Keeper is the single writer of one account's ChatGPT sign-in on one host.
type Keeper struct {
	cfg    KeeperConfig
	hostID string

	request     *pendingRequest
	requestSent bool // Hive has k.request (this process sent it)
	signIn      *signIn
	unsaved     bool // k.signIn has changes the drive does not have yet
	resync      bool // Hive needs the state of k.signIn once more

	// Only with Multi; see refusal.go.
	refusal      refusalReport
	refusalShown bool // Hive may show the account as failed because of its folder

	backoff     time.Duration
	nextProbe   time.Time // per account, even across token rotations
	nextRefresh time.Time // earliest next renewal attempt after a failure

	lastLog map[string]string
	lock    *os.File

	cfgMu sync.Mutex // guards cfg.baseURL: Multi changes it, goroutines read it
}

// NewKeeper validates cfg, applies defaults, takes the lock of the state
// directory and loads the host ID, the open request and the sign-in.
func NewKeeper(cfg KeeperConfig) (*Keeper, error) {
	cfg.Account = strings.TrimSpace(cfg.Account)
	if cfg.Account == "" {
		return nil, errors.New("ADJUTANT_AUTH_KEEPER_ACCOUNT (the Hive account name) is required")
	}
	if strings.TrimSpace(cfg.OutputPath) == "" {
		return nil, errors.New("ADJUTANT_AUTH_KEEPER_CHATGPT_OUT (the access token file for agents) is required")
	}
	if strings.TrimSpace(cfg.StateDir) == "" {
		return nil, errors.New("the keeper state directory is required")
	}
	if cfg.Hive == nil {
		return nil, errors.New("HIVE_URL is required: the sign-in arrives through Hive")
	}
	out, err := filepath.Abs(cfg.OutputPath)
	if err != nil {
		return nil, err
	}
	state, err := filepath.Abs(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	if rel, err := filepath.Rel(state, out); err == nil && (rel == "." || !strings.HasPrefix(rel, "..")) {
		return nil, fmt.Errorf("the access token file %s must be outside the private state directory %s", out, state)
	}
	if rel, err := filepath.Rel(out, state); err == nil && (rel == "." || !strings.HasPrefix(rel, "..")) {
		return nil, fmt.Errorf("the private state directory %s must not be inside %s", state, out)
	}
	cfg.OutputPath, cfg.StateDir = out, state
	if err := cfg.setDefaults(); err != nil {
		return nil, err
	}
	cfg.out = fileOutput{path: cfg.OutputPath, mode: cfg.OutputMode}

	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	if err := os.Chmod(cfg.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod state dir: %w", err)
	}
	k := &Keeper{cfg: cfg, lastLog: map[string]string{}}
	if k.lock, err = lockDir(cfg.StateDir); err != nil {
		return nil, err
	}
	if err := k.load(); err != nil {
		k.Close()
		return nil, err
	}
	return k, nil
}

// newAccountKeeper returns the keeper of one account of a Multi, which holds
// the lock and has set the defaults of cfg. cfg.StateDir is the account's own.
func newAccountKeeper(cfg KeeperConfig) (*Keeper, error) {
	if err := mkdirPrivate(cfg.StateDir); err != nil {
		return nil, err
	}
	k := &Keeper{cfg: cfg, lastLog: map[string]string{}}
	if err := k.load(); err != nil {
		return nil, err
	}
	k.loadRefusal()
	return k, nil
}

// Close releases the lock of the state directory.
func (k *Keeper) Close() {
	if k.lock != nil {
		_ = k.lock.Close()
		k.lock = nil
	}
}

// HostID is the keeper's stable ext_agent_host_id.
func (k *Keeper) HostID() string { return k.hostID }

// accountKind is the kind of the keeper's account.
func (k *Keeper) accountKind() string { return normKind(k.cfg.kind) }

// api reports whether the account holds an API key.
func (k *Keeper) api() bool { return isAPIKind(k.accountKind()) }

func (k *Keeper) baseURL() string {
	k.cfgMu.Lock()
	defer k.cfgMu.Unlock()
	return k.cfg.baseURL
}

func (k *Keeper) setBaseURL(u string) {
	k.cfgMu.Lock()
	defer k.cfgMu.Unlock()
	k.cfg.baseURL = u
}

func (k *Keeper) path(name string) string { return filepath.Join(k.cfg.StateDir, name) }

// loadHostID reads the host ID kept in dir, or creates it.
func loadHostID(dir string) (id string, created bool, err error) {
	path := filepath.Join(dir, hostIDFile)
	data, err := os.ReadFile(path)
	id = strings.TrimSpace(string(data))
	switch {
	case err == nil && strings.HasPrefix(id, "urn:uuid:"):
		return id, false, nil
	case err == nil:
		return "", false, fmt.Errorf("%s holds no urn:uuid host ID", path)
	case !errors.Is(err, os.ErrNotExist):
		return "", false, fmt.Errorf("read host ID: %w", err)
	}
	if id, err = newUUID(); err != nil {
		return "", false, err
	}
	id = "urn:uuid:" + id
	if err := writeFileAtomic(path, []byte(id+"\n"), 0o600); err != nil {
		return "", false, fmt.Errorf("save host ID: %w", err)
	}
	return id, true, nil
}

func (k *Keeper) load() error {
	k.hostID = k.cfg.hostID
	if k.hostID == "" {
		id, created, err := loadHostID(k.cfg.StateDir)
		if err != nil {
			return err
		}
		if k.hostID = id; created {
			k.logf("created host ID %s", id)
		}
	}

	var s signIn
	found, err := loadJSON(k.path(signInFile), &s)
	if err != nil {
		// Never overwrite a sign-in that cannot be read: it may be the only
		// copy of the refresh token.
		return fmt.Errorf("read sign-in: %w", err)
	}
	if found {
		if s.HostID != k.hostID || s.AccountID != k.cfg.Account {
			return fmt.Errorf("the sign-in in %s is for another host or account", k.path(signInFile))
		}
		if normKind(s.Kind) == k.accountKind() {
			k.signIn = &s
		} else {
			// The account's kind changed in Hive: the credential of the
			// former kind is never published under the new one. It stays
			// on the drive until a new sign-in replaces it.
			k.logf("ignoring the saved credential of kind %s: the account is now of kind %s", normKind(s.Kind), k.accountKind())
		}
	}

	var r pendingRequest
	found, err = loadJSON(k.path(requestFile), &r)
	switch {
	case err != nil:
		k.logf("dropping unreadable open request: %v", err)
		_, _ = removeFile(k.path(requestFile))
	case found && k.signIn != nil && r.RequestID == k.signIn.RequestID && normKind(r.Kind) == k.accountKind():
		// The keeper stopped after saving this request's sign-in.
		_, _ = removeFile(k.path(requestFile))
	case found && normKind(r.Kind) != k.accountKind():
		k.logf("dropping the open request of kind %s: the account is now of kind %s", normKind(r.Kind), k.accountKind())
		_, _ = removeFile(k.path(requestFile))
	case found && r.RequestID != "" && r.PrivateKey != "":
		k.request = &r
	}
	return nil
}

// Run executes Step now and then every Interval until ctx ends.
func (k *Keeper) Run(ctx context.Context) error {
	defer k.Close()
	k.Step(ctx)
	ticker := time.NewTicker(k.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			k.Step(ctx)
		}
	}
}

// Step is one round: renew the sign-in when it is due, publish the access
// token, repeat reports that failed, and collect a delivery or open a request.
func (k *Keeper) Step(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	k.save()
	k.renew(ctx)
	k.publish()
	k.reportPending(ctx)
	k.handover(ctx)
}

func (k *Keeper) now() time.Time { return k.cfg.Now().UTC() }

// logf logs a message.
func (k *Keeper) logf(format string, args ...any) {
	if k.cfg.name != "" {
		format, args = "account %s: "+format, append([]any{k.cfg.name}, args...)
	}
	k.cfg.Logf("adjutant-native: auth-keeper: "+format, args...)
}

// logOnce logs a message unless the last one of its kind was the same.
func (k *Keeper) logOnce(kind, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if k.lastLog[kind] == msg {
		return
	}
	k.lastLog[kind] = msg
	k.logf("%s", msg)
}

func (k *Keeper) clearLog(kind string) { delete(k.lastLog, kind) }

// save writes the sign-in if it has unsaved changes. It reports success.
func (k *Keeper) save() bool {
	if !k.unsaved {
		return true
	}
	if k.signIn == nil {
		k.unsaved = false
		return true
	}
	if err := saveJSON(k.path(signInFile), k.signIn); err != nil {
		k.logOnce("save", "cannot save the sign-in (retrying): %v", err)
		return false
	}
	k.clearLog("save")
	k.unsaved = false
	return true
}

func (k *Keeper) changed() bool {
	k.unsaved = true
	return k.save()
}

// refreshDue reports whether the sign-in should be renewed now.
func (k *Keeper) refreshDue(now time.Time) bool {
	s := k.signIn
	if s.ExpiresAt.IsZero() {
		return true
	}
	if now.Before(s.ExpiresAt.Add(-k.cfg.RefreshLead)) {
		return false
	}
	// OpenAI may name an earliest renewal; it counts unless the token
	// expires before.
	if !s.EarliestRefreshAt.IsZero() && s.EarliestRefreshAt.Before(s.ExpiresAt) && now.Before(s.EarliestRefreshAt) {
		return false
	}
	return true
}

// probeRefused checks only the status of the models request. Neither a network
// failure nor a provider outage is evidence that the token was revoked.
func (k *Keeper) probeRefused(ctx context.Context, now time.Time) bool {
	if k.cfg.ProbeInterval <= 0 || now.Before(k.nextProbe) {
		return false
	}
	k.nextProbe = now.Add(k.cfg.ProbeInterval)
	token := k.signIn.AccessToken
	if token == "" || config.CheckPlanCredential(token) != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, k.cfg.RefreshTimeout)
	defer cancel()
	req, err := catalog.OpenAIModelsRequest(ctx, config.OpenAIChatGPTBaseURL, token)
	if err != nil {
		return false
	}
	client := *k.cfg.HTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusUnauthorized
}

func (k *Keeper) renew(ctx context.Context) {
	s := k.signIn
	now := k.now()
	if k.api() || !s.usable() || k.unsaved {
		return
	}
	if !k.nextRefresh.IsZero() && now.Before(k.nextRefresh) {
		return
	}
	if !k.refreshDue(now) {
		if !k.probeRefused(ctx, now) {
			return
		}
		k.logf("OpenAI refused the access token (HTTP 401); renewing early")
		now = k.now()
	}
	rctx, cancel := context.WithTimeout(ctx, k.cfg.RefreshTimeout)
	answer, err := refreshTokens(rctx, k.cfg.HTTPClient, k.cfg.TokenURL, k.cfg.Resource, s, now)
	cancel()
	if err != nil {
		var re *refreshError
		if errors.As(err, &re) && re.terminal {
			k.lose("OpenAI refused the refresh token (" + re.code + "); sign in again")
			return
		}
		if ctx.Err() != nil {
			return
		}
		if k.backoff <= 0 {
			k.backoff = minRefreshBackoff
		} else {
			k.backoff = min(2*k.backoff, maxRefreshBackoff)
		}
		k.nextRefresh = now.Add(k.backoff)
		k.logf("renewal failed (retrying in %s): %v", k.backoff, err)
		return
	}
	s.AccessToken = answer.accessToken
	if answer.refreshToken != "" {
		s.RefreshToken = answer.refreshToken
	}
	if answer.idToken != "" {
		s.IDToken = answer.idToken
	}
	if answer.scope != "" {
		s.Scope = answer.scope
	}
	s.ExpiresAt = answer.expiresAt
	s.EarliestRefreshAt = answer.earliestRefreshAt
	k.backoff, k.nextRefresh = 0, time.Time{}
	// The rotated refresh token is saved before the access token is
	// published: if it were lost, so would be the sign-in.
	if k.changed() {
		k.logf("renewed the sign-in (access token expires %s)", s.ExpiresAt.Format(time.RFC3339))
	}
}

// lose marks the sign-in as refused for good: agents get no token any more,
// and Hive shows that the user has to sign in again.
func (k *Keeper) lose(reason string) {
	s := k.signIn
	s.SignInRequired = true
	s.SignInRequiredReason = reason
	s.ReportedSignInRequired = false
	k.changed()
	k.removeOutput()
	k.logf("the sign-in is no longer valid: %s", reason)
}

// publish keeps the access token file in step with the sign-in: the access
// token alone while it is valid and saved, no file otherwise.
func (k *Keeper) publish() {
	s := k.signIn
	if k.unsaved {
		// Renewed tokens are published once they are saved.
		return
	}
	if k.api() {
		if !s.usable() || s.APIKey == "" {
			k.removeOutput()
			return
		}
		k.publishSecret(s.APIKey, neverExpires, "the API key")
		return
	}
	if !s.usable() || !k.now().Before(s.ExpiresAt) {
		k.removeOutput()
		return
	}
	k.publishSecret(s.AccessToken, s.ExpiresAt, "the access token")
}

// publishSecret writes the secret that agents read.
func (k *Keeper) publishSecret(secret string, expires time.Time, what string) {
	path, written, err := k.cfg.out.publish(secret, expires)
	if err != nil {
		k.logOnce("publish", "cannot publish %s to %s: %v", what, path, err)
		return
	}
	k.clearLog("publish")
	if written {
		k.logf("published %s to %s", what, path)
	}
}

func (k *Keeper) removeOutput() {
	path, removed, err := k.cfg.out.remove()
	if err != nil {
		k.logOnce("publish", "cannot remove %s: %v", path, err)
		return
	}
	if removed {
		k.logf("removed the credential file %s: no valid sign-in", path)
	}
}

// putState sends a report to Hive. done is true when it needs no repetition:
// accepted, or refused for good (such as a report for a request Hive no
// longer has).
func (k *Keeper) putState(ctx context.Context, st hive.SignInState) (done bool) {
	hctx, cancel := context.WithTimeout(ctx, k.cfg.RefreshTimeout)
	err := k.cfg.Hive.PutState(hctx, st)
	cancel()
	if err == nil {
		k.clearLog("state")
		k.refusalReplaced()
		return true
	}
	if permanent(err) {
		k.logf("Hive refused the %s report: %v", st.State, err)
		return true
	}
	k.logOnce("state", "cannot report %s to Hive (retrying): %v", st.State, err)
	return false
}

// permanent reports whether Hive refused a call for a reason that a
// repetition does not change.
func permanent(err error) bool {
	var se *hive.StatusError
	if !errors.As(err, &se) {
		return false
	}
	switch se.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusRequestTimeout:
		return false
	}
	return se.Status >= 400 && se.Status < 500
}

// reportPending repeats the reports of the sign-in that Hive has not taken yet.
func (k *Keeper) reportPending(ctx context.Context) {
	s := k.signIn
	switch {
	case s == nil:
		if k.refusalShown && k.putState(ctx, hive.SignInState{State: hive.SignInRequired}) {
			k.refusalReplaced()
		}
	case s.SignInRequired && !s.ReportedSignInRequired:
		if k.putState(ctx, hive.SignInState{State: hive.SignInRequired, Connected: false, Reason: s.SignInRequiredReason}) {
			s.ReportedSignInRequired = true
			k.changed()
		}
	case !s.SignInRequired && !s.ReportedConnected:
		k.reportConnected(ctx)
	case k.resync || k.refusalShown:
		// Without a request ID: the request of this sign-in is long closed.
		st := hive.SignInState{State: hive.SignInConnected, Connected: true}
		if s.SignInRequired {
			st = hive.SignInState{State: hive.SignInRequired, Reason: s.SignInRequiredReason}
		}
		if k.putState(ctx, st) {
			k.resync = false
			k.refusalReplaced()
		}
	}
}

// resume continues after a time in which Hive did not list the account. It may
// be a new account of the same name, so Hive gets the state and the open
// request again.
func (k *Keeper) resume() {
	k.requestSent = false
	k.resync = k.signIn != nil
}

// lostByHive repeats the reports when Hive says that the account has no
// working sign-in although it has taken the report of one.
func (k *Keeper) lostByHive() {
	if k.signIn.usable() && k.signIn.ReportedConnected {
		k.resume()
	}
}

func (k *Keeper) reportConnected(ctx context.Context) bool {
	s := k.signIn
	if !k.putState(ctx, hive.SignInState{State: hive.SignInConnected, Connected: true, Reason: "", RequestID: s.RequestID}) {
		return false
	}
	s.ReportedConnected = true
	k.changed()
	return true
}

// handover collects a delivery and keeps a request open. Hive drops a waiting
// delivery when the request is replaced, so it always looks first.
func (k *Keeper) handover(ctx context.Context) {
	hctx, cancel := context.WithTimeout(ctx, k.cfg.RefreshTimeout)
	sealed, found, err := k.cfg.Hive.GetSealed(hctx)
	cancel()
	if err != nil {
		k.logOnce("hive", "cannot read deliveries from Hive: %v", err)
		return
	}
	k.clearLog("hive")
	if found && !k.receive(ctx, sealed) {
		return
	}
	k.ensureRequest(ctx)
}

// receive handles a delivery. It returns false when the delivery must stay in
// Hive for now: then no request is replaced in this round.
func (k *Keeper) receive(ctx context.Context, sealed hive.SealedSignIn) bool {
	now := k.now()
	if s := k.signIn; s != nil && sealed.RequestID == s.RequestID {
		// Saved before, but the report did not arrive: report again; the
		// tokens may have been renewed since and are not imported again.
		if s.SignInRequired {
			return k.putState(ctx, hive.SignInState{State: hive.SignInRequired, Connected: false, Reason: s.SignInRequiredReason, RequestID: s.RequestID})
		}
		return k.reportConnected(ctx)
	}
	req := k.request
	legacy := k.cfg.legacy.get(sealed.RequestID)
	if legacy != nil {
		// The single-account mode opened this request and did not note its
		// account: it is the one whose delivery the request opens.
		if _, err := openDelivery(sealed.Sealed, legacy, k.cfg.Account, k.hostID); err == nil {
			req = legacy
		}
	}
	if req == nil || sealed.RequestID != req.RequestID {
		// Not the request this keeper has open; Hive must get ours again.
		k.requestSent = false
		return k.fail(ctx, sealed.RequestID, "the delivery is for a request that is not open", false)
	}
	if !now.Before(req.ExpiresAt) {
		return k.fail(ctx, sealed.RequestID, "the request has expired", true)
	}
	var fresh *signIn
	var err error
	if k.api() {
		fresh, err = openAPIKeyDelivery(sealed.Sealed, req, k.cfg.Account, k.hostID, k.accountKind())
	} else {
		fresh, err = openDelivery(sealed.Sealed, req, k.cfg.Account, k.hostID)
	}
	if err != nil {
		var de *deliveryError
		if !errors.As(err, &de) {
			k.logf("cannot open the delivery: %v", err)
			return k.fail(ctx, sealed.RequestID, "the keeper cannot open the delivery", true)
		}
		return k.fail(ctx, sealed.RequestID, de.reason, true)
	}
	if k.api() {
		// The old key stays in use until the new one is checked and stored.
		reason, retry := k.checkAPIKey(ctx, fresh.APIKey)
		if retry {
			return false
		}
		if reason != "" {
			return k.fail(ctx, sealed.RequestID, reason, true)
		}
	}
	if old := k.signIn; old != nil && old.Subject != "" && fresh.Subject != old.Subject {
		return k.fail(ctx, sealed.RequestID, "signed in with another ChatGPT account; use another Hive account for it", true)
	}

	// Save first, then report: after a crash in between, the same delivery
	// is recognised by its request ID.
	prev, prevUnsaved := k.signIn, k.unsaved
	k.signIn = fresh
	if !k.changed() {
		k.signIn, k.unsaved = prev, prevUnsaved
		return false
	}
	k.backoff, k.nextRefresh = 0, time.Time{}
	if k.api() {
		k.logf("saved the API key from request %s", fresh.RequestID)
	} else {
		k.logf("saved the sign-in from request %s (access token expires %s)", fresh.RequestID, fresh.ExpiresAt.Format(time.RFC3339))
	}
	k.publish()
	k.request, k.requestSent = nil, false
	if _, err := removeFile(k.path(requestFile)); err != nil {
		k.logf("cannot remove the completed request: %v", err)
	}
	if req == legacy {
		k.cfg.legacy.drop()
	}
	return k.reportConnected(ctx)
}

// fail reports a refused delivery. The kept sign-in stays as it is, and so
// does connected. With rotate, the request is replaced by a new one with a new
// key.
func (k *Keeper) fail(ctx context.Context, requestID, reason string, rotate bool) bool {
	k.logOnce("delivery", "refused the delivery for request %s: %s", requestID, reason)
	// Keep the request open until the report is accepted: the delivery stays
	// waiting in Hive, so a retry opens it again and reports the same reason.
	if !k.putState(ctx, hive.SignInState{State: hive.SignInFailed, Connected: k.signIn.usable(), Reason: reason, RequestID: requestID}) {
		return false
	}
	if rotate {
		k.request, k.requestSent = nil, false
		if _, err := removeFile(k.path(requestFile)); err != nil {
			k.logf("cannot remove the refused request: %v", err)
		}
	}
	return true
}

// ensureRequest keeps one request open in Hive: it opens a new one when there
// is none or the open one is about to expire, and sends the open one again
// after a restart.
func (k *Keeper) ensureRequest(ctx context.Context) {
	now := k.now()
	margin := min(requestRenewMargin, k.cfg.RequestTTL/2)
	if k.request != nil && now.Before(k.request.ExpiresAt.Add(-margin)) {
		if !k.requestSent {
			k.sendRequest(ctx)
		}
		return
	}
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		k.logOnce("request", "cannot create a key pair: %v", err)
		return
	}
	id, err := newUUID()
	if err != nil {
		k.logOnce("request", "cannot create a request ID: %v", err)
		return
	}
	req := &pendingRequest{
		RequestID:  id,
		PrivateKey: identity.String(),
		PublicKey:  identity.Recipient().String(),
		ExpiresAt:  now.Add(k.cfg.RequestTTL).Truncate(time.Second),
		Kind:       k.cfg.kind,
	}
	if s := k.signIn; s != nil && !k.api() {
		req.ClientID, req.Subject = s.ClientID, s.Subject
	}
	// The private key is on the drive before Hive knows the request.
	if err := saveJSON(k.path(requestFile), req); err != nil {
		k.logOnce("request", "cannot save the new request: %v", err)
		return
	}
	k.request, k.requestSent = req, false
	k.sendRequest(ctx)
}

func (k *Keeper) sendRequest(ctx context.Context) {
	r := k.request
	hctx, cancel := context.WithTimeout(ctx, k.cfg.RefreshTimeout)
	err := k.cfg.Hive.PutRequest(hctx, hive.SignInRequest{
		Version:   1,
		RequestID: r.RequestID,
		AccountID: k.cfg.Account,
		PublicKey: r.PublicKey,
		HostID:    k.hostID,
		ExpiresAt: r.ExpiresAt.UTC().Format(time.RFC3339),
		ClientID:  r.ClientID,
		Subject:   r.Subject,
	})
	cancel()
	if err != nil {
		if permanent(err) {
			// Such as a request ID Hive will not take again: next round
			// opens a new one.
			k.logf("Hive refused request %s: %v", r.RequestID, err)
			k.request, k.requestSent = nil, false
			_, _ = removeFile(k.path(requestFile))
			return
		}
		k.logOnce("request", "cannot open request %s in Hive (retrying): %v", r.RequestID, err)
		return
	}
	k.clearLog("request")
	k.requestSent = true
	k.logf("opened sign-in request %s (expires %s)", r.RequestID, r.ExpiresAt.Format(time.RFC3339))
}

// newUUID returns a random (version 4) UUID.
func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
