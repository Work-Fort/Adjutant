// SPDX-License-Identifier: Apache-2.0

package network

import (
	"bytes"
	"crypto/tls"
	"encoding/pem"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/network/networktest"
)

func TestSetupRefusesBadFiles(t *testing.T) {
	ca := networktest.NewCA(t, "extra")
	caPEM, err := os.ReadFile(ca.File)
	if err != nil {
		t.Fatal(err)
	}
	cert := string(caPEM)
	const good = "HTTPS_PROXY=http://u:s3cret@proxy.corp.example:3128"
	for name, tc := range map[string]struct{ variable, content string }{
		"empty":                {ProxyFileEnv, ""},
		"only NO_PROXY":        {ProxyFileEnv, "NO_PROXY=proxy.corp.example\n"},
		"no value":             {ProxyFileEnv, "http://u:s3cret@proxy.corp.example\n"},
		"other name":           {ProxyFileEnv, good + "\nSOME_s3cret=x\n"},
		"lowercase name":       {ProxyFileEnv, strings.ToLower(good)},
		"export":               {ProxyFileEnv, "export " + good},
		"twice":                {ProxyFileEnv, good + "\n" + good + "\n"},
		"quoted":               {ProxyFileEnv, `HTTPS_PROXY="http://u:s3cret@proxy.corp.example:3128"`},
		"no scheme":            {ProxyFileEnv, "HTTPS_PROXY=proxy.corp.example:3128"},
		"socks":                {ProxyFileEnv, "HTTPS_PROXY=socks5://u:s3cret@proxy.corp.example"},
		"no host":              {ProxyFileEnv, "HTTPS_PROXY=http://u:s3cret@:3128"},
		"path":                 {ProxyFileEnv, "HTTPS_PROXY=http://proxy.corp.example/s3cret"},
		"password not encoded": {ProxyFileEnv, "HTTPS_PROXY=http://u:s3cret/%@proxy.corp.example"},
		"windows line ending":  {ProxyFileEnv, good + "\r\n"},
		"no certificate":       {ExtraCAFileEnv, ""},
		"not PEM":              {ExtraCAFileEnv, "s3cret"},
		"private key":          {ExtraCAFileEnv, cert + string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("s3cret")}))},
		"not a certificate":    {ExtraCAFileEnv, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("s3cret")}))},
		"second one cut off":   {ExtraCAFileEnv, cert + cert[:len(cert)/2]},
	} {
		t.Run(name, func(t *testing.T) {
			requireRefused(t, tc.variable, networktest.WriteFile(t, tc.content))
		})
	}
	for _, variable := range []string{ProxyFileEnv, ExtraCAFileEnv} {
		t.Run("missing "+variable, func(t *testing.T) {
			requireRefused(t, variable, filepath.Join(t.TempDir(), "missing"))
		})
		t.Run("unreadable "+variable, func(t *testing.T) {
			if os.Getuid() == 0 {
				t.Skip("root can read every file")
			}
			path := networktest.WriteFile(t, good)
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			requireRefused(t, variable, path)
		})
	}
}

// requireRefused checks that Setup fails without changing the environment or
// repeating the file, also when the other file is good.
func requireRefused(t *testing.T, variable, path string) {
	t.Helper()
	t.Setenv("ADJUTANT_STATE_DIR", t.TempDir())
	t.Setenv(ProxyFileEnv, networktest.WriteFile(t, "HTTPS_PROXY=http://good.example"))
	t.Setenv(ExtraCAFileEnv, networktest.NewCA(t, "good").File)
	t.Setenv(variable, path)
	before := os.Environ()
	err := Setup()
	if err == nil || !strings.HasPrefix(err.Error(), variable+": ") {
		t.Fatalf("error %v", err)
	}
	if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "corp.example") {
		t.Errorf("the error repeats the file: %v", err)
	}
	if !slices.Equal(before, os.Environ()) {
		t.Error("the environment changed")
	}
}

func TestSetupWithoutFilesChangesNothing(t *testing.T) {
	t.Setenv(ProxyFileEnv, "")
	t.Setenv(ExtraCAFileEnv, " ")
	t.Setenv("HTTPS_PROXY", "http://old.example")
	before := os.Environ()
	if err := Setup(); err != nil || !slices.Equal(before, os.Environ()) || Active() {
		t.Fatalf("err %v, environment changed: %v", err, !slices.Equal(before, os.Environ()))
	}
}

func requireEnv(t *testing.T, want map[string]string) {
	t.Helper()
	for name, value := range want {
		if got := os.Getenv(name); got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
}

func clearServices(t *testing.T) {
	for _, name := range serviceVars {
		t.Setenv(name, "")
	}
}

func TestSetupProxyVariables(t *testing.T) {
	networktest.InChild(t, func() {
		const proxy = "http://u:p%40$HOME'&;@proxy.corp.example:3128"
		clearServices(t)
		t.Setenv("HIVE_URL", "https://hive.internal:17443/x")
		t.Setenv("FLOW_URL", "https://FLOW.internal")
		t.Setenv("COMBINE_URL", "http://[fd00::1]:23234")
		t.Setenv("SHARKFIN_DAEMON", "sharkfin.internal:16443")
		t.Setenv("STARPORT_URL", "https://starport.internal:17500")
		t.Setenv("STARPORT_PYLON_URL", "https://pylon.internal")
		t.Setenv("all_proxy", "http://old.example")
		t.Setenv("http_proxy", "http://old.example")
		t.Setenv("NO_PROXY", "old.example")
		setup := func(content string) {
			t.Helper()
			t.Setenv(ProxyFileEnv, networktest.WriteFile(t, content))
			if err := Setup(); err != nil {
				t.Fatal(err)
			}
		}

		setup("HTTPS_PROXY=" + proxy + "\nNO_PROXY= .corp.example, flow.internal,,10.0.0.0/8\n")
		const noProxy = ".corp.example,flow.internal,10.0.0.0/8,localhost,127.0.0.1,::1,host.docker.internal,host.containers.internal,hive.internal,fd00::1,sharkfin.internal,starport.internal,pylon.internal"
		requireEnv(t, map[string]string{
			"HTTPS_PROXY": proxy, "https_proxy": proxy,
			"HTTP_PROXY": "", "http_proxy": "", "ALL_PROXY": "", "all_proxy": "",
			"NO_PROXY": noProxy, "no_proxy": noProxy,
		})

		// An agent command that is the runner itself sets it up again.
		setup("HTTPS_PROXY=" + proxy + "\nNO_PROXY=" + noProxy)
		requireEnv(t, map[string]string{"NO_PROXY": noProxy})

		setup("HTTP_PROXY=http://a.example\nHTTPS_PROXY=\nNO_PROXY=a.example,*")
		requireEnv(t, map[string]string{"http_proxy": "http://a.example", "HTTPS_PROXY": "", "NO_PROXY": "*"})
	})
}

// bundleNames returns the names of the test CAs in a bundle.
func bundleNames(t *testing.T, path string, cas map[string]*networktest.CA) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for name, ca := range cas {
		one, err := os.ReadFile(ca.File)
		if err != nil {
			t.Fatal(err)
		}
		for range bytes.Count(data, one) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return strings.Join(names, " ")
}

func TestSetupCertificates(t *testing.T) {
	networktest.InChild(t, func() {
		clearServices(t)
		cas := map[string]*networktest.CA{}
		for _, name := range []string{"system", "extra", "git", "curl", "node"} {
			cas[name] = networktest.NewCA(t, name)
		}
		state := t.TempDir()
		t.Setenv("ADJUTANT_STATE_DIR", state)
		t.Setenv(ProxyFileEnv, "")
		t.Setenv(ExtraCAFileEnv, cas["extra"].File)
		t.Setenv("SSL_CERT_FILE", cas["system"].File)
		t.Setenv("REQUESTS_CA_BUNDLE", "")
		t.Setenv("CURL_CA_BUNDLE", "")
		t.Setenv("GIT_SSL_CAINFO", "")
		t.Setenv("NODE_EXTRA_CA_CERTS", "")
		t.Setenv("GIT_CONFIG_COUNT", "1")
		t.Setenv("GIT_CONFIG_KEY_0", "safe.directory")
		bundle := filepath.Join(state, "network", "ca-bundle.pem")
		for range 2 { // the second time like an agent command that is the runner itself
			if err := Setup(); err != nil {
				t.Fatal(err)
			}
			requireEnv(t, map[string]string{
				"SSL_CERT_FILE": bundle, "CURL_CA_BUNDLE": bundle, "REQUESTS_CA_BUNDLE": bundle,
				"NODE_EXTRA_CA_CERTS": cas["extra"].File,
				"GIT_CONFIG_KEY_0":    "safe.directory", "GIT_CONFIG_KEY_1": "http.sslCAInfo", "GIT_CONFIG_VALUE_1": bundle,
			})
			if got := bundleNames(t, bundle, cas); got != "extra system" {
				t.Errorf("bundle has %q", got)
			}
		}
		if info, err := os.Stat(filepath.Dir(bundle)); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("folder of the bundle: %v %v", info.Mode(), err)
		}

		// CA files that are already set keep working.
		t.Setenv("SSL_CERT_FILE", cas["system"].File)
		t.Setenv("CURL_CA_BUNDLE", cas["curl"].File)
		t.Setenv("GIT_SSL_CAINFO", cas["git"].File)
		t.Setenv("NODE_EXTRA_CA_CERTS", cas["node"].File)
		if err := Setup(); err != nil {
			t.Fatal(err)
		}
		if got := bundleNames(t, bundle, cas); got != "curl extra git system" {
			t.Errorf("bundle has %q", got)
		}
		if got := bundleNames(t, os.Getenv("NODE_EXTRA_CA_CERTS"), cas); got != "extra node" {
			t.Errorf("Node.js file has %q", got)
		}

		t.Setenv("ADJUTANT_STATE_DIR", cas["system"].File) // not a folder
		if err := Setup(); err == nil {
			t.Error("no error without a bundle")
		}
	})
}

// After the runner dropped to its own user, tools get the bundle through a shared
// folder: its group can read the file, others cannot, and the state folder that
// tools cannot enter has no part in it.
func TestToolDirCertificates(t *testing.T) {
	networktest.InChild(t, func() {
		clearServices(t)
		extra, system := networktest.NewCA(t, "extra"), networktest.NewCA(t, "system")
		state, tools := t.TempDir(), t.TempDir()
		t.Setenv("ADJUTANT_STATE_DIR", state)
		t.Setenv(ProxyFileEnv, "")
		t.Setenv(ExtraCAFileEnv, extra.File)
		t.Setenv("SSL_CERT_FILE", system.File)
		for _, name := range []string{"REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO", "NODE_EXTRA_CA_CERTS"} {
			t.Setenv(name, "")
		}
		t.Setenv("GIT_CONFIG_COUNT", "0")
		UseToolDir(tools)
		defer UseToolDir("")
		check := func() {
			t.Helper()
			bundle := os.Getenv("SSL_CERT_FILE")
			if filepath.Dir(bundle) != tools {
				t.Fatalf("bundle is %s, not in the tools' folder", bundle)
			}
			if info, err := os.Stat(bundle); err != nil || info.Mode().Perm() != 0o640 {
				t.Errorf("bundle: %v %v, want mode 0640", info, err)
			}
			if got := bundleNames(t, bundle, map[string]*networktest.CA{"extra": extra, "system": system}); got != "extra system" {
				t.Errorf("bundle has %q", got)
			}
		}
		if err := Setup(); err != nil {
			t.Fatal(err)
		}
		check()
		cleanup, err := SetupTemporary()
		if err != nil {
			t.Fatal(err)
		}
		cleanup() // must not take the bundle from a runner that shares the folder
		check()
		if left, err := os.ReadDir(state); err != nil || len(left) != 0 {
			t.Errorf("state folder: %v %v, want it empty", left, err)
		}
	})
}

// The programs that agents use reach a vendor only through the proxy, and the
// WorkFort services directly with their own CA.
func TestProgramsUseTheProxy(t *testing.T) {
	networktest.InChild(t, func() {
		for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
			programsUseTheProxy(t, version)
		}
	})
}

func programsUseTheProxy(t *testing.T, version uint16) {
	system, extra, workfort := networktest.NewCA(t, "system"), networktest.NewCA(t, "extra"), networktest.NewCA(t, "workfort")
	proxy := networktest.NewProxy(t, extra, version, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	})
	combine := networktest.NewServer(t, workfort)
	clearServices(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ADJUTANT_STATE_DIR", t.TempDir())
	t.Setenv("SSL_CERT_FILE", system.File)
	t.Setenv("CURL_CA_BUNDLE", "")
	t.Setenv("REQUESTS_CA_BUNDLE", "")
	t.Setenv("NODE_EXTRA_CA_CERTS", "")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	t.Setenv("COMBINE_URL", combine.URL)
	t.Setenv("GIT_SSL_CAINFO", workfort.File)
	t.Setenv(ExtraCAFileEnv, extra.File)
	t.Setenv(ProxyFileEnv, networktest.WriteFile(t, "HTTP_PROXY="+proxy.URL+"\nHTTPS_PROXY="+proxy.URL+"\n"))
	if err := Setup(); err != nil {
		t.Fatal(err)
	}

	name := tls.VersionName(version)
	for _, tc := range []struct{ program, command, want string }{
		{"curl", "curl -fsS https://vendor.example/a", name + " https://vendor.example/a"},
		{"curl", "curl -fsS http://vendor.example/a", "http://vendor.example/a"},
		// The answer is not a repository, but the request arrived.
		{"git", "git ls-remote https://vendor.example/r || true", name + " https://vendor.example/r/info/refs"},
		{"npm", "npm ping --registry https://vendor.example/", name + " https://vendor.example/-/ping"},
	} {
		if _, err := exec.LookPath(tc.program); err != nil {
			t.Logf("%s is not installed", tc.program)
			continue
		}
		out, err := exec.Command("bash", "-c", tc.command).CombinedOutput()
		if got := proxy.Requests(); err != nil || !slices.Contains(got, tc.want) {
			t.Errorf("%s: %v, requests %q\n%s", tc.command, err, got, out)
		}
	}

	out, _ := exec.Command("git", "ls-remote", combine.URL+"/r").CombinedOutput()
	if got := combine.Requests(); !slices.Contains(got, "/r/info/refs") {
		t.Errorf("git did not reach Combine directly: %s", out)
	}
	// The proxy's CA is not good enough for Combine.
	impostor := networktest.NewServer(t, extra)
	t.Setenv("COMBINE_URL", impostor.URL)
	t.Setenv("GIT_SSL_CAINFO", workfort.File)
	if err := Setup(); err != nil {
		t.Fatal(err)
	}
	_ = exec.Command("git", "ls-remote", impostor.URL+"/r").Run()
	if got := append(impostor.Requests(), proxy.Requests()...); len(got) != 0 {
		t.Errorf("git trusted the wrong CA for Combine, or used the proxy: %q", got)
	}

	// Programs print the address of a proxy that does not answer.
	proxy.Close()
	out, _ = exec.Command("curl", "-vsS", "https://vendor.example/a").CombinedOutput()
	if len(out) == 0 || !strings.Contains(string(out), "127.0.0.1") {
		t.Errorf("curl did not print the address: %s", out)
	}
	if got := Redact(string(out)); strings.Contains(got, "127.0.0.1") || strings.Contains(got, "s3cret") {
		t.Errorf("not redacted: %s", got)
	}
}

func TestRedactLines(t *testing.T) {
	networktest.InChild(t, func() {
		t.Setenv(ProxyFileEnv, networktest.WriteFile(t, "HTTPS_PROXY=http://me:p%40ss@Proxy.corp.example:3128"))
		if err := Setup(); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		w := RedactLines(&out)
		for _, part := range []string{"to http://me:p%40", "ss@Proxy.corp.example:3128 or proxy.corp.ex", "ample\npassword p@ss, ", "bWU6cEBzcw==\nend p@s"} {
			if _, err := w.Write([]byte(part)); err != nil {
				t.Fatal(err)
			}
		}
		if got, want := out.String(), "to [proxy] or [proxy]\npassword [proxy], [proxy]\n"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
		_, _ = w.Write([]byte("s"))
		w.Flush()
		if !strings.HasSuffix(out.String(), "\nend [proxy]") {
			t.Errorf("got %q", out.String())
		}
	})
}

// Without a password, the user name can be an access token.
func TestRedactUserWithoutPassword(t *testing.T) {
	networktest.InChild(t, func() {
		for _, userinfo := range []string{"tok%40en", "tok%40en:"} {
			t.Setenv(ProxyFileEnv, networktest.WriteFile(t, "HTTPS_PROXY=http://"+userinfo+"@proxy.corp.example:3128"))
			if err := Setup(); err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{"http://" + userinfo + "@proxy.corp.example:3128", "tok%40en", "tok@en", "dG9rQGVuOg=="} {
				if got := Redact("a " + secret + " b"); got != "a [proxy] b" {
					t.Errorf("%s: %q became %q", userinfo, secret, got)
				}
			}
		}
		// An empty user name must not hide anything else.
		t.Setenv(ProxyFileEnv, networktest.WriteFile(t, "HTTPS_PROXY=http://@proxy.corp.example:3128"))
		if err := Setup(); err != nil {
			t.Fatal(err)
		}
		if got := Redact("a: b"); got != "a: b" {
			t.Errorf("got %q", got)
		}
	})
}
