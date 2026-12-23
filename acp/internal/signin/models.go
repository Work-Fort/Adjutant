// SPDX-License-Identifier: Apache-2.0

package signin

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/auth"
	"github.com/Work-Fort/Adjutant/acp/internal/login"
)

// modelsHome is the folder in an account's private folder where the
// account's own program lists its models. It only exists during a listing.
const modelsHome = "models-home"

// ErrNoSignIn: the account has no sign-in that the keeper keeps.
var ErrNoSignIn = errors.New("the account has no sign-in kept by this keeper")

// ErrNotServed: the keeper does not serve the account (any more), or not as
// an account of that kind.
var ErrNotServed = errors.New("the account is not served as an Antigravity account")

// AgyModels runs `agy models` for an Antigravity account and returns what it
// printed. It runs in a private home inside the account's folder that holds
// only a copy of the kept sign-in, and that is deleted again afterwards. It
// holds the account's lock, so it never runs at the same time as a renewal or
// a new sign-in of the account. The error never holds program output or
// sign-in data.
func (k *Keeper) AgyModels(ctx context.Context, account string) ([]byte, error) {
	k.mu.Lock()
	a := k.accts[account]
	k.mu.Unlock()
	if a == nil || a.kind != KindAntigravity {
		return nil, ErrNotServed
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	k.mu.Lock()
	current := k.accts[account] == a
	k.mu.Unlock()
	if !current {
		return nil, ErrNotServed
	}
	token, err := os.ReadFile(k.privateFile(a))
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(bytes.TrimSpace(token)) == 0) {
		return nil, ErrNoSignIn
	}
	if err != nil {
		return nil, errors.New("the kept sign-in cannot be read")
	}
	prog, err := k.agyProgram()
	if err != nil {
		return nil, errors.New("agy is not installed")
	}
	home := filepath.Join(k.acctDir(account), modelsHome)
	// A killed keeper may have left one: it never holds anything to keep.
	if err := os.RemoveAll(home); err != nil {
		return nil, errors.New("the private home cannot be prepared")
	}
	defer os.RemoveAll(home)
	tokenPath := filepath.Join(home, ".gemini", "antigravity-cli", agyToken)
	if err := os.MkdirAll(filepath.Dir(tokenPath), 0o700); err != nil {
		return nil, errors.New("the private home cannot be prepared")
	}
	if err := auth.WriteFileAtomic(tokenPath, token, 0o600); err != nil {
		return nil, errors.New("the private home cannot be prepared")
	}
	return login.Run(ctx, prog, []string{"models"}, home)
}

// KeptSignIns maps each account of kind that has a sign-in kept by this
// keeper to the time that sign-in was saved. A new sign-in changes the time.
func (k *Keeper) KeptSignIns(kind string) map[string]time.Time {
	k.mu.Lock()
	files := map[string]string{}
	for n, a := range k.accts {
		if a.kind == kind {
			files[n] = k.privateFile(a)
		}
	}
	k.mu.Unlock()
	out := map[string]time.Time{}
	for n, f := range files {
		if info, err := os.Stat(f); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			out[n] = info.ModTime()
		}
	}
	return out
}
