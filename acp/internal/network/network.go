// SPDX-License-Identifier: Apache-2.0

// Package network applies the proxy and the extra certificates of a company
// network to the runner and to every program it starts. The package is the same
// in adjutant-native and adjutant-acp, except for transport.go.
package network

import (
	"bytes"
	"cmp"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// The environment only holds paths, because a proxy URL can contain a password.
const (
	// ProxyFileEnv names a file with HTTP_PROXY, HTTPS_PROXY and NO_PROXY.
	ProxyFileEnv = "ADJUTANT_PROXY_FILE"
	// ExtraCAFileEnv names a PEM file with certificates to trust in addition to
	// the normal ones.
	ExtraCAFileEnv = "ADJUTANT_EXTRA_CA_FILE"
)

// serviceVars hold the URLs of the WorkFort services, which are always reached
// directly and keep their own CA settings.
var serviceVars = []string{"HIVE_URL", "FLOW_URL", "COMBINE_URL", "COMBINE_SERVER_URL", "SHARKFIN_DAEMON", "SHARKFIN_URL", "NEXUS_URL", "STARPORT_URL", "STARPORT_PYLON_URL"}

// systemCAFiles is where the normal certificates can be. The first is used.
var systemCAFiles = []string{
	"/etc/ssl/certs/ca-certificates.crt",
	"/etc/pki/tls/certs/ca-bundle.crt",
	"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
	"/etc/ssl/ca-bundle.pem",
	"/etc/ssl/cert.pem",
}

// toolDir is set by UseToolDir.
var toolDir string

// UseToolDir makes Setup and SetupTemporary put the certificate bundles in dir,
// readable by dir's group. After the runner dropped to its own user, tools cannot
// read its state and temporary directories, but every program it starts gets the
// bundles' paths. dir must be the runner's, with the tool group and setgid.
func UseToolDir(dir string) { toolDir = dir }

// Setup reads the files named by ADJUTANT_PROXY_FILE and ADJUTANT_EXTRA_CA_FILE
// and changes the environment of this process, which every program it starts
// inherits. Call it before any use of the network: Go reads the proxy variables
// and the system certificates only once. Without the two variables it does
// nothing. After an error the runner must not continue. Errors never contain
// what is in the proxy file, and from then on the log does not either.
func Setup() error {
	if toolDir != "" {
		return setup(toolDir)
	}
	return setup(filepath.Join(cmp.Or(strings.TrimSpace(os.Getenv("ADJUTANT_STATE_DIR")), "/state"), "network"))
}

// SetupTemporary is Setup for a run that must not write to the state directory.
// Call cleanup when no program needs the certificates any more.
func SetupTemporary() (cleanup func(), err error) {
	if strings.TrimSpace(os.Getenv(ExtraCAFileEnv)) == "" {
		return func() {}, setup("")
	}
	if toolDir != "" {
		return func() {}, setup(toolDir) // shared with a runner in this container
	}
	dir, err := os.MkdirTemp("", "adjutant-network-*")
	if err != nil {
		return func() {}, err
	}
	return func() { _ = os.RemoveAll(dir) }, setup(dir)
}

// setup is Setup with the directory for certificate bundles.
func setup(dir string) error {
	proxyFile := strings.TrimSpace(os.Getenv(ProxyFileEnv))
	caFile := strings.TrimSpace(os.Getenv(ExtraCAFileEnv))

	// Check both files before anything changes.
	var proxy proxySettings
	var extra [][]byte
	var err error
	if proxyFile != "" {
		if proxy, err = readProxyFile(proxyFile); err != nil {
			return fmt.Errorf("%s: %w", ProxyFileEnv, err)
		}
	}
	if caFile != "" {
		if extra, err = readExtraCAs(caFile); err != nil {
			return fmt.Errorf("%s: %w", ExtraCAFileEnv, err)
		}
	}

	if proxyFile != "" {
		if err := proxy.apply(); err != nil {
			return fmt.Errorf("%s: %w", ProxyFileEnv, err)
		}
		log.SetOutput(RedactLines(log.Writer()))
	}
	if caFile != "" {
		if err := trust(dir, caFile, extra); err != nil {
			return fmt.Errorf("%s: %w", ExtraCAFileEnv, err)
		}
	}
	return nil
}

type proxySettings struct {
	http, https string
	noProxy     []string
}

// readProxyFile reads one NAME=value per line. Values are taken literally.
func readProxyFile(path string) (proxySettings, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return proxySettings{}, err
	}
	values := map[string]string{}
	for i, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		name, value, found := strings.Cut(line, "=")
		switch {
		case !found || !slices.Contains([]string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"}, name):
			return proxySettings{}, fmt.Errorf("line %d is not HTTP_PROXY=, HTTPS_PROXY= or NO_PROXY= with a value", i+1)
		case strings.ContainsFunc(value, unicode.IsControl):
			return proxySettings{}, fmt.Errorf("%s contains a control character, such as a Windows line ending", name)
		}
		if _, twice := values[name]; twice {
			return proxySettings{}, fmt.Errorf("%s is there twice", name)
		}
		values[name] = value
	}
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY"} {
		if values[name] != "" && !validProxy(values[name]) {
			return proxySettings{}, fmt.Errorf("%s is not a valid proxy URL: it needs http:// or https:// and a host, and special characters in the user name and password must be URL-encoded", name)
		}
	}
	if values["HTTP_PROXY"] == "" && values["HTTPS_PROXY"] == "" {
		return proxySettings{}, errors.New("the file has neither HTTP_PROXY nor HTTPS_PROXY")
	}
	return proxySettings{values["HTTP_PROXY"], values["HTTPS_PROXY"], strings.Split(values["NO_PROXY"], ",")}, nil
}

func validProxy(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" &&
		(u.Path == "" || u.Path == "/") && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

// apply sets the proxy variables. The file replaces all of them, so that no
// program takes another way than the file says.
func (p proxySettings) apply() error {
	hide(p.http, p.https)
	for _, v := range []struct{ name, value string }{
		{"HTTP_PROXY", p.http}, {"HTTPS_PROXY", p.https}, {"ALL_PROXY", ""}, {"NO_PROXY", noProxyList(p.noProxy)},
	} {
		// Programs differ in which case they read; curl only reads http_proxy.
		for _, name := range []string{v.name, strings.ToLower(v.name)} {
			if v.value == "" {
				os.Unsetenv(name)
			} else if err := os.Setenv(name, v.value); err != nil {
				return err
			}
		}
	}
	return nil
}

// noProxyList adds this machine, also as containers see it, and the hosts of the
// WorkFort services to hosts.
func noProxyList(hosts []string) string {
	hosts = append(slices.Clone(hosts), "localhost", "127.0.0.1", "::1", "host.docker.internal", "host.containers.internal")
	for _, u := range serviceURLs() {
		hosts = append(hosts, u.Hostname())
	}
	var list []string
	for _, host := range hosts {
		host = strings.TrimSpace(host)
		if host == "*" {
			return "*" // curl only understands it alone
		}
		if host != "" && !slices.ContainsFunc(list, func(h string) bool { return strings.EqualFold(h, host) }) {
			list = append(list, host)
		}
	}
	return strings.Join(list, ",")
}

func serviceURLs() []*url.URL {
	var urls []*url.URL
	for _, name := range serviceVars {
		raw := strings.TrimSpace(os.Getenv(name))
		if raw != "" && !strings.Contains(raw, "://") {
			raw = "https://" + raw
		}
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			urls = append(urls, u)
		}
	}
	return urls
}

const certificateType = "CERTIFICATE"

// readExtraCAs returns the DER form of the certificates in path. Every PEM block
// must be a valid certificate.
func readExtraCAs(path string) ([][]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	certs, blocks := decodeCerts(data)
	// pem.Decode skips blocks that it cannot read.
	if len(certs) != blocks || blocks != bytes.Count(data, []byte("-----BEGIN ")) {
		return nil, errors.New("the file contains something that is not a certificate, or a damaged one")
	}
	if len(certs) == 0 {
		return nil, errors.New("the file contains no certificates")
	}
	for i, der := range certs {
		if _, err := x509.ParseCertificate(der); err != nil {
			return nil, fmt.Errorf("certificate %d is not valid", i+1)
		}
	}
	return certs, nil
}

// decodeCerts returns the certificates in data and the number of PEM blocks.
func decodeCerts(data []byte) (certs [][]byte, blocks int) {
	for {
		var block *pem.Block
		if block, data = pem.Decode(data); block == nil {
			return certs, blocks
		}
		blocks++
		if block.Type == certificateType {
			certs = append(certs, block.Bytes)
		}
	}
}

func readCerts(path string) [][]byte {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	certs, _ := decodeCerts(data)
	return certs
}

// trust makes programs trust the extra certificates on top of those they trust
// now. The bundles are written to dir.
func trust(dir, caFile string, extra [][]byte) error {
	caFile, err := filepath.Abs(caFile)
	if err != nil {
		return err
	}
	// Without the normal certificates, the bundle would replace them.
	bundle := readCerts(os.Getenv("SSL_CERT_FILE"))
	for _, file := range systemCAFiles {
		if len(bundle) > 0 {
			break
		}
		bundle = readCerts(file)
	}
	if len(bundle) == 0 {
		return errors.New("the normal certificates of this system were not found")
	}
	bundle = append(bundle, extra...)
	for _, name := range []string{"CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "GIT_SSL_CAINFO"} {
		bundle = append(bundle, readCerts(os.Getenv(name))...)
	}
	bundleFile, err := writeCerts(dir, "ca-bundle.pem", bundle)
	if err != nil {
		return err
	}

	// Node.js adds this file to the certificates it has built in.
	nodeFile := caFile
	if old := os.Getenv("NODE_EXTRA_CA_CERTS"); old != caFile {
		if certs := readCerts(old); len(certs) > 0 {
			if nodeFile, err = writeCerts(dir, "node-extra-ca.pem", append(certs, extra...)); err != nil {
				return err
			}
		}
	}

	env := append(gitCAEnv(bundleFile),
		[2]string{"SSL_CERT_FILE", bundleFile}, // OpenSSL, Go
		[2]string{"CURL_CA_BUNDLE", bundleFile},
		[2]string{"REQUESTS_CA_BUNDLE", bundleFile}, // Python
		[2]string{"NODE_EXTRA_CA_CERTS", nodeFile})
	for _, kv := range env {
		if err := os.Setenv(kv[0], kv[1]); err != nil {
			return err
		}
	}
	return os.Unsetenv("GIT_SSL_CAINFO")
}

// gitCAEnv returns the variables that make git trust bundleFile. They are git
// settings, because GIT_SSL_CAINFO would override the CA file that is set for a
// single server. A GIT_SSL_CAINFO from before stays the only one for the
// WorkFort services.
func gitCAEnv(bundleFile string) [][2]string {
	settings := [][2]string{{"http.sslCAInfo", bundleFile}, {"http.proxySSLCAInfo", bundleFile}}
	if old := os.Getenv("GIT_SSL_CAINFO"); old != "" {
		for _, u := range serviceURLs() {
			settings = append(settings, [2]string{"http." + u.Scheme + "://" + u.Host + "/.sslCAInfo", old})
		}
	}
	n, _ := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	var env [][2]string
	for _, s := range settings {
		env = append(env,
			[2]string{fmt.Sprintf("GIT_CONFIG_KEY_%d", n), s[0]},
			[2]string{fmt.Sprintf("GIT_CONFIG_VALUE_%d", n), s[1]})
		n++
	}
	return append(env, [2]string{"GIT_CONFIG_COUNT", strconv.Itoa(n)})
}

// writeCerts replaces dir/name atomically with certs, each of them once.
func writeCerts(dir, name string, certs [][]byte) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".ca-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	seen := map[string]bool{}
	var out bytes.Buffer
	for _, der := range certs {
		if !seen[string(der)] {
			seen[string(der)] = true
			_ = pem.Encode(&out, &pem.Block{Type: certificateType, Bytes: der})
		}
	}
	_, err = tmp.Write(out.Bytes())
	if toolDir != "" {
		err = errors.Join(err, tmp.Chmod(0o640))
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	return path, os.Rename(tmp.Name(), path)
}

// secretForms returns every form in which a proxy URL's address and credentials
// can show up in the output of a program. The user name alone is only one of them
// without a password, because then it can be an access token.
func secretForms(raw string) []string {
	u, err := url.Parse(raw)
	if raw == "" || err != nil {
		return nil
	}
	forms := []string{raw, u.Host, u.Hostname(), strings.ToLower(u.Hostname())}
	user := u.User.Username()
	password, _ := u.User.Password()
	if user != "" || password != "" {
		_, rest, _ := strings.Cut(raw, "://")
		userinfo, _, _ := strings.Cut(rest, "@")
		encodedUser, encodedPassword, _ := strings.Cut(userinfo, ":")
		plain := user + ":" + password
		forms = append(forms, userinfo, plain, base64.StdEncoding.EncodeToString([]byte(plain)))
		if password != "" {
			forms = append(forms, encodedPassword, password)
		} else {
			forms = append(forms, encodedUser, user)
		}
	}
	return slices.DeleteFunc(forms, func(s string) bool { return s == "" })
}
