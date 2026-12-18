// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func testCert(t *testing.T, cn string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn, Organization: []string{"test"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "client.crt")
	writeFile(t, path, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	return path
}

func TestIdentityHint(t *testing.T) {
	root := t.TempDir()
	cfg := filepath.Join(root, "ws", ".sharkfin", "config.yaml")
	writeFile(t, cfg, "server: https://chat.example\n# identity: commented\nnested:\n  identity: inner\nidentity: \"from-config\" # comment\n")
	// A key file next to the config must never be read or named.
	writeFile(t, filepath.Join(root, "ws", ".sharkfin", "identities", "from-config"), "sfk_secret")
	deep := filepath.Join(root, "ws", "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	cert := testCert(t, "flow-worker-7")
	fqdnCert := testCert(t, "combine-dev.agents.example.net")
	keyPath := filepath.Join(t.TempDir(), "client.key")
	writeFile(t, keyPath, "sfk_secret_key")

	for _, tc := range []struct {
		name string
		env  map[string]string
		dir  string
		want []string
	}{
		{"env", map[string]string{"SHARKFIN_IDENTITY": "adjutant-dev", "SHARKFIN_CLIENT_CERT": cert}, deep,
			[]string{`"adjutant-dev"`, "SHARKFIN_IDENTITY"}},
		{"config", map[string]string{"SHARKFIN_CLIENT_CERT": cert}, deep,
			[]string{`"from-config"`, cfg}},
		{"cert", map[string]string{"SHARKFIN_CLIENT_CERT": cert, "SHARKFIN_CLIENT_KEY": keyPath}, root,
			[]string{`"flow-worker-7"`, "SHARKFIN_CLIENT_CERT", cert}},
		{"certfqdn", map[string]string{"SHARKFIN_CLIENT_CERT": fqdnCert}, root,
			[]string{`"combine-dev"`, "first label", "SHARKFIN_CLIENT_CERT"}},
		{"badcert", map[string]string{"SHARKFIN_CLIENT_CERT": keyPath}, root,
			[]string{"unknown", "no certificate found"}},
		{"default", nil, root, []string{"default from ~/.config/sharkfin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := identityHint(func(k string) string { return tc.env[k] }, tc.dir)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("identityHint = %q, want it to contain %q", got, w)
				}
			}
			if strings.Contains(got, "sfk_") || strings.Contains(got, "identities") {
				t.Errorf("identityHint = %q names a key", got)
			}
		})
	}
}

func TestUsernameFromCN(t *testing.T) {
	for cn, want := range map[string]string{
		"combine-dev.agents.example.net": "combine-dev",
		" combine-dev .agents":           "combine-dev",
		"flow-worker-7":                  "flow-worker-7",
		"":                               "",
		".example":                       "",
	} {
		if got := usernameFromCN(cn); got != want {
			t.Errorf("usernameFromCN(%q) = %q, want %q", cn, got, want)
		}
	}
}

func TestYAMLTopValue(t *testing.T) {
	for doc, want := range map[string]string{
		"identity: plain\n":           "plain",
		"identity: 'single'\n":        "single",
		"identity: plain # note\n":    "plain",
		"identity:\n":                 "",
		"  identity: nested\n":        "",
		"server: x\r\nidentity: crlf": "crlf",
	} {
		if got := yamlTopValue(doc, "identity"); got != want {
			t.Errorf("yamlTopValue(%q) = %q, want %q", doc, got, want)
		}
	}
}
