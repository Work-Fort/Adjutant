// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/drain"
)

// credential is the bearer credential of a provider. With a file it is read
// again before every request, so a key that another process replaces (such as
// the access token the ChatGPT keeper publishes every hour) is used without a
// restart. Without a file the fixed key is used.
type credential struct {
	key  string
	file string
	// check, if set, refuses a key that must not be sent, such as an OpenAI
	// API key in the place of a ChatGPT plan's access token.
	check func(key string) error
}

// get returns the key to send now. A missing or empty file is a refused sign-in
// (ErrUnauthorized and drain.ErrNoSignIn): persistent agents keep their
// messages until the file is back, workers exit 77.
func (c credential) get() (string, error) {
	if c.file == "" {
		return c.key, c.verify(c.key)
	}
	data, err := os.ReadFile(c.file)
	key := strings.TrimSpace(string(data))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("%w: %w: the key file is missing", ErrUnauthorized, drain.ErrNoSignIn)
	case err != nil:
		return "", fmt.Errorf("%w: %w: the key file cannot be read", ErrUnauthorized, drain.ErrNoSignIn)
	case key == "":
		return "", fmt.Errorf("%w: %w: the key file is empty", ErrUnauthorized, drain.ErrNoSignIn)
	}
	if err := c.verify(key); err != nil {
		return "", err
	}
	return key, nil
}

// verify applies check. A refused key is a refused sign-in, so that work is
// kept until a right key is in place and never sent with the wrong one.
func (c credential) verify(key string) error {
	if c.check == nil || key == "" {
		return nil
	}
	if err := c.check(key); err != nil {
		return fmt.Errorf("%w: %w: %w", ErrUnauthorized, drain.ErrNoSignIn, err)
	}
	return nil
}

// ReadKeyFile returns the trimmed key in path, read now. A missing or empty
// file is refused like a request would be (ErrUnauthorized and
// drain.ErrNoSignIn).
func ReadKeyFile(path string) (string, error) {
	return credential{file: path}.get()
}

// ReadPlanKeyFile is ReadKeyFile for a ChatGPT plan: a key that
// config.CheckPlanCredential refuses is refused like a missing one.
func ReadPlanKeyFile(path string) (string, error) {
	return credential{file: path, check: config.CheckPlanCredential}.get()
}

// renewed returns the key from the file when it differs from used, the key a
// request was refused with: the file was replaced while the request was under
// way, such as at the end of an access token's life.
func (c credential) renewed(used string) (string, bool) {
	if c.file == "" {
		return "", false
	}
	key, err := c.get()
	if err != nil || key == used {
		return "", false
	}
	return key, true
}

// minRedactedKey keeps redactKey from replacing ordinary words.
const minRedactedKey = 8

// redactedError is an error whose text repeats the key it was sent with.
type redactedError struct {
	error
	key string
}

func (e *redactedError) Error() string {
	return strings.ReplaceAll(e.error.Error(), e.key, "[secret]")
}

func (e *redactedError) Unwrap() error { return e.error }

// redactKey hides key in the text of err: a provider can repeat it in an error.
func redactKey(err error, key string) error {
	if err == nil || len(key) < minRedactedKey || !strings.Contains(err.Error(), key) {
		return err
	}
	return &redactedError{err, key}
}

// withCredential runs send with the current key and, if the provider refuses it
// while the key file has meanwhile got another key, once more with that key.
// The error never holds the key.
func withCredential[T any](c credential, send func(key string) (T, error)) (T, error) {
	key, err := c.get()
	if err != nil {
		var zero T
		return zero, err
	}
	out, err := send(key)
	err = redactKey(err, key)
	if errors.Is(err, ErrUnauthorized) {
		if fresh, ok := c.renewed(key); ok {
			out, err = send(fresh)
			return out, redactKey(err, fresh)
		}
	}
	return out, err
}
