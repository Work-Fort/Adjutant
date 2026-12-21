// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

const (
	// accountsFile holds what the keeper knows about its accounts.
	accountsFile = "accounts.json"
	// signInRetention is how long the private sign-in of an account outlives
	// the account's last appearance in Hive's list.
	signInRetention = time.Hour
)

// AccountLister asks Hive for the accounts of this keeper (hive.SignInLister).
// Anything but a clear answer must be an error.
type AccountLister interface {
	SignIns(ctx context.Context) ([]hive.SignInAccount, error)
}

// MultiConfig configures a Multi.
type MultiConfig struct {
	// ShareDir receives <credential_ref>/access-token (ChatGPT) or
	// <credential_ref>/api-key (API key) for every account.
	ShareDir string
	// StateDir is the private directory (0700) of the keeper.
	StateDir string

	// As in KeeperConfig, for every account.
	Interval       time.Duration
	ProbeInterval  time.Duration // ChatGPT access token checks (0 disables)
	RefreshLead    time.Duration
	RefreshTimeout time.Duration
	RequestTTL     time.Duration
	OutputMode     os.FileMode
	HTTPClient     *http.Client
	TokenURL       string
	Resource       string
	Now            func() time.Time
	Logf           func(format string, args ...any)

	Accounts AccountLister
	// SignIn returns Hive's sign-in API for one account.
	SignIn func(account string) (SignInAPI, error)
	// PushModels reads the account's models with its access token and sends
	// them to Hive; it returns their number. nil turns this off.
	PushModels func(ctx context.Context, account, accessToken string) (int, error)
	// PushAPIModels does the same for an account with an API key, of the
	// given kind and base URL ("" = the provider's default). nil turns this
	// off.
	PushAPIModels func(ctx context.Context, account, kind, baseURL, apiKey string) (int, error)
	// CheckKey overrides the check of a new API key (tests).
	CheckKey func(ctx context.Context, kind, baseURL, key string) error
}

// accountRecord is what the keeper remembers about an account, apart from its
// sign-in.
type accountRecord struct {
	// CredentialRef is the account's folder on the share; "" = not served.
	CredentialRef string `json:"credential_ref,omitempty"`
	// Kind is the account's kind in Hive; "" = ChatGPT.
	Kind string `json:"kind,omitempty"`
	// BaseURL is the account's endpoint; "" = the provider's default.
	BaseURL string `json:"base_url,omitempty"`
	// MissingSince is the first answer of Hive without the account.
	MissingSince time.Time `json:"missing_since,omitzero"`
}

type accountsState struct {
	Accounts map[string]*accountRecord `json:"accounts"`
	// Folders may hold an access token of this keeper; the value is the
	// account that had the folder last.
	Folders map[string]string `json:"folders"`
}

// setKind notes the kind and endpoint that Hive names.
func (r *accountRecord) setKind(l hive.SignInAccount) {
	r.Kind = l.Kind
	if r.Kind == KindChatGPT {
		r.Kind = ""
	}
	r.BaseURL = strings.TrimRight(strings.TrimSpace(l.BaseURL), "/")
}

// Multi is the keeper of all accounts with a sign-in or API key that Hive assigns to it. Each
// account has its own Keeper, state directory and goroutine.
type Multi struct {
	cfg    MultiConfig
	keeper KeeperConfig // the settings every account shares
	hostID string
	lock   *os.File
	share  *share
	legacy *legacyRequest

	// Only Run's goroutine uses these.
	records map[string]*accountRecord
	saved   []byte // the last saved accountsState
	served  map[string]*servedAccount
	listed  bool // Hive has answered since the start
	skipped map[string]string
	lastLog map[string]string
}

// NewMulti validates cfg, takes the lock of the state directory, takes over
// the state of the single-account mode and loads what is known about accounts.
func NewMulti(cfg MultiConfig) (*Multi, error) {
	if strings.TrimSpace(cfg.ShareDir) == "" {
		return nil, errors.New("ADJUTANT_AUTH_KEEPER_SHARE_DIR (the folder for the access tokens) is required")
	}
	if strings.TrimSpace(cfg.StateDir) == "" {
		return nil, errors.New("the keeper state directory is required")
	}
	if cfg.Accounts == nil || cfg.SignIn == nil {
		return nil, errors.New("HIVE_URL is required: accounts and sign-ins arrive through Hive")
	}
	shareDir, err := filepath.Abs(cfg.ShareDir)
	if err != nil {
		return nil, err
	}
	state, err := filepath.Abs(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	if err := checkApart(shareDir, state); err != nil {
		return nil, err
	}
	kc := KeeperConfig{
		Interval: cfg.Interval, ProbeInterval: cfg.ProbeInterval, RefreshLead: cfg.RefreshLead, RefreshTimeout: cfg.RefreshTimeout,
		RequestTTL: cfg.RequestTTL, OutputMode: cfg.OutputMode, HTTPClient: cfg.HTTPClient,
		TokenURL: cfg.TokenURL, Resource: cfg.Resource, Now: cfg.Now, Logf: cfg.Logf,
		CheckKey: cfg.CheckKey,
	}
	if err := kc.setDefaults(); err != nil {
		return nil, err
	}

	m := &Multi{cfg: cfg, keeper: kc, served: map[string]*servedAccount{}, lastLog: map[string]string{}}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	if err := os.Chmod(state, 0o700); err != nil {
		return nil, fmt.Errorf("chmod state dir: %w", err)
	}
	m.keeper.StateDir = state
	if err := m.open(shareDir); err != nil {
		m.close()
		return nil, err
	}
	return m, nil
}

func (m *Multi) open(shareDir string) (err error) {
	state := m.keeper.StateDir
	if m.lock, err = lockDir(state); err != nil {
		return err
	}
	s := newShare(shareDir, m.keeper.OutputMode, m.keeper.Now, nil)
	if _, err := os.Stat(shareDir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(shareDir, 0o700); err != nil {
			return fmt.Errorf("create share dir: %w", err)
		}
		if err := os.Chmod(shareDir, s.dirMode()); err != nil {
			return fmt.Errorf("chmod share dir: %w", err)
		}
	}
	// Once more with symbolic links resolved.
	realShare, err := filepath.EvalSymlinks(shareDir)
	if err != nil {
		return err
	}
	realState, err := filepath.EvalSymlinks(state)
	if err != nil {
		return err
	}
	if err := checkApart(realShare, realState); err != nil {
		return err
	}

	var created bool
	if m.hostID, created, err = loadHostID(state); err != nil {
		return err
	}
	if created {
		m.logf("created host ID %s", m.hostID)
	}
	if err := mkdirPrivate(filepath.Join(state, accountsDir)); err != nil {
		return err
	}
	if m.legacy, err = migrate(state, m.hostID, m.logf); err != nil {
		return err
	}
	folders, err := m.loadRecords()
	if err != nil {
		return err
	}
	m.share = newShare(shareDir, m.keeper.OutputMode, m.keeper.Now, folders)
	return nil
}

// checkApart refuses a share directory that is, is in, or contains the
// private state directory.
func checkApart(shareDir, state string) error {
	within := func(parent, path string) bool {
		rel, err := filepath.Rel(parent, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	if within(state, shareDir) {
		return fmt.Errorf("the share directory %s must be outside the private state directory %s", shareDir, state)
	}
	if within(shareDir, state) {
		return fmt.Errorf("the private state directory %s must not be inside the share directory %s", state, shareDir)
	}
	return nil
}

// loadRecords reads the known accounts and returns the folders that may hold
// tokens. An account that has a directory but no record (after a migration) is
// known as well, without a folder until Hive names it.
func (m *Multi) loadRecords() (map[string]string, error) {
	var st accountsState
	if _, err := loadJSON(m.statePath(accountsFile), &st); err != nil {
		// The sign-ins do not depend on it; the next answer of Hive restores
		// the rest.
		m.logf("cannot read the list of known accounts, waiting for Hive's: %v", err)
		st = accountsState{}
	}
	m.records = map[string]*accountRecord{}
	for account, r := range st.Accounts {
		if r != nil && config.ValidCredentialRef(account) && (r.CredentialRef == "" || config.ValidCredentialRef(r.CredentialRef)) {
			m.records[account] = r
		}
	}
	folders := map[string]string{}
	for ref, account := range st.Folders {
		if config.ValidCredentialRef(ref) {
			folders[ref] = account
		}
	}
	entries, err := os.ReadDir(m.statePath(accountsDir))
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() && config.ValidCredentialRef(e.Name()) && m.records[e.Name()] == nil {
			m.records[e.Name()] = &accountRecord{}
		}
	}
	return folders, nil
}

// HostID is the keeper's stable ext_agent_host_id, for all accounts.
func (m *Multi) HostID() string { return m.hostID }

func (m *Multi) statePath(name string) string { return filepath.Join(m.keeper.StateDir, name) }

func (m *Multi) now() time.Time { return m.keeper.Now().UTC() }

func (m *Multi) logf(format string, args ...any) {
	m.keeper.Logf("adjutant-native: auth-keeper: "+format, args...)
}

// logOnce logs a message unless the last one of its kind was the same.
func (m *Multi) logOnce(kind, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if m.lastLog[kind] == msg {
		return
	}
	m.lastLog[kind] = msg
	m.logf("%s", msg)
}

func (m *Multi) close() {
	if m.lock != nil {
		_ = m.lock.Close()
		m.lock = nil
	}
}

// Run serves the known accounts at once, and then follows Hive's list until
// ctx ends.
func (m *Multi) Run(ctx context.Context) error {
	defer m.close()
	defer func() {
		for _, a := range m.served {
			a.cancel()
			<-a.done
		}
	}()
	m.reconcile(ctx)
	ticker := time.NewTicker(m.keeper.Interval)
	defer ticker.Stop()
	for {
		m.poll(ctx)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// poll asks Hive for the accounts once. Without a clear answer everything
// stays as it is.
func (m *Multi) poll(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	m.legacy.expire(m.now())
	lctx, cancel := context.WithTimeout(ctx, m.keeper.RefreshTimeout)
	listed, err := m.cfg.Accounts.SignIns(lctx)
	cancel()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		m.logOnce("list", "cannot read the accounts from Hive, keeping the known ones: %v", err)
	} else {
		delete(m.lastLog, "list")
		m.take(listed)
	}
	m.reconcile(ctx)
	if err == nil {
		m.noteConnected(listed)
		m.purge()
	}
}

// take brings the records in line with a successful answer.
func (m *Multi) take(listed []hive.SignInAccount) {
	m.listed = true
	current := map[string]string{}
	for account, r := range m.records {
		current[account] = r.CredentialRef
	}
	next, skipped := assignFolders(current, listed)
	for _, who := range slices.Sorted(maps.Keys(skipped)) {
		if m.skipped[who] != skipped[who] {
			m.logf("account %q: %s", who, skipped[who])
		}
	}
	m.skipped = skipped

	present := map[string]bool{}
	byAccount := map[string]hive.SignInAccount{}
	for _, l := range listed {
		present[l.Account] = true
		byAccount[l.Account] = l
	}
	now := m.now()
	for account, r := range m.records {
		r.CredentialRef = next[account]
		if l, ok := byAccount[account]; ok && servedKind(l.Kind) {
			r.setKind(l)
		}
		switch {
		case present[account]:
			if !r.MissingSince.IsZero() {
				m.logf("account %s: in Hive's list again", account)
			}
			r.MissingSince = time.Time{}
		case r.MissingSince.IsZero():
			r.MissingSince = now
			m.logf("account %s: no longer in Hive's list; removing its credential from the share, and the saved one if it stays away for %s", account, signInRetention)
		case r.MissingSince.After(now): // the clock was set back
			r.MissingSince = now
		}
	}
	for account, ref := range next {
		if m.records[account] == nil {
			r := &accountRecord{CredentialRef: ref}
			r.setKind(byAccount[account])
			m.records[account] = r
			m.logf("account %s: serving it in folder %s", account, ref)
		}
	}
}

// assignFolders decides which account has which folder. current has the known
// accounts with their folders ("" for none). An account whose new name cannot
// be used keeps the folder it has, unless that now belongs to another one.
// skipped has the reason for every account that does not get what Hive says.
func assignFolders(current map[string]string, listed []hive.SignInAccount) (next, skipped map[string]string) {
	next, skipped = map[string]string{}, map[string]string{}
	wanted := map[string][]string{}
	for _, l := range listed {
		if config.ValidCredentialRef(l.CredentialRef) {
			wanted[l.CredentialRef] = append(wanted[l.CredentialRef], l.Account)
		}
	}
	taken := map[string]bool{}
	var keep []string
	for _, l := range listed {
		ref := l.CredentialRef
		switch {
		case !config.ValidCredentialRef(l.Account):
			skipped[l.Account] = "skipped: not a valid account name"
		case !servedKind(l.Kind):
			skipped[l.Account] = fmt.Sprintf("skipped: this keeper does not serve kind %q", l.Kind)
		case !config.ValidCredentialRef(ref):
			skipped[l.Account] = fmt.Sprintf("credential_ref %q is not a valid folder name", ref)
			keep = append(keep, l.Account)
		case len(wanted[ref]) > 1 && current[l.Account] != ref:
			skipped[l.Account] = fmt.Sprintf("credential_ref %q is also that of another account", ref)
			keep = append(keep, l.Account)
		default:
			next[l.Account] = ref
			taken[ref] = true
		}
	}
	for _, account := range keep {
		if ref := current[account]; ref != "" && !taken[ref] {
			next[account] = ref
			skipped[account] += "; keeping folder " + ref
		} else {
			skipped[account] += "; not served"
		}
	}
	return next, skipped
}

// reconcile brings keepers, folders and the saved state in line with the
// records. It repeats what failed before.
func (m *Multi) reconcile(ctx context.Context) {
	refs := map[string]string{}
	refused := map[string]string{} // reasons for the user
	for account, r := range m.records {
		if r.CredentialRef == "" {
			continue
		}
		ref := r.CredentialRef
		if err := m.share.claim(ref); err != nil {
			if ref = m.formerFolder(account); ref == "" {
				m.logOnce("claim "+account, "account %s: not served, nothing was changed (checking again): %v", account, err)
				// Before Hive's first answer the account may be gone.
				if m.listed && m.start(ctx, account) {
					if errors.Is(err, errFolderTaken) {
						refused[account] = folderTakenReason(r.CredentialRef)
					} else { // not known now
						refused[account] = m.served[account].refused
					}
				}
				continue
			}
			m.logOnce("claim "+account, "account %s: cannot use its new folder, keeping folder %s (checking again): %v", account, ref, err)
		} else {
			delete(m.lastLog, "claim "+account)
		}
		if !m.start(ctx, account) {
			continue
		}
		refs[account] = ref
	}
	// Renewals stop before tokens are removed, and start after folders are there.
	for account, a := range m.served {
		if refs[account] == "" {
			a.setActive(false, refused[account])
		}
	}
	// The folders about to be used are saved first, so that after a crash no
	// token stays in a folder the keeper has forgotten.
	folders := m.share.used()
	for account, ref := range refs {
		folders[ref] = account
	}
	m.save(folders)
	m.share.assign(refs)
	failed := map[string]bool{}
	for _, e := range m.share.apply() {
		switch {
		case e.err != nil:
			failed[e.account] = true
			m.logOnce("share "+e.account, "account %s: cannot update %s (retrying): %v", e.account, e.path, e.err)
		case e.written:
			m.logf("account %s: published the credential to %s", e.account, e.path)
		case e.wiped:
			m.logf("account %s: removed the credential file %s", e.account, e.path)
		}
	}
	for account := range refs {
		if !failed[account] {
			delete(m.lastLog, "share "+account)
		}
	}
	m.save(m.share.used())
	for account := range refs {
		// A changed base_url applies from the next check and model read.
		m.served[account].k.setBaseURL(m.records[account].BaseURL)
		m.served[account].setActive(true, "")
	}
}

// formerFolder returns the folder that account had last, if it still may hold
// its token and no account is to have it now; otherwise "".
func (m *Multi) formerFolder(account string) string {
	folders := m.share.used()
	for _, r := range m.records {
		delete(folders, r.CredentialRef)
	}
	for _, ref := range slices.Sorted(maps.Keys(folders)) {
		if folders[ref] == account {
			return ref
		}
	}
	return ""
}

// save writes the records if they changed.
func (m *Multi) save(folders map[string]string) {
	data, err := encodeJSON(accountsState{Accounts: m.records, Folders: folders})
	if err == nil && string(data) == string(m.saved) {
		return
	}
	if err == nil {
		err = writeFileAtomic(m.statePath(accountsFile), data, 0o600)
	}
	if err != nil {
		m.logOnce("save", "cannot save the list of accounts (retrying): %v", err)
		return
	}
	delete(m.lastLog, "save")
	m.saved = data
}

// start makes sure that the account has a running keeper.
func (m *Multi) start(ctx context.Context, account string) bool {
	rec := m.records[account]
	if a := m.served[account]; a != nil && rec != nil && !a.stopping && a.k.accountKind() != normKind(rec.Kind) {
		// The kind changed in Hive: the keeper of the former kind ends, and
		// its credential is never published under the new kind.
		m.logf("account %s: its kind changed from %s to %s", account, a.k.accountKind(), normKind(rec.Kind))
		a.cancel()
		<-a.done
		m.drop(account)
	}
	if a := m.served[account]; a != nil {
		if !a.stopping {
			return true
		}
		select {
		case <-a.done: // stopped by purge, but the account came back
			m.drop(account)
		default:
			return false
		}
	}
	kc := m.keeper
	kc.Account, kc.name, kc.hostID, kc.legacy = account, account, m.hostID, m.legacy
	kc.StateDir = filepath.Join(m.keeper.StateDir, accountsDir, account)
	kc.kind, kc.baseURL = rec.Kind, rec.BaseURL
	kc.out = accountOutput{m.share, account, credentialFile(kc.kind)}
	var err error
	if kc.Hive, err = m.cfg.SignIn(account); err == nil {
		var k *Keeper
		if k, err = newAccountKeeper(kc); err == nil {
			delete(m.lastLog, "start "+account)
			k.publish()
			m.served[account] = startAccount(ctx, k, m.cfg.PushModels, m.cfg.PushAPIModels)
			return true
		}
	}
	m.logOnce("start "+account, "account %s: cannot serve it (retrying): %v", account, err)
	return false
}

func (m *Multi) drop(account string) {
	delete(m.served, account)
	m.share.forget(account)
}

// noteConnected passes on what Hive thinks of each account.
func (m *Multi) noteConnected(listed []hive.SignInAccount) {
	for _, l := range listed {
		a := m.served[l.Account]
		if a == nil {
			continue
		}
		if a.hiveConnected && !l.Connected {
			a.signal(func() { a.lost = true })
		}
		a.hiveConnected = l.Connected
	}
}

// purge deletes the private state of accounts that were missing from every
// answer for signInRetention. It runs only after a successful answer.
func (m *Multi) purge() {
	now := m.now()
	for account, r := range m.records {
		if r.MissingSince.IsZero() || now.Sub(r.MissingSince) < signInRetention {
			continue
		}
		if a := m.served[account]; a != nil {
			a.stopping = true
			a.cancel()
			select {
			case <-a.done:
				m.drop(account)
			default:
				continue // next time
			}
		}
		if err := os.RemoveAll(m.statePath(filepath.Join(accountsDir, account))); err != nil {
			m.logOnce("purge "+account, "account %s: cannot delete its sign-in (retrying): %v", account, err)
			continue
		}
		delete(m.lastLog, "purge "+account)
		delete(m.records, account)
		m.logf("account %s: deleted its sign-in: not in Hive's list for %s", account, signInRetention)
	}
	m.save(m.share.used())
}

// servedAccount runs the keeper of one account in its own goroutine. The
// keeper stays while the account is missing from Hive's list, so that a
// renewal under way is finished and saved, and nothing is renewed twice.
type servedAccount struct {
	k    *Keeper
	push func(ctx context.Context, account, accessToken string) (int, error)
	// pushAPI is push for an API key account.
	pushAPI func(ctx context.Context, account, kind, baseURL, apiKey string) (int, error)
	cancel  context.CancelFunc
	done    chan struct{}
	wake    chan struct{}

	mu     sync.Mutex
	active bool // in Hive's list, with a folder
	resume bool // became active again
	lost   bool // Hive says that the account is not connected any more
	// refused is the reason to report for a refused folder; "" = none. Only
	// Multi's goroutine changes it.
	refused string

	// Only Multi's goroutine uses these.
	stopping      bool
	started       bool // was active once
	hiveConnected bool

	models modelsPush // only the account's goroutine uses it
}

func startAccount(ctx context.Context, k *Keeper, push func(context.Context, string, string) (int, error),
	pushAPI func(context.Context, string, string, string, string) (int, error)) *servedAccount {
	ctx, cancel := context.WithCancel(ctx)
	a := &servedAccount{
		k: k, push: push, pushAPI: pushAPI, cancel: cancel, done: make(chan struct{}), wake: make(chan struct{}, 1),
		hiveConnected: true, models: modelsPush{result: make(chan modelsResult, 1)},
	}
	go a.run(ctx)
	return a
}

// signal changes a under its lock and wakes its goroutine.
func (a *servedAccount) signal(change func()) {
	a.mu.Lock()
	change()
	a.mu.Unlock()
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *servedAccount) setActive(active bool, refused string) {
	a.mu.Lock()
	same := a.active == active && a.refused == refused
	a.mu.Unlock()
	if same {
		return
	}
	again := active && a.started
	a.started = a.started || active
	a.signal(func() { a.active, a.resume, a.refused = active, again, refused })
}

func (a *servedAccount) run(ctx context.Context) {
	defer close(a.done)
	defer a.models.wait()
	ticker := time.NewTicker(a.k.cfg.Interval)
	defer ticker.Stop()
	for {
		a.mu.Lock()
		active, resume, lost, refused := a.active, a.resume, a.lost, a.refused
		a.resume, a.lost = false, false
		a.mu.Unlock()
		if resume {
			a.k.resume()
		}
		if lost {
			a.k.lostByHive()
		}
		a.k.reportRefusal(ctx, refused)
		if active {
			a.k.Step(ctx)
			a.pushModels(ctx)
		} else {
			a.k.save()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-a.wake:
		}
	}
}
