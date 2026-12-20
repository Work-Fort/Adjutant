// SPDX-License-Identifier: Apache-2.0

package signin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"filippo.io/age"
)

const maxSealedBytes = 64 << 10

// answerError is a refused answer. Its text is fixed and safe for Hive and
// the log: it never holds the answer.
type answerError struct{ reason string }

func (e *answerError) Error() string { return e.reason }

func refuse(reason string) error { return &answerError{reason} }

// answerKind is the kind field of a user's answer.
const answerKind = "login-answer"

type answerBody struct {
	Version   *int   `json:"version"`
	Kind      string `json:"kind"`
	RequestID string `json:"request_id"`
	AccountID string `json:"account_id"`
	HostID    string `json:"host_id"`
	Answer    string `json:"answer"`
}

// openAnswer decrypts sealed (standard base64 of a binary age file) with the
// private key of the request and checks it against the request, account and
// host. It returns the user's answer.
func openAnswer(sealed, privateKey, requestID, account, hostID string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sealed))
	if err != nil {
		return "", refuse("the answer is not standard base64")
	}
	if len(raw) > maxSealedBytes {
		return "", refuse("the answer is too large")
	}
	id, err := age.ParseX25519Identity(privateKey)
	if err != nil {
		return "", errors.New("the request's private key is unusable")
	}
	r, err := age.Decrypt(bytes.NewReader(raw), id)
	if err != nil {
		return "", refuse("the answer cannot be decrypted with the request's key")
	}
	plain, err := io.ReadAll(io.LimitReader(r, maxSealedBytes+1))
	if err != nil || len(plain) > maxSealedBytes {
		return "", refuse("the answer cannot be decrypted with the request's key")
	}
	var b answerBody
	if json.Unmarshal(plain, &b) != nil {
		return "", refuse("the answer is not a JSON object")
	}
	switch {
	case b.Version == nil:
		return "", refuse("the answer has no version")
	case *b.Version != 1:
		return "", refuse("the answer has an unsupported version")
	case b.Kind != answerKind:
		return "", refuse("the answer has the wrong kind")
	case b.RequestID != requestID:
		return "", refuse("the answer is for another request")
	case b.AccountID != account:
		return "", refuse("the answer is for another account")
	case b.HostID != hostID:
		return "", refuse("the answer is for another host")
	case strings.TrimSpace(b.Answer) == "":
		return "", refuse("the answer is empty")
	}
	return b.Answer, nil
}
