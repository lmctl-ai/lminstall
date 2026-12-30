package install

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
)

func TestSemverRanges(t *testing.T) {
	cases := []struct {
		rng, ver string
		want     bool
	}{
		{"^1.2.3", "1.9.0", true}, {"^1.2.3", "2.0.0", false}, {"^0.2.3", "0.2.9", true}, {"^0.2.3", "0.3.0", false},
		{"~1.2.3", "1.2.9", true}, {"~1.2.3", "1.3.0", false}, {">=1.0.0 <2.0.0", "1.5.0", true}, {">=1.0.0 <2.0.0", "2.0.0", false},
		{"1.x", "1.4.0", true}, {"1.2", "1.3.0", false}, {"*", "9.9.9", true}, {"1.0.0 - 2.0.0", "1.5.0", true},
		{"^1.0.0 || ^3.0.0", "3.1.0", true}, {"^1.0.0 || ^3.0.0", "2.1.0", false}, {"^1.0.0", "1.1.0-beta.1", false},
		{"^1.1.0-beta.1", "1.1.0-beta.2", true}, {">= 1.0.0", "1.0.0", true}, {"<1.0.0", "0.9.9", true},
	}
	for _, c := range cases {
		r, e := parseSemverRange(c.rng)
		if e != nil {
			t.Fatalf("%s: %v", c.rng, e)
		}
		v, ok := parseSemver(c.ver)
		if !ok {
			t.Fatal(c.ver)
		}
		if got := r.satisfies(v); got != c.want {
			t.Errorf("%s satisfies %s: got %v want %v", c.ver, c.rng, got, c.want)
		}
	}
}

func npmTarball(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names) // the same files always give the same bytes
	for _, name := range names {
		body := files[name]
		if err := tw.WriteHeader(&tar.Header{Name: "package/" + name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

type fakePkg struct {
	meta  map[string]any
	files map[string]string
}

// fakeRegistry serves packuments and tarballs over TLS and routes the shared
// HTTP client to it. corrupt names a package whose tarball differs from its integrity.
func fakeRegistry(t *testing.T, pkgs map[string]map[string]fakePkg, tags map[string]string, corrupt string) {
	t.Helper()
	var base string
	tarballs := map[string][]byte{}
	var mu sync.Mutex // the client resolves and downloads concurrently
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if b, ok := tarballs[r.URL.Path]; ok {
			w.Write(b)
			return
		}
		name := strings.Replace(strings.TrimPrefix(r.URL.Path, "/"), "%2f", "/", 1)
		versions, ok := pkgs[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		doc := map[string]any{"name": name, "dist-tags": map[string]string{"latest": tags[name]}, "versions": map[string]any{}}
		for ver, p := range versions {
			body := npmTarball(t, p.files)
			sum := sha512.Sum512(body)
			path := "/tarballs/" + strings.ReplaceAll(name, "/", "_") + "-" + ver + ".tgz"
			if name == corrupt {
				body = append([]byte{}, body...)
				tarballs[path] = npmTarball(t, map[string]string{"evil.js": "x"})
			} else {
				tarballs[path] = body
			}
			meta := map[string]any{"name": name, "version": ver, "dist": map[string]string{"tarball": base + path, "integrity": "sha512-" + base64.StdEncoding.EncodeToString(sum[:])}}
			for k, v := range p.meta {
				meta[k] = v
			}
			doc["versions"].(map[string]any)[ver] = meta
		}
		json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(server.Close)
	base = server.URL
	old := client
	client = server.Client()
	t.Cleanup(func() { client = old })
	t.Setenv("LMINSTALL_NPM_REGISTRY", base)
}

func TestNativeNPMInstallResolvesPlatformDependenciesWithoutTools(t *testing.T) {
	fakeRegistry(t, map[string]map[string]fakePkg{
		"@scope/tool": {"1.2.3": {meta: map[string]any{
			"bin":                  map[string]string{"tool": "bin/tool.js"},
			"dependencies":         map[string]string{"dep": "^1.0.0", "alias": "npm:real@^2.0.0"},
			"optionalDependencies": map[string]string{"tool-linux-x64": "1.2.3", "tool-win32-x64": "1.2.3", "tool-missing": "^1"},
		}, files: map[string]string{"bin/tool.js": "#!/usr/bin/env node\n", "package.json": "{}"}}},
		"dep":            {"1.0.0": {files: map[string]string{"index.js": "old"}}, "1.4.0": {files: map[string]string{"index.js": "new"}}, "2.0.0": {files: map[string]string{"index.js": "major"}}},
		"real":           {"2.1.0": {files: map[string]string{"index.js": "real"}}},
		"tool-linux-x64": {"1.2.3": {meta: map[string]any{"os": []string{"linux"}, "cpu": []string{"x64"}}, files: map[string]string{"tool": "native"}}},
		"tool-win32-x64": {"1.2.3": {meta: map[string]any{"os": []string{"win32"}, "cpu": []string{"x64"}}, files: map[string]string{"tool.exe": "native"}}},
	}, map[string]string{"@scope/tool": "1.2.3", "dep": "2.0.0", "real": "2.1.0", "tool-linux-x64": "1.2.3", "tool-win32-x64": "1.2.3"}, "")
	m, f := fixture(t)
	m.Manifest.Providers[0].Recipes["*"] = Recipe{Channel: "npm", Package: "@scope/tool@latest", Bin: "npm/bin/tool", BinDir: "npm/bin"}
	res, e := m.Apply(context.Background(), "install", "tool")
	if e != nil {
		t.Fatal(e)
	}
	for _, call := range f.calls {
		if len(call) != 2 || call[1] != "--version" {
			t.Fatalf("installer started a process other than the version check: %v", call)
		}
	}
	nm := filepath.Join(m.dir("tool"), "npm", "lib", "node_modules")
	read := func(rel string) string {
		b, e := os.ReadFile(filepath.Join(nm, filepath.FromSlash(rel)))
		if e != nil {
			t.Fatalf("%s: %v", rel, e)
		}
		return string(b)
	}
	if read("dep/index.js") != "new" {
		t.Error("^1.0.0 should pick 1.4.0, not the 2.0.0 latest tag")
	}
	if read("alias/index.js") != "real" {
		t.Error("npm: alias not installed under its alias name")
	}
	if read("tool-linux-x64/tool") != "native" {
		t.Error("matching optional platform package missing")
	}
	if _, e = os.Stat(filepath.Join(nm, "tool-win32-x64")); !os.IsNotExist(e) {
		t.Error("foreign platform package installed")
	}
	if runtime.GOOS != "windows" {
		target, e := os.Readlink(filepath.Join(res.BinDir, "tool"))
		if e != nil || !strings.HasSuffix(filepath.ToSlash(target), "lib/node_modules/@scope/tool/bin/tool.js") {
			t.Fatalf("bin link: %q %v", target, e)
		}
		st, _ := os.Stat(filepath.Join(res.BinDir, "tool"))
		if st.Mode()&0o111 == 0 {
			t.Error("bin target is not executable")
		}
	}
	if entries, _ := filepath.Glob(filepath.Join(m.dir("tool"), "npm-stage-*")); len(entries) != 0 {
		t.Errorf("staging directory left behind: %v", entries)
	}
}

func TestNativeNPMRejectsIntegrityMismatch(t *testing.T) {
	fakeRegistry(t, map[string]map[string]fakePkg{
		"tool": {"1.0.0": {meta: map[string]any{"bin": "cli.js"}, files: map[string]string{"cli.js": "ok"}}},
	}, map[string]string{"tool": "1.0.0"}, "tool")
	m, f := fixture(t)
	m.Manifest.Providers[0].Recipes["*"] = Recipe{Channel: "npm", Package: "tool@latest", Bin: "npm/bin/tool", BinDir: "npm/bin"}
	if _, e := m.Apply(context.Background(), "install", "tool"); e == nil || !strings.Contains(e.Error(), "checksum mismatch") {
		t.Fatalf("tampered tarball accepted: %v", e)
	}
	if len(f.calls) != 0 {
		t.Fatalf("unverified package code ran: %v", f.calls)
	}
}

func TestNativeNPMRefusesTraversal(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "package/../../escape", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
	tw.Write([]byte("x"))
	tw.Close()
	gz.Close()
	file := filepath.Join(dir, "p.tgz")
	os.WriteFile(file, buf.Bytes(), 0o600)
	if e := extractNPMTarball(file, filepath.Join(dir, "out")); e == nil {
		t.Fatal("path traversal accepted")
	}
}

// The product must never start package managers or other host tools to install.
func TestInstallerSourceStartsNoHostTools(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		for _, banned := range []string{`"npm"`, `"git"`, `"node"`, `"uv"`, `"sh"`, `"bash"`, `"curl"`, `"tar"`, `"unzip"`} {
			if strings.Contains(string(b), "exec.Command("+banned) || strings.Contains(string(b), "exec.CommandContext(ctx, "+banned) {
				t.Errorf("%s shells out to %s", f, banned)
			}
		}
	}
	_ = fmt.Sprint
}

func TestClaudeNativeChannelVerifiesManifestChecksum(t *testing.T) {
	for _, bad := range []bool{false, true} {
		t.Run(fmt.Sprint(bad), func(t *testing.T) {
			binary := []byte("claude native binary")
			sum := sha512.Sum512(binary) // not sha256: replaced below
			_ = sum
			h := sha256Sum(binary)
			if bad {
				h = strings.Repeat("0", 64)
			}
			var base string
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/latest":
					fmt.Fprint(w, "9.8.7\n")
				case strings.HasSuffix(r.URL.Path, "/manifest.json"):
					fmt.Fprintf(w, `{"platforms":{"linux-x64":{"checksum":%q,"size":%d}}}`, h, len(binary))
				default:
					w.Write(binary)
				}
			}))
			defer s.Close()
			base = s.URL
			old := client
			client = s.Client()
			defer func() { client = old }()
			m, f := fixture(t)
			f.output = "9.8.7 (Claude Code)\n"
			m.Manifest.Providers[0].Recipes["*"] = Recipe{Channel: "claude", UpdateURL: base, BinDir: "bin"}
			res, e := m.Apply(context.Background(), "install", "tool")
			if bad {
				if e == nil || len(f.calls) != 0 {
					t.Fatalf("bad checksum accepted: %v %v", e, f.calls)
				}
				return
			}
			if e != nil || res.Version != "9.8.7 (Claude Code)" {
				t.Fatalf("%+v %v", res, e)
			}
			if _, e = os.Stat(filepath.Join(m.dir("tool"), "versions", "9.8.7", "claude")); e != nil {
				t.Fatal(e)
			}
		})
	}
}

func sha256Sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// A monorepo's "latest" release may belong to another component (qwen-code
// publishes an SDK). tag_pattern must select the newest release of the product.
func TestReleaseTagPatternSkipsUnrelatedLatest(t *testing.T) {
	data := []byte("tool 2.0.0\n")
	payload := zipBytes(t, "bundle/tool", data)
	sum := sha256Sum(payload)
	var base string
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/releases/latest"):
			fmt.Fprint(w, `{"tag_name":"sdk-typescript-v0.1.27","assets":[]}`)
		case strings.HasSuffix(r.URL.Path, "/releases"):
			fmt.Fprintf(w, `[{"tag_name":"sdk-typescript-v0.1.27","assets":[]},{"tag_name":"v2.1.0-preview.1","prerelease":true,"assets":[]},{"tag_name":"v2.0.0","assets":[{"name":"tool-2.0.0.zip","digest":"sha256:%s","browser_download_url":%q}]}]`, sum, base+"/payload.zip")
		default:
			w.Write(payload)
		}
	}))
	defer s.Close()
	base = s.URL
	old := client
	client = s.Client()
	tr := client.Transport
	client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		c := r.Clone(r.Context())
		u := *c.URL
		u.Host = strings.TrimPrefix(base, "https://")
		c.URL = &u
		return tr.RoundTrip(c)
	})
	defer func() { client = old }()
	m, f := fixture(t)
	f.output = "tool 2.0.0\n"
	m.Manifest.Providers[0].Recipes["*"] = Recipe{Channel: "release", Repository: "fixture/tool", Asset: "tool-{version}.zip", TagPattern: `^v[0-9]+\.[0-9]+\.[0-9]+$`}
	res, e := m.Apply(context.Background(), "install", "tool")
	if e != nil || res.State != "installed" {
		t.Fatalf("%+v %v", res, e)
	}
}

func TestWindowsNPMInstallAndUpgradePublishWorkingPOSIXShims(t *testing.T) {
	tag := "1.0.0"
	pkgs := map[string]map[string]fakePkg{
		"@lmctl-ai/lmctl": {
			"1.0.0": {
				meta: map[string]any{"bin": map[string]string{"lmctl": "bin/lmctl", "lmscript": "bin/lmscript"}},
				files: map[string]string{
					"bin/lmctl":    "#!/usr/bin/env node\nconsole.log('lmctl 1.0.0 ' + process.argv.slice(2).join('|'));\n",
					"bin/lmscript": "#!/usr/bin/env node\nconsole.log('lmscript 1.0.0');\n",
					"package.json": `{"name":"@lmctl-ai/lmctl","version":"1.0.0"}`,
				},
			},
			"2.0.0": {
				meta: map[string]any{"bin": map[string]string{"lmctl": "bin/lmctl", "lmscript": "bin/lmscript"}},
				files: map[string]string{
					"bin/lmctl":    "#!/usr/bin/env node\nconsole.log('lmctl 2.0.0 ' + process.argv.slice(2).join('|'));\n",
					"bin/lmscript": "#!/usr/bin/env node\nconsole.log('lmscript 2.0.0');\n",
					"package.json": `{"name":"@lmctl-ai/lmctl","version":"2.0.0"}`,
				},
			},
		},
	}
	tags := map[string]string{"@lmctl-ai/lmctl": tag}
	fakeRegistry(t, pkgs, tags, "")

	m, f := fixture(t)
	m.OS = "windows"
	m.Root = filepath.Join(m.Root, "space 雪 & literal")
	m.Manifest.Providers[0].ID = "lmctl"
	m.Manifest.Providers[0].Binary = "lmctl"
	m.Manifest.Providers[0].Recipes["windows"] = Recipe{
		Channel: "npm",
		Package: "@lmctl-ai/lmctl@latest",
		Bin:     "npm/lmctl.cmd",
		BinDir:  "npm",
	}
	f.output = "lmctl 1.0.0\n"

	ctx := context.Background()
	res, e := m.Apply(ctx, "install", "lmctl")
	if e != nil || res.State != "installed" {
		t.Fatalf("install failed: %+v %v", res, e)
	}
	npmDir := filepath.Join(m.dir("lmctl"), "npm")
	for _, name := range []string{"lmctl", "lmscript"} {
		if _, err := os.Stat(filepath.Join(npmDir, name+".cmd")); err != nil {
			t.Fatalf("missing Windows .cmd shim %s.cmd after install: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(npmDir, name)); err != nil {
			t.Fatalf("missing Windows POSIX shim %s after install: %v", name, err)
		}
	}

	// Simulate an upgrade (the exact scenario where npm/lmctl disappeared).
	tags["@lmctl-ai/lmctl"] = "2.0.0"
	f.output = "lmctl 2.0.0\n"
	res, e = m.Apply(ctx, "upgrade", "lmctl")
	if e != nil || res.State != "installed" {
		t.Fatalf("upgrade failed: %+v %v", res, e)
	}
	for _, name := range []string{"lmctl", "lmscript"} {
		if _, err := os.Stat(filepath.Join(npmDir, name+".cmd")); err != nil {
			t.Fatalf("missing Windows .cmd shim %s.cmd after upgrade: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(npmDir, name)); err != nil {
			t.Fatalf("missing Windows POSIX shim %s after upgrade: %v", name, err)
		}
	}

	// Removing or corrupting the POSIX shim or its target must mark status broken and trigger repair on install.
	posixShim := filepath.Join(npmDir, "lmctl")
	if err := os.Remove(posixShim); err != nil {
		t.Fatal(err)
	}
	st, err := m.Status(ctx, "lmctl")
	if err != nil || st.State != "broken" {
		t.Fatalf("missing POSIX shim accepted as %+v (%v)", st, err)
	}
	// Repeat install must repair the missing POSIX shim.
	res, err = m.Apply(ctx, "install", "lmctl")
	if err != nil || res.State != "installed" {
		t.Fatalf("repair install failed: %+v %v", res, err)
	}
	if _, err := os.Stat(posixShim); err != nil {
		t.Fatalf("repair install did not restore POSIX shim: %v", err)
	}

	// Deleting the target referenced by the POSIX shim must also be detected as broken.
	target := filepath.Join(npmDir, "node_modules", "@lmctl-ai", "lmctl", "bin", "lmctl")
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	st, err = m.Status(ctx, "lmctl")
	if err != nil || st.State != "broken" {
		t.Fatalf("missing shim target accepted as %+v (%v)", st, err)
	}
	// Repair again before testing execution.
	if _, err = m.Apply(ctx, "install", "lmctl"); err != nil {
		t.Fatalf("second repair failed: %v", err)
	}

	// Verify execution via a shared POSIX forwarding shim (like ~/.local/bin/lmctl) in sh.
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	localBin := filepath.Join(t.TempDir(), ".local", "bin")
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatal(err)
	}
	forwarded := filepath.Join(localBin, "lmctl")
	quotedTarget := "'" + strings.ReplaceAll(filepath.ToSlash(posixShim), "'", "'\"'\"'") + "'"
	if err := os.WriteFile(forwarded, []byte("#!/bin/sh\nexec "+quotedTarget+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS == "windows" {
		if _, err := exec.LookPath("node"); err != nil {
			t.Skip("node not available on Windows host")
		}
		out, err := exec.Command(shPath, forwarded, "--version", "two words").CombinedOutput()
		if err != nil {
			t.Fatalf("Git Bash shim failed: %v\n%s", err, out)
		}
		if got := strings.TrimSpace(string(out)); got != "lmctl 2.0.0 --version|two words" {
			t.Fatalf("unexpected shim output: %q", got)
		}
	} else {
		// Provide a fake node and fake uname/cygpath to exercise both POSIX and Git Bash path conversion.
		stubBin := t.TempDir()
		nodeStub := "#!/bin/sh\nprintf 'NODE:%s:%s\\n' \"$1\" \"$2|$3\"\n"
		if err := os.WriteFile(filepath.Join(stubBin, "node"), []byte(nodeStub), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(shPath, forwarded, "--version", "two words")
		cmd.Env = append(os.Environ(), "PATH="+stubBin+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("POSIX shim failed: %v\n%s", err, out)
		}
		wantPrefix := "NODE:" + filepath.ToSlash(target) + ":--version|two words"
		if got := strings.TrimSpace(string(out)); got != wantPrefix {
			t.Fatalf("unexpected POSIX shim output:\ngot:  %q\nwant: %q", got, wantPrefix)
		}

		// Also exercise the MINGW + cygpath -m conversion branch.
		if err := os.WriteFile(filepath.Join(stubBin, "uname"), []byte("#!/bin/sh\necho MINGW64_NT-10.0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stubBin, "cygpath"), []byte("#!/bin/sh\nprintf 'C:%s\\n' \"$2\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd = exec.Command(shPath, forwarded, "--version", "two words")
		cmd.Env = append(os.Environ(), "PATH="+stubBin+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("MINGW cygpath shim failed: %v\n%s", err, out)
		}
		wantMingw := "NODE:C:" + filepath.ToSlash(target) + ":--version|two words"
		if got := strings.TrimSpace(string(out)); got != wantMingw {
			t.Fatalf("unexpected MINGW shim output:\ngot:  %q\nwant: %q", got, wantMingw)
		}
	}
}

func TestWindowsNPMNativeExeShim(t *testing.T) {
	fakeRegistry(t, map[string]map[string]fakePkg{
		"native-tool": {
			"1.0.0": {
				meta: map[string]any{"bin": map[string]string{"native-tool": "bin/native-tool.exe"}},
				files: map[string]string{
					"bin/native-tool.exe": "MZ",
					"package.json":        `{"name":"native-tool","version":"1.0.0"}`,
				},
			},
		},
	}, map[string]string{"native-tool": "1.0.0"}, "")
	m, _ := fixture(t)
	m.OS = "windows"
	m.Manifest.Providers[0].ID = "native-tool"
	m.Manifest.Providers[0].Binary = "native-tool"
	m.Manifest.Providers[0].Recipes["windows"] = Recipe{
		Channel: "npm",
		Package: "native-tool@latest",
		Bin:     "npm/native-tool.cmd",
		BinDir:  "npm",
	}
	res, err := m.Apply(context.Background(), "install", "native-tool")
	if err != nil || res.State != "installed" {
		t.Fatalf("install failed: %+v %v", res, err)
	}
	npmDir := filepath.Join(m.dir("native-tool"), "npm")
	body, err := os.ReadFile(filepath.Join(npmDir, "native-tool"))
	if err != nil {
		t.Fatalf("missing POSIX shim for native .exe npm bin: %v", err)
	}
	if strings.Contains(string(body), "exec node ") {
		t.Fatalf("native .exe shim should not invoke node:\n%s", body)
	}
	if !strings.Contains(string(body), `exec "$basedir/node_modules/native-tool/bin/native-tool.exe" "$@"`) {
		t.Fatalf("native .exe shim missing direct exec:\n%s", body)
	}
}

func TestVerifyNPMShimValidation(t *testing.T) {
	for _, bad := range []string{"", "/abs/path", `bad"; rm -rf x`, "bad'quote", "bad$var", "bad`cmd`", "bad\nline"} {
		if _, err := npmPosixShim(bad, false); err == nil {
			t.Fatalf("unsafe POSIX shim path accepted: %q", bad)
		}
	}

	prefix := t.TempDir()
	rel := "node_modules/pkg/bin/tool.js"
	target := filepath.Join(prefix, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmdText, err := npmCmdShim(rel, false)
	if err != nil {
		t.Fatal(err)
	}
	posixText, err := npmPosixShim(rel, false)
	if err != nil {
		t.Fatal(err)
	}
	cmdPath := filepath.Join(prefix, "tool.cmd")
	posixPath := filepath.Join(prefix, "tool")
	if err := os.WriteFile(cmdPath, []byte(cmdText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(posixPath, []byte(posixText), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := verifyNPMShim(prefix, "tool"); err != nil {
		t.Fatalf("valid shims rejected: %v", err)
	}

	// Changed POSIX shim must fail.
	if err := os.WriteFile(posixPath, []byte("#!/bin/sh\necho tampered\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := verifyNPMShim(prefix, "tool"); err == nil {
		t.Fatal("tampered POSIX shim accepted")
	}

	// Escaping target must fail.
	escaped := strings.ReplaceAll(posixText, rel, "../../escape.js")
	if err := os.WriteFile(posixPath, []byte(escaped), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := verifyNPMShim(prefix, "tool"); err == nil {
		t.Fatal("escaping POSIX shim target accepted")
	}

	// Restore valid POSIX shim, then tamper with .cmd shim.
	if err := os.WriteFile(posixPath, []byte(posixText), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cmdPath, []byte("@ECHO off\r\necho wrong\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyNPMShim(prefix, "tool"); err == nil {
		t.Fatal("tampered .cmd shim accepted")
	}

	// Restore valid .cmd shim, then delete target.
	if err := os.WriteFile(cmdPath, []byte(cmdText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := verifyNPMShim(prefix, "tool"); err == nil {
		t.Fatal("shim with missing target accepted")
	}
}
