package install

import (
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
	"testing"

	"github.com/lmctl-ai/lminstall/programs"
)

func routeAllToServer(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	baseRT := srv.Client().Transport
	host := strings.TrimPrefix(srv.URL, "https://")
	hc := &http.Client{
		Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			c := r.Clone(r.Context())
			u := *c.URL
			u.Host = host
			c.URL = &u
			return baseRT.RoundTrip(c)
		}),
	}
	old := client
	client = hc
	t.Cleanup(func() { client = old })
	return hc
}

func TestApplyRuleKimiAndMuseMatchLegacy(t *testing.T) {
	kimiBin := []byte("kimi-native-binary")
	kimiSum := sha256.Sum256(kimiBin)
	kimiHex := hex.EncodeToString(kimiSum[:])

	museBin := []byte("muse-native-binary")
	museSum := sha256.Sum256(museBin)
	museHex := hex.EncodeToString(museSum[:])

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/kimi-code/latest":
			w.Write([]byte("1.2.3\n"))
		case "/kimi-code/binaries/1.2.3/manifest.json":
			json.NewEncoder(w).Encode(map[string]any{
				"version": "1.2.3",
				"platforms": map[string]any{
					"linux-x64": map[string]any{"filename": "kimi-linux-x64", "checksum": kimiHex},
					"win32-x64": map[string]any{"filename": "kimi-win32-x64.exe", "checksum": kimiHex},
				},
			})
		case "/kimi-code/binaries/1.2.3/kimi-linux-x64", "/kimi-code/binaries/1.2.3/kimi-win32-x64.exe":
			w.Write(kimiBin)
		case "/muse-code/channels/muse-stable":
			json.NewEncoder(w).Encode(map[string]any{
				"channel":           "muse-stable",
				"version":           "2.0.0",
				"manifest_url":      "https://api.meta.ai/muse-code/releases/2.0.0/manifest.json",
				"urgency":           "none",
				"notification_text": "",
			})
		case "/muse-code/releases/2.0.0/manifest.json":
			json.NewEncoder(w).Encode(map[string]any{
				"version":            "2.0.0",
				"checksum_algorithm": "sha256",
				"artifacts": map[string]any{
					"x86_linux":   map[string]any{"url": "https://api.meta.ai/muse-linux-x64", "checksum": museHex, "size": len(museBin)},
					"x86_windows": map[string]any{"url": "https://api.meta.ai/muse-windows-x64.exe", "checksum": museHex, "size": len(museBin)},
				},
			})
		case "/muse-linux-x64", "/muse-windows-x64.exe":
			w.Write(museBin)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	hc := routeAllToServer(t, srv)

	for _, osName := range []string{"linux", "windows"} {
		t.Run("kimi-"+osName, func(t *testing.T) {
			bin := "bin/kimi"
			if osName == "windows" {
				bin = "bin/kimi.exe"
			}
			legacy, lf := fixture(t)
			legacy.OS = osName
			lf.output = "kimi 1.2.3\n"
			legacy.Manifest.Providers[0] = Provider{
				ID: "kimi", Binary: "kimi", Source: "https://github.com/MoonshotAI/kimi-code",
				Recipes: map[string]Recipe{
					osName: {Channel: "kimi", Bin: bin, BinDir: "bin", UpdateURL: "https://code.kimi.com/kimi-code", Env: map[string]string{"HOME": "{dir}/home"}},
				},
			}
			wantRes, err := legacy.Apply(context.Background(), "install", "kimi")
			if err != nil {
				t.Fatal(err)
			}

			ruled, rf := fixture(t)
			ruled.OS = osName
			rf.output = "kimi 1.2.3\n"
			ruled.Manifest = legacy.Manifest
			gotRes, err := ruled.ApplyRule(context.Background(), "install", "kimi", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc})
			if err != nil {
				t.Fatal(err)
			}
			if gotRes.Channel != wantRes.Channel || gotRes.Version != wantRes.Version || gotRes.State != "installed" {
				t.Fatalf("mismatch:\nwant: %+v\ngot:  %+v", wantRes, gotRes)
			}
			wantRec, _ := os.ReadFile(filepath.Join(legacy.dir("kimi"), "receipt.json"))
			gotRec, _ := os.ReadFile(filepath.Join(ruled.dir("kimi"), "receipt.json"))
			if string(gotRec) != string(wantRec) {
				t.Fatalf("receipt mismatch:\nwant:\n%s\ngot:\n%s", wantRec, gotRec)
			}
			region, err := os.ReadFile(filepath.Join(ruled.dir("kimi"), "home", ".kimi-code", "region"))
			if err != nil || string(region) != "mainland-cn\n" {
				t.Fatalf("missing kimi region file: %q %v", region, err)
			}
			if st, err := ruled.RuleStatus(context.Background(), "kimi"); err != nil || st.State != "installed" {
				t.Fatalf("RuleStatus failed: %+v %v", st, err)
			}
		})

		t.Run("muse-"+osName, func(t *testing.T) {
			bin := "bin/muse"
			if osName == "windows" {
				bin = "bin/muse.exe"
			}
			legacy, lf := fixture(t)
			legacy.OS = osName
			lf.output = "muse 2.0.0\n"
			legacy.Manifest.Providers[0] = Provider{
				ID: "muse", Binary: "muse", Source: "https://dev.meta.ai/lp/muse-code",
				Recipes: map[string]Recipe{
					osName: {Channel: "muse", Bin: bin, BinDir: "bin", UpdateURL: "https://api.meta.ai/muse-code/channels/muse-stable", Env: map[string]string{"HOME": "{dir}/home"}},
				},
			}
			wantRes, err := legacy.Apply(context.Background(), "install", "muse")
			if err != nil {
				t.Fatal(err)
			}

			ruled, rf := fixture(t)
			ruled.OS = osName
			rf.output = "muse 2.0.0\n"
			ruled.Manifest = legacy.Manifest
			gotRes, err := ruled.ApplyRule(context.Background(), "install", "muse", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc})
			if err != nil {
				t.Fatal(err)
			}
			if gotRes.Channel != wantRes.Channel || gotRes.Version != wantRes.Version || gotRes.State != "installed" {
				t.Fatalf("mismatch:\nwant: %+v\ngot:  %+v", wantRes, gotRes)
			}
			wantRec, _ := os.ReadFile(filepath.Join(legacy.dir("muse"), "receipt.json"))
			gotRec, _ := os.ReadFile(filepath.Join(ruled.dir("muse"), "receipt.json"))
			if string(gotRec) != string(wantRec) {
				t.Fatalf("receipt mismatch:\nwant:\n%s\ngot:\n%s", wantRec, gotRec)
			}
			if st, err := ruled.RuleStatus(context.Background(), "muse"); err != nil || st.State != "installed" {
				t.Fatalf("RuleStatus failed: %+v %v", st, err)
			}
		})
	}
}

func TestApplyRuleLMCTLFromGitHubReleaseAndNPMFallback(t *testing.T) {
	files := map[string]string{
		"package.json": `{"name":"@lmctl-ai/lmctl","version":"0.2.547","bin":{"lmctl":"bin/lmctl"}}`,
		"bin/lmctl":    "#!/usr/bin/env node\n",
	}
	tb := npmTarball(t, files)
	sum := sha256.Sum256(tb)
	hexSum := hex.EncodeToString(sum[:])

	npmFiles := map[string]string{
		"package.json": `{"name":"@lmctl-ai/lmctl","version":"0.2.540","bin":{"lmctl":"bin/lmctl"}}`,
		"bin/lmctl":    "#!/usr/bin/env node\n",
	}
	npmTB := npmTarball(t, npmFiles)
	npmSum := sha256.Sum256(npmTB)

	ghDown := false
	var npmBase string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lmctl-ai/lmctl/releases/latest/download/latest.json":
			if ghDown {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"version": "0.2.547",
				"file":    "lmctl-ai-lmctl-0.2.547.tgz",
				"sha256":  hexSum,
				"size":    len(tb),
				"commit":  strings.Repeat("a", 40),
				"date":    "2026-12-30T18:00:00Z",
			})
		case "/lmctl-ai/lmctl/releases/download/v0.2.547/lmctl-ai-lmctl-0.2.547.tgz":
			w.Write(tb)
		case "/@lmctl-ai/lmctl/latest":
			json.NewEncoder(w).Encode(map[string]any{"version": "0.2.540"})
		case "/@lmctl-ai%2flmctl", "/@lmctl-ai/lmctl":
			json.NewEncoder(w).Encode(map[string]any{
				"name":      "@lmctl-ai/lmctl",
				"dist-tags": map[string]string{"latest": "0.2.540"},
				"versions": map[string]any{
					"0.2.540": map[string]any{
						"name":    "@lmctl-ai/lmctl",
						"version": "0.2.540",
						"bin":     map[string]string{"lmctl": "bin/lmctl"},
						"dist": map[string]string{
							"tarball":   npmBase + "/tarballs/lmctl-0.2.540.tgz",
							"integrity": "sha256-" + base64.StdEncoding.EncodeToString(npmSum[:]),
						},
					},
				},
			})
		case "/tarballs/lmctl-0.2.540.tgz":
			w.Write(npmTB)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	npmBase = srv.URL
	t.Setenv("LMINSTALL_NPM_REGISTRY", npmBase)
	hc := routeAllToServer(t, srv)

	// 1. GitHub primary path.
	m, f := fixture(t)
	m.OS = "linux"
	f.output = "lmctl 0.2.547\n"
	m.Manifest.Providers[0] = Provider{
		ID: "lmctl", Binary: "lmctl", Source: "https://github.com/lmctl-ai/lmctl/releases",
		Recipes: map[string]Recipe{"linux": {Channel: "npm", Package: "@lmctl-ai/lmctl@latest", Repository: "lmctl-ai/lmctl", Bin: "npm/bin/lmctl", BinDir: "npm/bin"}},
	}
	res, err := m.ApplyRule(context.Background(), "install", "lmctl", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc})
	if err != nil || res.State != "installed" || res.Channel != "npm" || res.Version != "lmctl 0.2.547" {
		t.Fatalf("lmctl rule GitHub install failed: %+v %v", res, err)
	}

	// 2. Fallback to npm when GitHub is down.
	ghDown = true
	m2, f2 := fixture(t)
	m2.OS = "linux"
	f2.output = "lmctl 0.2.540\n"
	m2.Manifest = m.Manifest
	res2, err := m2.ApplyRule(context.Background(), "install", "lmctl", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc})
	if err != nil || res2.State != "installed" || res2.Channel != "npm" || res2.Version != "lmctl 0.2.540" {
		t.Fatalf("lmctl rule npm fallback failed: %+v %v", res2, err)
	}
}

func TestApplyRuleClaudeMockUnavailable(t *testing.T) {
	m, _ := fixture(t)
	res, err := m.ApplyRule(context.Background(), "install", "claudemock", RuleOptions{Bytecode: programs.Bytecode})
	if err == nil || res.State != "unavailable" {
		t.Fatalf("expected unavailable for claudemock, got %+v %v", res, err)
	}
}

func TestApplyRuleQwenExecLauncherAndGuiautoWindowsOnly(t *testing.T) {
	qwenTB := tarGzBytes(t, "qwen", []byte("qwen-bin"))
	qwenSum := sha256.Sum256(qwenTB)
	qwenDigest := "sha256:" + hex.EncodeToString(qwenSum[:])

	fixTB := tarGzBytes(t, "kimi", []byte("kimi-bin"))
	fixSum := sha256.Sum256(fixTB)
	fixDigest := "sha256:" + hex.EncodeToString(fixSum[:])

	guiZip := makeZipBytes(t, "guiauto.exe", []byte("gui-bin"))
	guiSum := sha256.Sum256(guiZip)
	guiDigest := "sha256:" + hex.EncodeToString(guiSum[:])

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/QwenLM/qwen-code/releases":
			json.NewEncoder(w).Encode([]map[string]any{
				{
					"tag_name": "v2.0.0",
					"assets": []map[string]any{
						{"name": "qwen-code-linux-x64.tar.gz", "digest": qwenDigest, "browser_download_url": "https://github.com/QwenLM/qwen-code/releases/download/v2.0.0/qwen-code-linux-x64.tar.gz"},
					},
				},
			})
		case "/QwenLM/qwen-code/releases/download/v2.0.0/qwen-code-linux-x64.tar.gz":
			w.Write(qwenTB)
		case "/repos/lmctl-ai/kimi-code/releases/latest":
			json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v2.4.2",
				"assets": []map[string]any{
					{"name": "kimi-code-linux-x64.tar.gz", "digest": fixDigest, "browser_download_url": "https://github.com/lmctl-ai/kimi-code/releases/download/v2.4.2/kimi-code-linux-x64.tar.gz"},
				},
			})
		case "/lmctl-ai/kimi-code/releases/download/v2.4.2/kimi-code-linux-x64.tar.gz":
			w.Write(fixTB)
		case "/repos/lmctl-ai/guiauto-dist/releases/latest":
			json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.4.0",
				"assets": []map[string]any{
					{"name": "guiauto-windows-x64.zip", "digest": guiDigest, "browser_download_url": "https://github.com/lmctl-ai/guiauto-dist/releases/download/v0.4.0/guiauto-windows-x64.zip"},
				},
			})
		case "/lmctl-ai/guiauto-dist/releases/download/v0.4.0/guiauto-windows-x64.zip":
			w.Write(guiZip)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	hc := routeAllToServer(t, srv)

	m, f := fixture(t)
	m.OS = "linux"
	f.output = "qwen 2.0.0\n"
	res, err := m.ApplyRule(context.Background(), "install", "qwen", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc})
	if err != nil || res.State != "installed" || res.Channel != "release" {
		t.Fatalf("qwen rule install failed: %+v %v", res, err)
	}
	launcher := filepath.Join(m.dir("qwen"), "bin", "qwen")
	body, err := os.ReadFile(launcher)
	if err != nil || !strings.HasPrefix(string(body), "#!/bin/sh\nexec ") {
		t.Fatalf("expected exec wrapper launcher for qwen, got %q (%v)", body, err)
	}
	if st, err := m.RuleStatus(context.Background(), "qwen"); err != nil || st.State != "installed" {
		t.Fatalf("qwen status: %+v %v", st, err)
	}

	if res, err := m.ApplyRule(context.Background(), "install", "guiauto", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc}); err == nil || res.State != "unavailable" {
		t.Fatalf("expected guiauto unavailable on linux, got %+v %v", res, err)
	}
	if _, err := m.ApplyRule(context.Background(), "install", "norule", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc}); err == nil {
		t.Fatal("a program without a rule was installed")
	}
	for _, id := range []string{"guiauto", "norule"} {
		if _, err := os.Lstat(m.dir(id)); !os.IsNotExist(err) {
			t.Fatalf("%s left a directory: %v", id, err)
		}
	}

	// The command of kimifix is kimi; status must look for that launcher.
	f.output = "2.4.2\n"
	m.Manifest.Providers = append(m.Manifest.Providers, Provider{ID: "kimifix", Binary: "kimi", Recipes: map[string]Recipe{"linux": {Channel: "release"}}})
	if res, err := m.ApplyRule(context.Background(), "install", "kimifix", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc}); err != nil || res.State != "installed" {
		t.Fatalf("kimifix rule install failed: %+v %v", res, err)
	}
	if st, err := m.RuleStatus(context.Background(), "kimifix"); err != nil || st.State != "installed" {
		t.Fatalf("kimifix status: %+v %v", st, err)
	}
	m.OS = "windows"
	f.output = "guiauto 0.4.0\n"
	res, err = m.ApplyRule(context.Background(), "install", "guiauto", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc})
	if err != nil || res.State != "installed" || filepath.Base(res.Binary) != "guiauto.exe" {
		t.Fatalf("guiauto rule install failed on windows: %+v %v", res, err)
	}
}

func TestApplyRuleTuiautoResolvesToLMTui(t *testing.T) {
	payload := tarGzBytes(t, "lmtui", []byte("lmtui-bin"))
	sum := sha256.Sum256(payload)
	digest := "sha256:" + hex.EncodeToString(sum[:])

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/lmctl-ai/lmtui/releases/latest":
			json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.2.8",
				"assets": []map[string]any{
					{"name": "lmtui-linux-x64.tar.gz", "digest": digest, "browser_download_url": "https://github.com/lmctl-ai/lmtui/releases/download/v0.2.8/lmtui-linux-x64.tar.gz"},
				},
			})
		case "/lmctl-ai/lmtui/releases/download/v0.2.8/lmtui-linux-x64.tar.gz":
			w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	hc := routeAllToServer(t, srv)

	m, f := fixture(t)
	m.OS = "linux"
	f.output = "lmtui 0.2.8\n"
	res, err := m.ApplyRule(context.Background(), "install", "tuiauto", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc})
	if err != nil || res.State != "installed" || res.Provider != "lmtui" {
		t.Fatalf("expected tuiauto to install lmtui, got %+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(m.dir("lmtui"), "receipt.json")); err != nil {
		t.Fatalf("expected receipt under lmtui: %v", err)
	}
	// Legacy tuiauto directory is still removable by its own name.
	legacyDir := m.dir("tuiauto")
	os.MkdirAll(legacyDir, 0o700)
	os.WriteFile(filepath.Join(legacyDir, ".lminstall-owner"), []byte("tuiauto\n"), 0o600)
	if _, err := m.ApplyRule(context.Background(), "uninstall", "tuiauto", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc}); err != nil {
		t.Fatalf("legacy tuiauto uninstall failed: %v", err)
	}
	if _, err := os.Stat(legacyDir); !os.IsNotExist(err) {
		t.Fatalf("legacy tuiauto dir still exists: %v", err)
	}
}

// The two sources of lmctl can disagree on "latest", and a release archive can
// hold another version than its manifest says.
func TestApplyRuleLMCTLNeverDowngradesAndChecksTheArchiveVersion(t *testing.T) {
	pkg := func(version string) []byte {
		return npmTarball(t, map[string]string{
			"package.json": `{"name":"@lmctl-ai/lmctl","version":"` + version + `","bin":{"lmctl":"bin/lmctl"}}`,
			"bin/lmctl":    "#!/usr/bin/env node\n",
		})
	}
	release, status := "0.2.547", 200
	archives := map[string][]byte{"0.2.545": pkg("0.2.545"), "0.2.547": pkg("0.2.547"), "0.2.548": pkg("0.2.544")}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/latest.json"):
			if status != 200 {
				http.Error(w, "no", status)
				return
			}
			sum := sha256.Sum256(archives[release])
			json.NewEncoder(w).Encode(map[string]any{
				"version": release, "file": "lmctl-" + release + ".tgz", "sha256": hex.EncodeToString(sum[:]),
				"size": len(archives[release]), "commit": strings.Repeat("a", 40), "date": "2026-12-30T18:00:00Z",
			})
		case strings.HasSuffix(r.URL.Path, ".tgz"):
			w.Write(archives[release])
		case r.URL.Path == "/@lmctl-ai/lmctl/latest":
			json.NewEncoder(w).Encode(map[string]any{"version": "0.2.540"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	hc := routeAllToServer(t, srv)
	m, f := fixture(t)
	m.OS = "linux"
	f.output = "lmctl 0.2.547\n"
	m.Manifest.Providers[0] = Provider{
		ID: "lmctl", Binary: "lmctl", Source: "https://github.com/lmctl-ai/lmctl/releases",
		Recipes: map[string]Recipe{"linux": {Channel: "npm", Package: "@lmctl-ai/lmctl@latest", Repository: "lmctl-ai/lmctl", Bin: "npm/bin/lmctl", BinDir: "npm/bin"}},
	}
	run := func(action string) (Result, error) {
		return m.ApplyRule(context.Background(), action, "lmctl", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc})
	}
	installed := func() string {
		return installedNPMVersion(filepath.Join(m.dir("lmctl"), "npm"), "linux", "@lmctl-ai/lmctl")
	}
	if res, err := run("install"); err != nil || res.State != "installed" {
		t.Fatalf("install: %+v %v", res, err)
	}
	for _, c := range []struct {
		name, release string
		status        int
		wantErr       bool
	}{
		{"older release", "0.2.545", 200, false},
		{"older npm package", "0.2.547", 503, false},
		{"other refusal is no fallback", "0.2.547", 400, true},
		{"archive of another version", "0.2.548", 200, true},
	} {
		release, status = c.release, c.status
		res, err := run("upgrade")
		if (err != nil) != c.wantErr || (!c.wantErr && res.State != "installed") {
			t.Errorf("%s: %+v %v", c.name, res, err)
		}
		if got := installed(); got != "0.2.547" {
			t.Fatalf("%s: installed %s", c.name, got)
		}
	}
	// On an empty computer the wrong archive must fail too.
	m.Root, release, status = t.TempDir(), "0.2.548", 200
	if res, err := run("install"); err == nil {
		t.Fatalf("wrong archive installed: %+v", res)
	}
}
