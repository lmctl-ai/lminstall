package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func setupGitHubAndNPMFixture(t *testing.T, ghHandler http.HandlerFunc, pkgs map[string]map[string]fakePkg, tags map[string]string) (*Manager, *bytes.Buffer, *[]string, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var ghPaths []string
	var npmPaths []string

	ghServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ghPaths = append(ghPaths, r.URL.Path)
		mu.Unlock()
		ghHandler(w, r)
	}))
	t.Cleanup(ghServer.Close)

	var npmBase string
	tarballs := map[string][]byte{}
	npmServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		npmPaths = append(npmPaths, r.URL.Path)
		if b, ok := tarballs[r.URL.Path]; ok {
			mu.Unlock()
			w.Write(b)
			return
		}
		name := strings.Replace(strings.TrimPrefix(r.URL.Path, "/"), "%2f", "/", 1)
		versions, ok := pkgs[name]
		if !ok {
			mu.Unlock()
			http.NotFound(w, r)
			return
		}
		doc := map[string]any{"name": name, "dist-tags": map[string]string{"latest": tags[name]}, "versions": map[string]any{}}
		for ver, p := range versions {
			body := npmTarball(t, p.files)
			digest := sha256.Sum256(body)
			tbPath := "/tarballs/" + strings.ReplaceAll(name, "/", "_") + "-" + ver + ".tgz"
			tarballs[tbPath] = body
			meta := map[string]any{
				"name":    name,
				"version": ver,
				"dist": map[string]string{
					"tarball":   npmBase + tbPath,
					"integrity": "sha256-" + base64.StdEncoding.EncodeToString(digest[:]),
				},
			}
			for k, v := range p.meta {
				meta[k] = v
			}
			doc["versions"].(map[string]any)[ver] = meta
		}
		mu.Unlock()
		json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(npmServer.Close)
	npmBase = npmServer.URL

	oldClient := client
	ghRT := ghServer.Client().Transport
	npmRT := npmServer.Client().Transport
	client = &http.Client{
		Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "github.com" {
				c := r.Clone(r.Context())
				u := *c.URL
				u.Host = strings.TrimPrefix(ghServer.URL, "https://")
				c.URL = &u
				return ghRT.RoundTrip(c)
			}
			return npmRT.RoundTrip(r)
		}),
	}
	t.Cleanup(func() { client = oldClient })
	t.Setenv("LMINSTALL_NPM_REGISTRY", npmBase)

	var logBuf bytes.Buffer
	m, f := fixture(t)
	m.Log = &logBuf
	f.output = "lmctl 0.2.547\n"
	m.Manifest.Providers[0].ID = "lmctl"
	m.Manifest.Providers[0].Binary = "lmctl"
	m.Manifest.Providers[0].Recipes["*"] = Recipe{
		Channel:    "npm",
		Package:    "@lmctl-ai/lmctl@latest",
		Repository: "lmctl-ai/lmctl",
		Bin:        "npm/bin/lmctl",
		BinDir:     "npm/bin",
	}
	return m, &logBuf, &ghPaths, &npmPaths
}

func testReleaseManifest(version, file string, body []byte) map[string]any {
	sum := sha256.Sum256(body)
	return map[string]any{
		"version":   version,
		"file":      file,
		"sha256":    hex.EncodeToString(sum[:]),
		"size":      len(body),
		"commit":    strings.Repeat("a", 40),
		"date":      "2026-12-30T16:00:00Z",
		"signature": "ignored-unknown-field",
	}
}

func TestNPMReleasePrimaryUsesGitHubTarballAndNPMDeps(t *testing.T) {
	tb := npmTarball(t, map[string]string{
		"package.json": `{"name":"@lmctl-ai/lmctl","version":"0.2.547","bin":{"lmctl":"bin/lmctl"},"dependencies":{"helper-dep":"^1.0.0"}}`,
		"bin/lmctl":    "#!/usr/bin/env node\n",
	})
	manifest := testReleaseManifest("0.2.547", "lmctl-ai-lmctl-0.2.547.tgz", tb)

	pkgs := map[string]map[string]fakePkg{
		"helper-dep": {
			"1.2.0": {files: map[string]string{"package.json": `{"name":"helper-dep","version":"1.2.0"}`, "index.js": "from-npm"}},
		},
	}
	tags := map[string]string{"helper-dep": "1.2.0"}

	m, logBuf, ghPaths, npmPaths := setupGitHubAndNPMFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lmctl-ai/lmctl/releases/latest/download/latest.json":
			json.NewEncoder(w).Encode(manifest)
		case "/lmctl-ai/lmctl/releases/download/v0.2.547/lmctl-ai-lmctl-0.2.547.tgz":
			w.Write(tb)
		default:
			http.NotFound(w, r)
		}
	}, pkgs, tags)

	res, err := m.Apply(context.Background(), "install", "lmctl")
	if err != nil || res.State != "installed" {
		t.Fatalf("install failed: %+v %v\nlog:\n%s", res, err, logBuf.String())
	}
	if len(*ghPaths) != 2 || (*ghPaths)[0] != "/lmctl-ai/lmctl/releases/latest/download/latest.json" || (*ghPaths)[1] != "/lmctl-ai/lmctl/releases/download/v0.2.547/lmctl-ai-lmctl-0.2.547.tgz" {
		t.Fatalf("unexpected GitHub requests: %v", *ghPaths)
	}
	for _, p := range *npmPaths {
		if strings.Contains(p, "lmctl") {
			t.Fatalf("root package should not be fetched from npm when GitHub succeeded: %v", *npmPaths)
		}
	}
	depPath := filepath.Join(m.dir("lmctl"), "npm", "lib", "node_modules", "helper-dep", "index.js")
	if b, err := os.ReadFile(depPath); err != nil || string(b) != "from-npm" {
		t.Fatalf("expected npm dependency to be installed: %q %v", b, err)
	}
}

func TestNPMReleaseFallbackWhenGitHubUnavailableOrTimesOut(t *testing.T) {
	npmPkgs := map[string]map[string]fakePkg{
		"@lmctl-ai/lmctl": {
			"0.2.540": {
				meta:  map[string]any{"bin": map[string]string{"lmctl": "bin/lmctl"}},
				files: map[string]string{"package.json": `{"name":"@lmctl-ai/lmctl","version":"0.2.540"}`, "bin/lmctl": "#!/usr/bin/env node\n"},
			},
		},
	}
	npmTags := map[string]string{"@lmctl-ai/lmctl": "0.2.540"}

	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		timeout time.Duration
	}{
		{
			name:    "missing manifest 404",
			handler: func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) },
		},
		{
			name:    "server error 503",
			handler: func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", http.StatusServiceUnavailable) },
		},
		{
			name: "manifest timeout",
			handler: func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
				}
			},
			timeout: 100 * time.Millisecond,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldTimeout := releaseManifestTimeout
			if tc.timeout > 0 {
				releaseManifestTimeout = tc.timeout
			}
			t.Cleanup(func() { releaseManifestTimeout = oldTimeout })

			m, logBuf, _, npmPaths := setupGitHubAndNPMFixture(t, tc.handler, npmPkgs, npmTags)
			res, err := m.Apply(context.Background(), "install", "lmctl")
			if err != nil || res.State != "installed" {
				t.Fatalf("expected npm fallback to succeed: %+v %v\nlog:\n%s", res, err, logBuf.String())
			}
			if !strings.Contains(logBuf.String(), "falling back to npm") {
				t.Fatalf("expected fallback log message, got: %q", logBuf.String())
			}
			if len(*npmPaths) == 0 {
				t.Fatal("expected npm registry to be queried on fallback")
			}
		})
	}
}

func TestNPMReleaseNetworkErrorFallsBackToNPM(t *testing.T) {
	npmPkgs := map[string]map[string]fakePkg{
		"@lmctl-ai/lmctl": {
			"0.2.540": {
				meta:  map[string]any{"bin": map[string]string{"lmctl": "bin/lmctl"}},
				files: map[string]string{"package.json": `{"name":"@lmctl-ai/lmctl","version":"0.2.540"}`, "bin/lmctl": "#!/usr/bin/env node\n"},
			},
		},
	}
	npmTags := map[string]string{"@lmctl-ai/lmctl": "0.2.540"}
	m, logBuf, _, npmPaths := setupGitHubAndNPMFixture(t, func(w http.ResponseWriter, r *http.Request) {}, npmPkgs, npmTags)
	orig := client.Transport
	client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "github.com" {
			return nil, context.DeadlineExceeded
		}
		return orig.RoundTrip(r)
	})
	res, err := m.Apply(context.Background(), "install", "lmctl")
	if err != nil || res.State != "installed" {
		t.Fatalf("expected npm fallback on network error: %+v %v\nlog:\n%s", res, err, logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "falling back to npm") || len(*npmPaths) == 0 {
		t.Fatalf("expected npm fallback log and request; log=%q npm=%v", logBuf.String(), *npmPaths)
	}
}

func TestNPMReleaseParentCancelDoesNotFallback(t *testing.T) {
	npmPkgs := map[string]map[string]fakePkg{
		"@lmctl-ai/lmctl": {
			"0.2.540": {
				meta:  map[string]any{"bin": map[string]string{"lmctl": "bin/lmctl"}},
				files: map[string]string{"package.json": `{"name":"@lmctl-ai/lmctl","version":"0.2.540"}`, "bin/lmctl": "#!/usr/bin/env node\n"},
			},
		},
	}
	npmTags := map[string]string{"@lmctl-ai/lmctl": "0.2.540"}
	m, _, _, npmPaths := setupGitHubAndNPMFixture(t, func(w http.ResponseWriter, r *http.Request) {}, npmPkgs, npmTags)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Apply(ctx, "install", "lmctl"); err == nil {
		t.Fatal("expected cancelled context to fail")
	}
	if len(*npmPaths) != 0 {
		t.Fatalf("must not fall back to npm when caller cancelled: %v", *npmPaths)
	}
}

func TestNPMReleaseNeverFallsBackOnBadChecksumSizeOrManifest(t *testing.T) {
	goodTB := npmTarball(t, map[string]string{
		"package.json": `{"name":"@lmctl-ai/lmctl","version":"0.2.547","bin":{"lmctl":"bin/lmctl"}}`,
		"bin/lmctl":    "#!/usr/bin/env node\n",
	})
	npmPkgs := map[string]map[string]fakePkg{
		"@lmctl-ai/lmctl": {
			"0.2.540": {
				meta:  map[string]any{"bin": map[string]string{"lmctl": "bin/lmctl"}},
				files: map[string]string{"package.json": `{"name":"@lmctl-ai/lmctl","version":"0.2.540"}`, "bin/lmctl": "#!/usr/bin/env node\n"},
			},
		},
	}
	npmTags := map[string]string{"@lmctl-ai/lmctl": "0.2.540"}

	for _, tc := range []struct {
		name     string
		handler  http.HandlerFunc
		wantText string
	}{
		{
			name: "wrong sha256",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "latest.json") {
					manifest := testReleaseManifest("0.2.547", "lmctl-ai-lmctl-0.2.547.tgz", goodTB)
					manifest["sha256"] = strings.Repeat("0", 64)
					json.NewEncoder(w).Encode(manifest)
					return
				}
				w.Write(goodTB)
			},
			wantText: "checksum mismatch",
		},
		{
			name: "wrong size",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "latest.json") {
					manifest := testReleaseManifest("0.2.547", "lmctl-ai-lmctl-0.2.547.tgz", goodTB)
					manifest["size"] = len(goodTB) + 1
					json.NewEncoder(w).Encode(manifest)
					return
				}
				w.Write(goodTB)
			},
			wantText: "size mismatch",
		},
		{
			name: "missing selected tarball",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "latest.json") {
					json.NewEncoder(w).Encode(testReleaseManifest("0.2.547", "lmctl-ai-lmctl-0.2.547.tgz", goodTB))
					return
				}
				http.NotFound(w, r)
			},
			wantText: "404",
		},
		{
			name: "malformed manifest json",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte("{not-json"))
			},
			wantText: "invalid release manifest",
		},
		{
			name: "oversized manifest",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Write(bytes.Repeat([]byte(" "), maxReleaseManifestBytes+1))
			},
			wantText: "exceeds",
		},
		{
			name: "wrong package version inside tarball",
			handler: func(w http.ResponseWriter, r *http.Request) {
				wrongTB := npmTarball(t, map[string]string{
					"package.json": `{"name":"@lmctl-ai/lmctl","version":"0.2.999","bin":{"lmctl":"bin/lmctl"}}`,
					"bin/lmctl":    "#!/usr/bin/env node\n",
				})
				if strings.HasSuffix(r.URL.Path, "latest.json") {
					json.NewEncoder(w).Encode(testReleaseManifest("0.2.547", "lmctl-ai-lmctl-0.2.547.tgz", wrongTB))
					return
				}
				w.Write(wrongTB)
			},
			wantText: "version mismatch",
		},
		{
			name: "wrong package name inside tarball",
			handler: func(w http.ResponseWriter, r *http.Request) {
				wrongTB := npmTarball(t, map[string]string{
					"package.json": `{"name":"other-pkg","version":"0.2.547","bin":{"lmctl":"bin/lmctl"}}`,
					"bin/lmctl":    "#!/usr/bin/env node\n",
				})
				if strings.HasSuffix(r.URL.Path, "latest.json") {
					json.NewEncoder(w).Encode(testReleaseManifest("0.2.547", "lmctl-ai-lmctl-0.2.547.tgz", wrongTB))
					return
				}
				w.Write(wrongTB)
			},
			wantText: "package mismatch",
		},
		{
			name: "https downgrade redirect refused",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "http://example.invalid/latest.json", http.StatusFound)
			},
			wantText: "redirect requires HTTPS",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, _, npmPaths := setupGitHubAndNPMFixture(t, tc.handler, npmPkgs, npmTags)
			_, err := m.Apply(context.Background(), "install", "lmctl")
			if err == nil || !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantText, err)
			}
			if len(*npmPaths) != 0 {
				t.Fatalf("must not fall back to npm after %s; npm calls: %v", tc.name, *npmPaths)
			}
		})
	}
}

func TestValidateReleaseTarballManifestRejectsInvalidFields(t *testing.T) {
	valid := releaseTarballManifest{
		Version: "0.2.547",
		File:    "lmctl-ai-lmctl-0.2.547.tgz",
		SHA256:  strings.Repeat("a", 64),
		Size:    1024,
		Commit:  strings.Repeat("b", 40),
		Date:    "2026-12-30T16:00:00Z",
	}
	if err := validateReleaseTarballManifest(valid); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*releaseTarballManifest)
	}{
		{"bad version", func(m *releaseTarballManifest) { m.Version = "v0.2.547" }},
		{"traversal file", func(m *releaseTarballManifest) { m.File = "../evil.tgz" }},
		{"nested file", func(m *releaseTarballManifest) { m.File = "dir/lmctl.tgz" }},
		{"non-tgz file", func(m *releaseTarballManifest) { m.File = "lmctl.zip" }},
		{"short sha256", func(m *releaseTarballManifest) { m.SHA256 = "abc" }},
		{"zero size", func(m *releaseTarballManifest) { m.Size = 0 }},
		{"oversized tarball", func(m *releaseTarballManifest) { m.Size = maxReleaseTarballBytes + 1 }},
		{"short commit", func(m *releaseTarballManifest) { m.Commit = "deadbeef" }},
		{"bad date", func(m *releaseTarballManifest) { m.Date = "yesterday" }},
	}
	for _, tc := range cases {
		m := valid
		tc.mutate(&m)
		if err := validateReleaseTarballManifest(m); err == nil {
			t.Errorf("%s: invalid manifest accepted", tc.name)
		}
	}
}

func TestCatalogLMCTLUsesGitHubReleaseRepository(t *testing.T) {
	m, err := LoadManifest()
	if err != nil {
		t.Fatal(err)
	}
	p, err := m.Provider("lmctl")
	if err != nil {
		t.Fatal(err)
	}
	for _, goos := range []string{"linux", "darwin", "windows"} {
		r := p.Recipe(goos)
		if r.Channel != "npm" || r.Repository != "lmctl-ai/lmctl" || r.Package != "@lmctl-ai/lmctl@latest" {
			t.Errorf("%s: unexpected lmctl recipe: %+v", goos, r)
		}
	}
}

func TestNPMReleaseOutageNeverInstallsOlderNPMVersion(t *testing.T) {
	const name = "@lmctl-ai/lmctl"
	files := func(version string) map[string]string {
		return map[string]string{"package.json": `{"name":"` + name + `","version":"` + version + `","bin":{"lmctl":"bin/lmctl"}}`, "bin/lmctl": "#!/usr/bin/env node\n"}
	}
	tb := npmTarball(t, files("0.2.547"))
	manifest, _ := json.Marshal(testReleaseManifest("0.2.547", "lmctl.tgz", tb))
	down := false
	m, logBuf, _, _ := setupGitHubAndNPMFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if down {
			http.Error(w, "down", http.StatusServiceUnavailable)
		} else if strings.HasSuffix(r.URL.Path, "/latest.json") {
			w.Write(manifest)
		} else {
			w.Write(tb)
		}
	}, map[string]map[string]fakePkg{name: {"0.2.546": {meta: map[string]any{"bin": map[string]string{"lmctl": "bin/lmctl"}}, files: files("0.2.546")}}}, map[string]string{name: "0.2.546"})
	if _, err := m.Apply(context.Background(), "install", "lmctl"); err != nil {
		t.Fatal(err)
	}
	down = true
	res, err := m.Apply(context.Background(), "upgrade", "lmctl")
	if err != nil || res.State != "installed" {
		t.Fatalf("%+v %v", res, err)
	}
	if got := installedNPMVersion(filepath.Join(m.dir("lmctl"), "npm"), m.OS, name); got != "0.2.547" {
		t.Fatalf("installed %s\n%s", got, logBuf)
	}
}

func TestNPMReleaseStalledDownloadFails(t *testing.T) {
	old := releaseIdleTimeout
	releaseIdleTimeout = 200 * time.Millisecond
	t.Cleanup(func() { releaseIdleTimeout = old })
	tb := npmTarball(t, map[string]string{"package.json": `{"name":"@lmctl-ai/lmctl","version":"0.2.547"}`})
	manifest, _ := json.Marshal(testReleaseManifest("0.2.547", "lmctl.tgz", tb))
	m, _, _, _ := setupGitHubAndNPMFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/latest.json") {
			w.Write(manifest)
			return
		}
		w.Write(tb[:len(tb)/2])
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}, nil, nil)
	if _, err := m.Apply(context.Background(), "install", "lmctl"); err == nil || !strings.Contains(err.Error(), "no data for") {
		t.Fatalf("expected a stalled download to fail, got %v", err)
	}
}
