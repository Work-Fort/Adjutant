// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// identityHint names the Sharkfin identity the CLI most likely used, for the
// log line of a policy refusal. It follows the CLI's own order: the
// SHARKFIN_IDENTITY variable, the identity of the first .sharkfin/config.yaml
// found walking up from dir, the first label of the subject CN of the
// SHARKFIN_CLIENT_CERT certificate (the Sharkfin username), else the default from ~/.config/sharkfin. It never reads a key:
// neither identities/<name> files nor SHARKFIN_CLIENT_KEY.
func identityHint(getenv func(string) string, dir string) string {
	if id := strings.TrimSpace(getenv("SHARKFIN_IDENTITY")); id != "" {
		return fmt.Sprintf("%q (SHARKFIN_IDENTITY)", id)
	}
	if path, id := configIdentity(dir); path != "" {
		if id == "" {
			return fmt.Sprintf("none named in %s", path)
		}
		return fmt.Sprintf("%q (%s)", id, path)
	}
	if path := strings.TrimSpace(getenv("SHARKFIN_CLIENT_CERT")); path != "" {
		cn, err := certCN(path)
		if err != nil {
			return fmt.Sprintf("unknown (SHARKFIN_CLIENT_CERT %s: %v)", path, err)
		}
		return fmt.Sprintf("%q (first label of the CN of SHARKFIN_CLIENT_CERT %s)", usernameFromCN(cn), path)
	}
	return "default from ~/.config/sharkfin"
}

// configIdentity finds the first .sharkfin/config.yaml in dir or above and
// returns its path and its top-level identity value ("" if it has none).
func configIdentity(dir string) (path, identity string) {
	if dir == "" {
		return "", ""
	}
	for {
		p := filepath.Join(dir, ".sharkfin", "config.yaml")
		if data, err := os.ReadFile(p); err == nil {
			return p, yamlTopValue(string(data), "identity")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ""
		}
		dir = parent
	}
}

// yamlTopValue reads a top-level "key: value" scalar from simple YAML.
func yamlTopValue(doc, key string) string {
	for _, line := range strings.Split(doc, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok || k != key {
			continue // also skips indented (nested) keys
		}
		v = strings.TrimSpace(v)
		if q := v[:min(1, len(v))]; q == `"` || q == "'" {
			if end := strings.Index(v[1:], q); end >= 0 {
				return v[1 : 1+end]
			}
		}
		if i := strings.Index(v, " #"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		return v
	}
	return ""
}

// certCN returns the subject common name of the first certificate in the PEM
// file at path (a public certificate, never a key).
func certCN(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return "", fmt.Errorf("no certificate found")
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return "", err
		}
		return cert.Subject.CommonName, nil
	}
}

// usernameFromCN returns the Sharkfin username a certificate CN stands for: its
// first label, the part before the first "." (trimmed), so a CN of
// "combine-dev.agents.example" is the user "combine-dev".
func usernameFromCN(cn string) string {
	name, _, _ := strings.Cut(strings.TrimSpace(cn), ".")
	return strings.TrimSpace(name)
}

// runnerIdentityHint is identityHint for this process.
func runnerIdentityHint() string {
	dir, _ := os.Getwd()
	return identityHint(os.Getenv, dir)
}
