// SPDX-License-Identifier: Apache-2.0

package signin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/auth"
	"github.com/Work-Fort/Adjutant/acp/internal/login"
)

// Kinds that the keeper serves.
const (
	KindClaude      = string(login.KindClaude)
	KindAntigravity = string(login.KindAntigravity)
	KindCopilot     = string(login.KindCopilot)
	KindGrok        = string(login.KindGrok)
)

// ServedKinds lists the kinds of account that the keeper serves, for a
// manifest that tells which sign-ins a stack offers.
func ServedKinds() []string { return []string{KindClaude, KindAntigravity, KindCopilot, KindGrok} }

func servedKind(kind string) bool { return slices.Contains(ServedKinds(), kind) }

const (
	defaultPoll          = 5 * time.Second
	defaultRenew         = 15 * time.Second
	defaultLinkTimeout   = 40 * time.Second
	defaultRequestTTL    = 15 * time.Minute
	defaultResultTimeout = 2 * time.Minute
	defaultRetryDelay    = 2 * time.Second
	defaultMaxLogins     = 3

	// signInRetention is how long the private sign-in of an account that Hive
	// no longer lists is kept.
	signInRetention = time.Hour

	stateSubdir  = "signin"
	accountsFile = "accounts.json"
	hostIDFile   = "host-id"
	markerFile   = "login.json"
	reportsFile  = "reports.json"
	claudeCreds  = ".credentials.json"
	agyToken     = "antigravity-oauth-token"
	copilotToken = "github-token" // the file the runner reads (config.copilotCredential)
	grokAuth     = "auth.json"    // likewise (config.GrokAuthName)
)

var refPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

func validName(s string) bool { return len(s) <= 128 && refPattern.MatchString(s) }

// Config configures a Keeper.
type Config struct {
	API      API
	ShareDir string // <share>/<credential_ref>/ receives the sign-ins
	StateDir string // private; the keeper uses <StateDir>/signin

	// The Bin fields are explicit paths to the unmodified programs.
	// When empty, the program is looked up each time it is needed (a
	// sign-in or a renewal): <ToolsDir>/bin/<name>, then PATH.
	ClaudeBin  string
	AgyBin     string
	CopilotBin string
	GrokBin    string
	ToolsDir   string
	// ClaudeRefreshArgs and RefreshFunc are those of auth.KeeperConfig.
	ClaudeRefreshArgs []string
	RefreshFunc       auth.RefreshFunc
	RefreshLead       time.Duration
	RefreshTimeout    time.Duration

	OutputMode    os.FileMode // of the files on the share (default 0600)
	PollInterval  time.Duration
	RenewInterval time.Duration
	LinkTimeout   time.Duration
	RequestTTL    time.Duration
	ResultTimeout time.Duration
	LoginTimeout  time.Duration
	RetryDelay    time.Duration
	MaxLogins     int
	Now           func() time.Time
	Logf          func(format string, args ...any)
}

type knownAccount struct {
	Kind          string `json:"kind"`
	CredentialRef string `json:"credential_ref"`
	// Owned: the keeper wrote the file in the account's share folder.
	Owned bool `json:"owned,omitempty"`
	// MissingSince is the first clear answer of Hive without the account.
	MissingSince time.Time `json:"missing_since,omitzero"`
}

type acct struct {
	name, kind, ref string
	// mu covers a renewal and the replacement of the kept sign-in, so a
	// renewal of the old sign-in never overwrites the new one. An account
	// that replaces another of the same name shares its lock.
	mu *sync.Mutex
	// The rest is covered by Keeper.mu.
	listedConnected bool
	owned           bool // the keeper wrote the file on the share
	renewBad        bool // the kept access token has expired and renewing fails
	renewReported   bool // Hive was told about renewBad
	checked         bool // the kept sign-in has been looked at since the start
	synced          bool // renewReported is known to match what Hive shows
	cancelRenew     context.CancelFunc
}

func newAcct(name, kind, ref string, mu *sync.Mutex) *acct {
	if mu == nil {
		mu = new(sync.Mutex)
	}
	return &acct{name: name, kind: kind, ref: ref, mu: mu}
}

type loginRun struct {
	startID string
	cancel  context.CancelFunc
	done    chan struct{}
}

// Keeper serves the sign-ins of the accounts that Hive lists for it.
type Keeper struct {
	cfg    Config
	dir    string // <StateDir>/signin
	hostID string

	mu      sync.Mutex
	root    context.Context
	accts   map[string]*acct
	gone    map[string]knownAccount // accounts that Hive no longer lists
	logins  map[string]*loginRun
	handled map[string]string // account -> start_id that was dealt with
	lastLog map[string]string
	pending map[string]State // last report per account that Hive has not taken
	wg      sync.WaitGroup

	flushMu sync.Mutex // one sender of pending reports at a time
}

// New validates cfg and prepares the private state. It deletes the temporary
// homes that a killed keeper left.
func New(cfg Config) (*Keeper, error) {
	if cfg.API == nil {
		return nil, errors.New("HIVE_URL is required: accounts and sign-ins arrive through Hive")
	}
	if strings.TrimSpace(cfg.ShareDir) == "" {
		return nil, errors.New("ADJUTANT_AUTH_KEEPER_SHARE_DIR (the folder for the sign-ins) is required")
	}
	if strings.TrimSpace(cfg.StateDir) == "" {
		return nil, errors.New("the keeper state directory is required")
	}
	share, err := filepath.Abs(cfg.ShareDir)
	if err != nil {
		return nil, err
	}
	state, err := filepath.Abs(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	if within(state, share) || within(share, state) {
		return nil, fmt.Errorf("the share directory %s and the private state directory %s must not contain each other", share, state)
	}
	cfg.ShareDir = share
	if cfg.OutputMode == 0 {
		cfg.OutputMode = 0o600
	}
	cfg.PollInterval = dflt(cfg.PollInterval, defaultPoll)
	cfg.RenewInterval = dflt(cfg.RenewInterval, defaultRenew)
	cfg.LinkTimeout = dflt(cfg.LinkTimeout, defaultLinkTimeout)
	cfg.RequestTTL = dflt(cfg.RequestTTL, defaultRequestTTL)
	cfg.ResultTimeout = dflt(cfg.ResultTimeout, defaultResultTimeout)
	cfg.RetryDelay = dflt(cfg.RetryDelay, defaultRetryDelay)
	if cfg.MaxLogins <= 0 {
		cfg.MaxLogins = defaultMaxLogins
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	k := &Keeper{
		cfg: cfg, dir: filepath.Join(state, stateSubdir),
		root: context.Background(), accts: map[string]*acct{}, gone: map[string]knownAccount{}, logins: map[string]*loginRun{},
		handled: map[string]string{}, lastLog: map[string]string{}, pending: map[string]State{},
	}
	for _, d := range []string{state, k.dir, k.accountsDir(), k.tempDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("create %s: %w", d, err)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return nil, fmt.Errorf("chmod %s: %w", d, err)
		}
	}
	if n := login.CleanUp(k.tempDir()); n > 0 {
		k.logf("deleted %d temporary login home(s) that a restart left", n)
	}
	if k.hostID, err = k.loadHostID(); err != nil {
		return nil, err
	}
	return k, nil
}

func dflt(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

func within(parent, path string) bool {
	rel, err := filepath.Rel(parent, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (k *Keeper) accountsDir() string { return filepath.Join(k.dir, "accounts") }
func (k *Keeper) tempDir() string     { return filepath.Join(k.dir, "tmp") }
func (k *Keeper) acctDir(name string) string {
	return filepath.Join(k.accountsDir(), name)
}

// grokHome is the HOME of the program that renews a Grok account.
func (k *Keeper) grokHome(name string) string  { return filepath.Join(k.acctDir(name), "grok") }
func (k *Keeper) claudeDir(name string) string { return filepath.Join(k.acctDir(name), "claude") }

func (k *Keeper) logf(format string, args ...any) {
	k.cfg.Logf("adjutant-acp: sign-in keeper: "+format, args...)
}

func (k *Keeper) logOnce(key, format string, args ...any) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.logOnceLocked(key, format, args...)
}

func (k *Keeper) logOnceLocked(key, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	same := k.lastLog[key] == msg
	k.lastLog[key] = msg
	if !same {
		k.logf("%s", msg)
	}
}

func (k *Keeper) loadHostID() (string, error) {
	path := filepath.Join(k.dir, hostIDFile)
	data, err := os.ReadFile(path)
	id := strings.TrimSpace(string(data))
	switch {
	case err == nil && strings.HasPrefix(id, "urn:uuid:"):
		return id, nil
	case err == nil:
		return "", fmt.Errorf("%s holds no urn:uuid host ID", path)
	case !errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("read host ID: %w", err)
	}
	u, err := newUUID()
	if err != nil {
		return "", err
	}
	id = "urn:uuid:" + u
	if err := auth.WriteFileAtomic(path, []byte(id+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("save host ID: %w", err)
	}
	return id, nil
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

// HostID is the keeper's stable host ID.
func (k *Keeper) HostID() string { return k.hostID }

// Accounts returns the known accounts of kind, for example for the model
// reports, with the private config dir of each.
func (k *Keeper) Accounts(kind string) map[string]string {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := map[string]string{}
	for n, a := range k.accts {
		if a.kind == kind {
			out[n] = k.claudeDir(n)
		}
	}
	return out
}

// PublishedFiles maps each account of kind to the file on the share that
// receives its sign-in (<share>/<credential_ref>/<file>). The file may not
// exist yet: the account has no sign-in then.
func (k *Keeper) PublishedFiles(kind string) map[string]string {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := map[string]string{}
	for n, a := range k.accts {
		if a.kind == kind {
			out[n] = filepath.Join(k.cfg.ShareDir, a.ref, k.publishedName(a))
		}
	}
	return out
}

// Run serves the accounts until ctx ends.
func (k *Keeper) Run(ctx context.Context) error {
	k.mu.Lock()
	k.root = ctx
	k.mu.Unlock()
	k.loadKnown(ctx)
	defer func() {
		k.mu.Lock()
		for _, a := range k.accts {
			if a.cancelRenew != nil {
				a.cancelRenew()
			}
		}
		for _, r := range k.logins {
			r.cancel()
		}
		k.mu.Unlock()
		k.wg.Wait()
	}()
	t := time.NewTicker(k.cfg.PollInterval)
	defer t.Stop()
	for {
		k.Poll(ctx)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// loadKnown serves the accounts known from before a restart, also while Hive
// cannot be reached. A sign-in that the restart interrupted becomes a report
// that waits for Hive, and its start is not run again.
func (k *Keeper) loadKnown(ctx context.Context) {
	var known map[string]knownAccount
	if data, err := os.ReadFile(filepath.Join(k.dir, accountsFile)); err == nil {
		if json.Unmarshal(data, &known) != nil {
			known = nil
			k.logf("cannot read the list of known accounts; waiting for Hive's")
		}
	}
	var pending map[string]State
	if data, err := os.ReadFile(filepath.Join(k.dir, reportsFile)); err == nil {
		if json.Unmarshal(data, &pending) != nil {
			pending = nil
			k.logf("cannot read the saved reports; waiting for Hive's list")
		}
	}
	k.mu.Lock()
	for name, ka := range known {
		if !validName(name) || !validName(ka.CredentialRef) || !servedKind(ka.Kind) {
			continue
		}
		if !ka.MissingSince.IsZero() {
			k.gone[name] = ka
			continue
		}
		a := newAcct(name, ka.Kind, ka.CredentialRef, nil)
		a.owned = ka.Owned
		k.accts[name] = a
	}
	for name, s := range pending {
		if validName(name) {
			k.pending[name] = s
			if s.StartID != "" {
				k.handled[name] = s.StartID
			}
		}
	}
	for _, a := range k.accts {
		k.startRenewLocked(a)
	}
	k.mu.Unlock()
	entries, _ := os.ReadDir(k.accountsDir())
	for _, e := range entries {
		if !e.IsDir() || !validName(e.Name()) {
			continue
		}
		name := e.Name()
		id, stored, ok := k.readMarker(name)
		if !ok {
			continue
		}
		s := State{State: StateFailed, Reason: textRestarted, StartID: id}
		if stored {
			// The sign-in was stored before the restart: say so.
			s = State{State: StateConnected, Connected: true, StartID: id}
		} else {
			k.mu.Lock()
			a := k.accts[name]
			k.mu.Unlock()
			s.Connected = a != nil && k.connectedNow(a)
		}
		k.mu.Lock()
		k.handled[name] = id
		k.queueReportLocked(name, s)
		k.mu.Unlock()
	}
}

func (k *Keeper) saveKnownLocked() {
	known := map[string]knownAccount{}
	for n, g := range k.gone {
		known[n] = g
	}
	for n, a := range k.accts {
		known[n] = knownAccount{Kind: a.kind, CredentialRef: a.ref, Owned: a.owned}
	}
	data, err := json.Marshal(known)
	if err == nil {
		err = auth.WriteFileAtomic(filepath.Join(k.dir, accountsFile), data, 0o600)
	}
	if err != nil {
		k.logf("cannot save the list of known accounts")
	}
}

// Poll asks Hive for the accounts once and acts on the answer. Without a clear
// answer everything stays as it is.
func (k *Keeper) Poll(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	list, err := k.cfg.API.SignIns(lctx)
	cancel()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		k.logOnce("list", "cannot read the accounts from Hive, keeping the known ones: %v", err)
		k.flushReports(ctx)
		return
	}
	k.mu.Lock()
	delete(k.lastLog, "list")
	k.mu.Unlock()
	k.take(list)
	k.syncRenewReports() // before sending, so that it compares with a fresh list
	k.flushReports(ctx)
	for _, l := range list {
		if l.StartID != "" && k.served(l) {
			k.handleStart(ctx, l)
		}
	}
}

func (k *Keeper) served(l Account) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	a := k.accts[l.Account]
	return a != nil && a.kind == l.Kind && a.ref == l.CredentialRef
}

// take brings the served accounts in line with a clear answer of Hive.
func (k *Keeper) take(list []Account) {
	now := k.cfg.Now().UTC()
	k.mu.Lock()
	defer k.mu.Unlock()
	changed := false

	var eligible []Account
	listed := map[string]bool{}
	for _, l := range list {
		listed[l.Account] = true
		if !servedKind(l.Kind) {
			k.logOnceLocked("kind:"+l.Account, "account %q has kind %q, which this keeper does not serve; skipping it", l.Account, l.Kind)
			continue
		}
		if !validName(l.Account) || !validName(l.CredentialRef) {
			k.logOnceLocked("ref:"+l.Account, "account %q has no usable credential_ref; skipping it", l.Account)
			continue
		}
		eligible = append(eligible, l)
	}
	// A folder serves one account: the one that had it first.
	owner := map[string]string{}
	for _, l := range eligible {
		if a := k.accts[l.Account]; a != nil && a.kind == l.Kind && a.ref == l.CredentialRef && owner[l.CredentialRef] == "" {
			owner[l.CredentialRef] = l.Account
		}
	}
	for _, l := range eligible {
		if owner[l.CredentialRef] == "" {
			owner[l.CredentialRef] = l.Account
		}
	}
	served := map[string]bool{}
	for _, l := range eligible {
		if owner[l.CredentialRef] != l.Account {
			k.logOnceLocked("dup:"+l.Account, "account %q names folder %q of account %q; skipping it", l.Account, l.CredentialRef, owner[l.CredentialRef])
			continue
		}
		served[l.Account] = true
		a := k.accts[l.Account]
		var mu *sync.Mutex
		if a != nil && (a.kind != l.Kind || a.ref != l.CredentialRef) {
			// Another kind or folder: the old object, its login and its file
			// on the share go.
			k.retireLocked(a)
			mu = a.mu
			delete(k.accts, l.Account)
			a = nil
		}
		if a == nil {
			a = newAcct(l.Account, l.Kind, l.CredentialRef, mu)
			if g, ok := k.gone[l.Account]; ok {
				if g.Kind == l.Kind && g.CredentialRef == l.CredentialRef {
					a.owned = g.Owned
				}
				delete(k.gone, l.Account)
			}
			k.accts[l.Account] = a
			k.startRenewLocked(a)
			changed = true
			k.logf("account %s: serving it in folder %s", l.Account, l.CredentialRef)
		}
		a.listedConnected = l.Connected
	}
	for name, a := range k.accts {
		if served[name] {
			continue
		}
		k.retireLocked(a)
		delete(k.accts, name)
		changed = true
		if listed[name] {
			continue // listed, but not served (a folder of another account)
		}
		k.gone[name] = knownAccount{Kind: a.kind, CredentialRef: a.ref, MissingSince: now}
		k.logf("account %s: no longer in Hive's list; removing its sign-in from the share, and the saved one if it stays away for %s", name, signInRetention)
	}
	for name, g := range k.gone {
		switch {
		case listed[name]:
			delete(k.gone, name)
			changed = true
		case g.MissingSince.After(now): // the clock was set back
			g.MissingSince = now
			k.gone[name] = g
			changed = true
		case now.Sub(g.MissingSince) >= signInRetention:
			if err := os.RemoveAll(k.acctDir(name)); err != nil {
				k.logOnceLocked("purge:"+name, "account %s: cannot delete its saved sign-in (retrying)", name)
				continue
			}
			delete(k.gone, name)
			delete(k.handled, name)
			changed = true
			k.logf("account %s: deleted its saved sign-in: not in Hive's list for %s", name, signInRetention)
		}
	}
	if changed {
		k.saveKnownLocked()
	}
}

// retireLocked stops what runs for an account and takes the file that the
// keeper wrote off the share. A file that the keeper did not write stays.
func (k *Keeper) retireLocked(a *acct) {
	if a.cancelRenew != nil {
		a.cancelRenew()
	}
	if r := k.logins[a.name]; r != nil {
		r.cancel()
	}
	if !a.owned {
		return
	}
	a.owned = false
	path := filepath.Join(k.cfg.ShareDir, a.ref, k.publishedName(a))
	k.wg.Add(1)
	go func() {
		defer k.wg.Done()
		a.mu.Lock() // a renewal under way is finished first
		defer a.mu.Unlock()
		k.mu.Lock()
		cur := k.accts[a.name]
		again := cur != nil && cur.owned && filepath.Join(k.cfg.ShareDir, cur.ref, k.publishedName(cur)) == path
		k.mu.Unlock()
		if again {
			return // the account is served again with the same file
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			k.logf("account %s: cannot take its sign-in off the share", a.name)
		}
	}()
}

// startRenewLocked starts the upkeep of an account's share folder: Claude and
// Grok are renewed; Antigravity isn't renewed by the keeper (each agent's copy renews
// itself), only published again when its file is missing.
func (k *Keeper) startRenewLocked(a *acct) {
	if k.root == nil {
		return
	}
	ctx, cancel := context.WithCancel(k.root)
	a.cancelRenew = cancel
	k.wg.Add(1)
	go func() {
		defer k.wg.Done()
		k.renewLoop(ctx, a)
	}()
}

func (k *Keeper) renewLoop(ctx context.Context, a *acct) {
	private := k.privateFile(a)
	shared := filepath.Join(k.cfg.ShareDir, a.ref, k.publishedName(a))
	var kp *auth.Keeper
	switch a.kind {
	case KindGrok:
		var err error
		if kp, err = k.grokKeeper(a, private, shared); err != nil {
			k.logf("account %s: cannot renew: %v", a.name, err)
			return
		}
	case KindClaude:
		var err error
		refresh := k.cfg.RefreshFunc
		if refresh == nil {
			refresh = auth.DefaultRefresh
		}
		kp, err = auth.NewKeeper(auth.KeeperConfig{
			Interval:       k.cfg.RenewInterval,
			RefreshLead:    k.cfg.RefreshLead,
			RefreshTimeout: k.cfg.RefreshTimeout,
			OutputMode:     k.cfg.OutputMode,
			PrivatePath:    private,
			OutputPath:     shared,
			Bin:            "claude",
			RefreshArgs:    k.cfg.ClaudeRefreshArgs,
			// The program's output may hold secrets: it never reaches a log.
			RefreshFunc: func(ctx context.Context, bin string, args []string, dir string) error {
				// Looked up at each renewal, so a program added later is found.
				prog, ferr := k.claudeProgram()
				if ferr != nil || refresh(ctx, prog, args, dir) != nil {
					return errors.New("the renewal program failed")
				}
				return nil
			},
			Now: k.cfg.Now,
			Logf: func(f string, args ...any) {
				k.logf("account "+a.name+": "+strings.TrimPrefix(f, "adjutant-acp: "), args...)
			},
		})
		if err != nil {
			k.logf("account %s: cannot renew: %v", a.name, err)
			return
		}
	}
	step := func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		k.mu.Lock()
		current, owned := k.accts[a.name] == a, a.owned
		k.mu.Unlock()
		data, err := os.ReadFile(private)
		if !current || err != nil || len(bytes.TrimSpace(data)) == 0 {
			return
		}
		if err := k.ensureFolder(a.ref); err != nil {
			k.logOnce("folder:"+a.name, "account %s: %v", a.name, err)
			return
		}
		if _, err := os.Lstat(shared); err == nil && !owned {
			// A sign-in that the keeper didn't write stays until a new
			// sign-in of this account has succeeded.
			k.logOnce("foreign:"+a.name, "account %s: the folder %s holds a sign-in that the keeper did not write; leaving it", a.name, a.ref)
			return
		}
		if kp != nil {
			kp.Step(ctx)
			if data, err := os.ReadFile(private); err == nil {
				bad := k.expired(a, data)
				k.mu.Lock()
				a.renewBad = bad
				k.mu.Unlock()
				if bad {
					k.logOnce("renew:"+a.name, "account %s: the kept sign-in has expired and could not be renewed", a.name)
				}
			}
		} else if _, err := os.Lstat(shared); os.IsNotExist(err) {
			if err := auth.WriteFileAtomic(shared, data, k.cfg.OutputMode); err != nil {
				k.logOnce("agy:"+a.name, "account %s: the sign-in cannot be published", a.name)
				return
			}
		}
		if _, err := os.Lstat(shared); err == nil {
			k.mu.Lock()
			if !owned && k.accts[a.name] == a {
				a.owned = true
				k.saveKnownLocked()
			}
			a.checked = true
			k.mu.Unlock()
		}
	}
	step()
	t := time.NewTicker(k.cfg.RenewInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			step()
		}
	}
}

// dirMode gives search permission to everyone who may read the files.
func (k *Keeper) dirMode() os.FileMode {
	m := k.cfg.OutputMode
	return m | (m&0o444)>>2 | 0o700
}

// ensureFolder creates <share>/<ref> with its final mode in one step. The
// mode of an existing folder is the operator's.
func (k *Keeper) ensureFolder(ref string) error {
	dir := filepath.Join(k.cfg.ShareDir, ref)
	info, err := os.Lstat(dir)
	switch {
	case err == nil && info.IsDir():
		return nil
	case err == nil:
		return fmt.Errorf("share folder %s is not a directory", ref)
	case !os.IsNotExist(err):
		return fmt.Errorf("share folder %s cannot be checked", ref)
	}
	if err := os.MkdirAll(k.cfg.ShareDir, k.dirMode()); err != nil {
		return fmt.Errorf("share folder %s cannot be created", ref)
	}
	tmp, err := os.MkdirTemp(k.cfg.ShareDir, ".adjutant-folder-*")
	if err != nil {
		return fmt.Errorf("share folder %s cannot be created", ref)
	}
	if err = os.Chmod(tmp, k.dirMode()); err == nil {
		err = os.Rename(tmp, dir)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("share folder %s cannot be created", ref)
	}
	return nil
}

// privateFile is the private copy of the account's sign-in.
func (k *Keeper) privateFile(a *acct) string {
	if a.kind == KindClaude {
		return filepath.Join(k.claudeDir(a.name), claudeCreds)
	}
	if a.kind == KindGrok {
		return login.GrokAuthPath(k.grokHome(a.name))
	}
	return filepath.Join(k.acctDir(a.name), k.publishedName(a))
}

func (k *Keeper) publishedName(a *acct) string {
	switch a.kind {
	case KindClaude:
		return claudeCreds
	case KindCopilot:
		return copilotToken
	case KindGrok:
		return grokAuth
	}
	return agyToken
}

// store saves a new sign-in privately and publishes it. It holds the
// account's lock, so a renewal never overlaps. On a failure to publish, the
// earlier private sign-in comes back.
func (k *Keeper) store(a *acct, content []byte) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	k.mu.Lock()
	current := k.accts[a.name] == a
	k.mu.Unlock()
	if !current {
		return errors.New("the sign-in cannot be saved") // the account changed meanwhile
	}
	published := content
	switch a.kind {
	case KindGrok:
		var err error
		if published, err = auth.StripGrokCredentials(content); err != nil {
			return errors.New("the sign-in is not usable")
		}
	case KindClaude:
		var root map[string]any
		if json.Unmarshal(content, &root) != nil || root == nil {
			return errors.New("the sign-in is not usable")
		}
		var err error
		if published, err = json.MarshalIndent(auth.StripClaudeCredentials(root), "", "  "); err != nil {
			return errors.New("the sign-in is not usable")
		}
		published = append(published, '\n')
	}
	if err := os.MkdirAll(filepath.Dir(k.privateFile(a)), 0o700); err != nil {
		return errors.New("the sign-in cannot be saved")
	}
	old, oldErr := os.ReadFile(k.privateFile(a))
	if err := auth.WriteFileAtomic(k.privateFile(a), content, 0o600); err != nil {
		return errors.New("the sign-in cannot be saved")
	}
	restore := func() {
		if oldErr == nil {
			_ = auth.WriteFileAtomic(k.privateFile(a), old, 0o600)
		} else {
			_ = os.Remove(k.privateFile(a))
		}
	}
	if err := k.ensureFolder(a.ref); err != nil {
		restore()
		return errors.New("the sign-in cannot be published")
	}
	if err := auth.WriteFileAtomic(filepath.Join(k.cfg.ShareDir, a.ref, k.publishedName(a)), published, k.cfg.OutputMode); err != nil {
		restore()
		return errors.New("the sign-in cannot be published")
	}
	k.mu.Lock()
	a.owned, a.renewBad = true, false
	a.renewReported, a.synced = false, true // the sign-in's own report follows
	k.saveKnownLocked()
	k.mu.Unlock()
	return nil
}

// connectedNow tells whether the account has a working sign-in: the private
// one (a Claude or Grok one only while its access token has not expired
// without being renewed), or else what Hive's list says about one that the keeper didn't
// write. The caller must not hold k.mu unless it is the Locked variant.
func (k *Keeper) connectedNow(a *acct) bool {
	if data, err := os.ReadFile(k.privateFile(a)); err == nil && len(bytes.TrimSpace(data)) > 0 {
		return !k.expired(a, data)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return a.listedConnected
}

// expired tells whether the access token in a kept sign-in has expired. It is
// false for a kind whose sign-in has no known expiry. The Grok Build CLI empties
// its file when xAI refuses to renew the sign-in, which counts as expired.
func (k *Keeper) expired(a *acct, data []byte) bool {
	var exp time.Time
	var ok bool
	switch a.kind {
	case KindClaude:
		exp, ok = auth.ClaudeExpiry(data)
	case KindGrok:
		if exp, ok = auth.GrokExpiry(data); !ok {
			return true
		}
	}
	return ok && !exp.After(k.cfg.Now())
}

func (k *Keeper) marker(name string) string { return filepath.Join(k.acctDir(name), markerFile) }

// writeMarker notes a running sign-in; stored tells that its sign-in is kept.
func (k *Keeper) writeMarker(name, startID string, stored bool) {
	if os.MkdirAll(k.acctDir(name), 0o700) == nil {
		data, _ := json.Marshal(markerData{StartID: startID, Stored: stored})
		_ = auth.WriteFileAtomic(k.marker(name), data, 0o600)
	}
}

type markerData struct {
	StartID string `json:"start_id"`
	Stored  bool   `json:"stored,omitempty"`
}

func (k *Keeper) readMarker(name string) (startID string, stored, ok bool) {
	data, err := os.ReadFile(k.marker(name))
	if err != nil {
		return "", false, false
	}
	var m markerData
	if json.Unmarshal(data, &m) != nil || m.StartID == "" {
		return "", false, false
	}
	return m.StartID, m.Stored, true
}

// queueReportLocked keeps the report until Hive has taken it, also over a
// restart. It replaces an earlier report of the account. The marker of a
// running sign-in is no longer needed once the report is saved.
func (k *Keeper) queueReportLocked(name string, s State) {
	k.pending[name] = s
	k.savePendingLocked()
	_ = os.Remove(k.marker(name))
}

func (k *Keeper) savePendingLocked() {
	data, err := json.Marshal(k.pending)
	if err == nil {
		err = auth.WriteFileAtomic(filepath.Join(k.dir, reportsFile), data, 0o600)
	}
	if err != nil {
		k.logf("cannot save the reports that wait for Hive")
	}
}

// clearPending forgets a report that was taken or dropped, unless a newer one
// has replaced it.
func (k *Keeper) clearPending(name string, s State) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if cur, ok := k.pending[name]; ok && cur == s {
		delete(k.pending, name)
		k.savePendingLocked()
	}
}

// flushReports sends the waiting reports. A report that Hive does not take
// stays and is sent again on the next poll, until Hive takes it or answers
// 409 (the user started again, or the start expired) or refuses it for good.
func (k *Keeper) flushReports(ctx context.Context) {
	k.flushMu.Lock()
	defer k.flushMu.Unlock()
	k.mu.Lock()
	names := slices.Sorted(maps.Keys(k.pending))
	k.mu.Unlock()
	for _, name := range names {
		for attempt := 0; attempt < 2 && ctx.Err() == nil; attempt++ {
			k.mu.Lock()
			s, ok := k.pending[name]
			k.mu.Unlock()
			if !ok {
				break
			}
			cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := k.cfg.API.PutState(cctx, name, s)
			cancel()
			var se *StatusError
			switch {
			case err == nil:
				k.mu.Lock()
				delete(k.lastLog, "report:"+name)
				k.mu.Unlock()
				k.clearPending(name, s)
			case errors.As(err, &se) && se.Status == 409:
				k.clearPending(name, s)
				if s.StartID != "" && s.State == StateConnected && s.Connected {
					// The sign-in is kept: say what is true, without the
					// start, so that Hive shows no old state.
					k.mu.Lock()
					k.pending[name] = State{State: StateConnected, Connected: true}
					k.savePendingLocked()
					k.mu.Unlock()
					continue
				}
			case errors.As(err, &se) && se.Status >= 400 && se.Status < 500 && se.Status != 408 && se.Status != 429:
				k.logf("account %s: Hive refused a report (HTTP %d); giving it up", name, se.Status)
				k.clearPending(name, s)
			default:
				k.logOnce("report:"+name, "account %s: cannot report to Hive (will try again): %v", name, err)
			}
			break
		}
	}
}

// syncRenewReports tells Hive when a kept Claude or Grok sign-in can no longer be
// renewed, and when it works again: once per change, never during a sign-in
// or while another report waits. After a start of the keeper, what Hive lists
// is what it was told before, so an old "failed" does not stay for ever.
func (k *Keeper) syncRenewReports() {
	k.mu.Lock()
	defer k.mu.Unlock()
	for name, a := range k.accts {
		if _, waiting := k.pending[name]; waiting || k.logins[name] != nil || !a.checked {
			continue
		}
		if !a.synced {
			a.synced, a.renewReported = true, !a.listedConnected
		}
		if a.renewBad == a.renewReported {
			continue
		}
		a.renewReported = a.renewBad
		if a.renewBad {
			k.queueReportLocked(name, State{State: StateFailed, Reason: textRenew})
		} else {
			k.queueReportLocked(name, State{State: StateConnected, Connected: true})
		}
	}
}

// claudeProgram finds the Claude program now.
func (k *Keeper) claudeProgram() (string, error) {
	return login.Find(k.cfg.ClaudeBin, k.cfg.ToolsDir, "claude")
}

// agyProgram finds the Antigravity program now.
func (k *Keeper) agyProgram() (string, error) {
	return login.Find(k.cfg.AgyBin, k.cfg.ToolsDir, "agy")
}

// copilotProgram finds the GitHub Copilot CLI now.
func (k *Keeper) copilotProgram() (string, error) {
	return login.Find(k.cfg.CopilotBin, k.cfg.ToolsDir, "copilot")
}

// grokProgram finds the Grok Build CLI now.
func (k *Keeper) grokProgram() (string, error) {
	return login.Find(k.cfg.GrokBin, k.cfg.ToolsDir, "grok")
}
