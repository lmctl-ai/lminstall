package install

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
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

func tarGzBytes(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func makeZipBytes(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(data)
	zw.Close()
	return buf.Bytes()
}

func TestApplyRuleInstallsLMTuiOnLinuxAndWindows(t *testing.T) {
	for _, tc := range []struct {
		osName  string
		asset   string
		exe     string
		archive func(*testing.T, string, []byte) []byte
	}{
		{"linux", "lmtui-linux-x64.tar.gz", "lmtui", tarGzBytes},
		{"windows", "lmtui-windows-x64.zip", "lmtui.exe", makeZipBytes},
	} {
		t.Run(tc.osName, func(t *testing.T) {
			payload := tc.archive(t, tc.exe, []byte("fake-binary"))
			sum := sha256.Sum256(payload)
			digest := "sha256:" + hex.EncodeToString(sum[:])

			bc := programs.Bytecode
			bcSum := sha256.Sum256(bc)

			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/lminstall/v0/latest.json":
					json.NewEncoder(w).Encode(map[string]any{
						"number": 1,
						"file":   "programs-1.dslb",
						"sha256": hex.EncodeToString(bcSum[:]),
						"size":   len(bc),
						"date":   "2026-12-30T18:00:00Z",
						"commit": strings.Repeat("a", 40),
					})
				case "/lminstall/v0/programs-1.dslb":
					w.Write(bc)
				case "/repos/lmctl-ai/lmtui/releases/latest":
					json.NewEncoder(w).Encode(map[string]any{
						"tag_name": "v0.2.8",
						"assets": []map[string]any{
							{
								"name":                 tc.asset,
								"digest":               digest,
								"browser_download_url": "https://github.com/lmctl-ai/lmtui/releases/download/v0.2.8/" + tc.asset,
							},
						},
					})
				case "/lmctl-ai/lmtui/releases/download/v0.2.8/" + tc.asset:
					w.Write(payload)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)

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
			oldClient := client
			client = hc
			t.Cleanup(func() { client = oldClient })

			m, f := fixture(t)
			m.OS = tc.osName
			f.output = "lmtui 0.2.8\n"

			res, err := m.ApplyRule(context.Background(), "install", "lmtui", RuleOptions{
				RulesURL:   "https://lmctl.com/lminstall/v0/latest.json",
				HTTPClient: hc,
			})
			if err != nil {
				t.Fatalf("ApplyRule lmtui failed: %v", err)
			}
			if res.Provider != "lmtui" || res.State != "installed" || res.Channel != "release" || res.Version != "lmtui 0.2.8" {
				t.Fatalf("unexpected result: %+v", res)
			}
			if filepath.Base(res.Binary) != tc.exe || filepath.Base(res.BinDir) != "bin" {
				t.Fatalf("unexpected binary/bindir: %+v", res)
			}
			if _, err := os.Stat(filepath.Join(m.Root, "rules", "programs-1.dslb")); err != nil {
				t.Fatalf("expected rules cache to be saved: %v", err)
			}
			b, err := os.ReadFile(filepath.Join(m.dir("lmtui"), "receipt.json"))
			if err != nil {
				t.Fatal(err)
			}
			var rec receipt
			if err := json.Unmarshal(b, &rec); err != nil || rec.Provider != "lmtui" || rec.Channel != "release" || rec.BinDir != "bin" {
				t.Fatalf("unexpected receipt: %s (%v)", b, err)
			}
		})
	}
}

func TestApplyRuleRejectsBadLMTuiChecksum(t *testing.T) {
	payload := tarGzBytes(t, "lmtui", []byte("tampered"))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/lmctl-ai/lmtui/releases/latest":
			json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v0.2.8",
				"assets": []map[string]any{
					{
						"name":                 "lmtui-linux-x64.tar.gz",
						"digest":               "sha256:" + strings.Repeat("0", 64),
						"browser_download_url": "https://github.com/lmctl-ai/lmtui/releases/download/v0.2.8/lmtui-linux-x64.tar.gz",
					},
				},
			})
		case "/lmctl-ai/lmtui/releases/download/v0.2.8/lmtui-linux-x64.tar.gz":
			w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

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
	oldClient := client
	client = hc
	t.Cleanup(func() { client = oldClient })

	m, f := fixture(t)
	m.OS = "linux"
	if _, err := m.ApplyRule(context.Background(), "install", "lmtui", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc}); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("unverified binary executed: %v", f.calls)
	}
}

func TestApplyRuleInstallsPiMatchesLegacyOnLinuxAndWindows(t *testing.T) {
	pkgFiles := map[string]string{
		"package.json": `{"name":"@earendil-works/pi-coding-agent","version":"1.2.3","bin":{"pi":"bin/pi.js"}}`,
		"bin/pi.js":    "#!/usr/bin/env node\nconsole.log('pi 1.2.3');\n",
	}
	tb := npmTarball(t, pkgFiles)
	sum := sha256.Sum256(tb)

	var npmBase string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/@earendil-works/pi-coding-agent/latest":
			json.NewEncoder(w).Encode(map[string]any{"name": "@earendil-works/pi-coding-agent", "version": "1.2.3"})
		case "/@earendil-works%2fpi-coding-agent", "/@earendil-works/pi-coding-agent":
			json.NewEncoder(w).Encode(map[string]any{
				"name":      "@earendil-works/pi-coding-agent",
				"dist-tags": map[string]string{"latest": "1.2.3"},
				"versions": map[string]any{
					"1.2.3": map[string]any{
						"name":    "@earendil-works/pi-coding-agent",
						"version": "1.2.3",
						"bin":     map[string]string{"pi": "bin/pi.js"},
						"dist": map[string]string{
							"tarball":   npmBase + "/tarballs/pi-1.2.3.tgz",
							"integrity": "sha256-" + base64.StdEncoding.EncodeToString(sum[:]),
						},
					},
				},
			})
		case "/tarballs/pi-1.2.3.tgz":
			w.Write(tb)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	npmBase = srv.URL
	t.Setenv("LMINSTALL_NPM_REGISTRY", npmBase)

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
	oldClient := client
	client = hc
	t.Cleanup(func() { client = oldClient })

	for _, osName := range []string{"linux", "windows"} {
		t.Run(osName, func(t *testing.T) {
			legacy, lf := fixture(t)
			legacy.OS = osName
			lf.output = "pi 1.2.3\n"
			bin, binDir := "npm/bin/pi", "npm/bin"
			if osName == "windows" {
				bin, binDir = "npm/pi.cmd", "npm"
			}
			legacy.Manifest.Providers[0].ID = "pi"
			legacy.Manifest.Providers[0].Binary = "pi"
			legacy.Manifest.Providers[0].Recipes[osName] = Recipe{
				Channel: "npm",
				Package: "@earendil-works/pi-coding-agent@latest",
				Bin:     bin,
				BinDir:  binDir,
			}
			wantRes, err := legacy.Apply(context.Background(), "install", "pi")
			if err != nil {
				t.Fatalf("legacy pi install failed: %v", err)
			}

			ruled, rf := fixture(t)
			ruled.OS = osName
			rf.output = "pi 1.2.3\n"
			gotRes, err := ruled.ApplyRule(context.Background(), "install", "pi", RuleOptions{
				Bytecode:   programs.Bytecode,
				HTTPClient: hc,
			})
			if err != nil {
				t.Fatalf("rule pi install failed: %v", err)
			}
			if gotRes.Provider != wantRes.Provider || gotRes.State != wantRes.State || gotRes.Channel != wantRes.Channel || gotRes.Version != wantRes.Version {
				t.Fatalf("result mismatch:\nwant: %+v\ngot:  %+v", wantRes, gotRes)
			}
			wantRelBin, _ := filepath.Rel(legacy.dir("pi"), wantRes.Binary)
			gotRelBin, _ := filepath.Rel(ruled.dir("pi"), gotRes.Binary)
			wantRelDir, _ := filepath.Rel(legacy.dir("pi"), wantRes.BinDir)
			gotRelDir, _ := filepath.Rel(ruled.dir("pi"), gotRes.BinDir)
			if gotRelBin != wantRelBin || gotRelDir != wantRelDir {
				t.Fatalf("path mismatch:\nwant bin=%s dir=%s\ngot  bin=%s dir=%s", wantRelBin, wantRelDir, gotRelBin, gotRelDir)
			}
			if osName == "windows" {
				// Both .cmd and extension-less POSIX shim must exist and pass validation.
				if err := verifyNPMShim(filepath.Join(ruled.dir("pi"), "npm"), "pi"); err != nil {
					t.Fatalf("windows npm shim invalid: %v", err)
				}
			}
		})
	}
}

func TestApplyRuleRejectsNamesThatLeaveTheRoot(t *testing.T) {
	m, _ := fixture(t)
	for _, id := range []string{"../evil", "a/b", `a\b`, "..", ""} {
		for _, op := range []string{"install", "uninstall"} {
			if _, err := m.ApplyRule(context.Background(), op, id, RuleOptions{Bytecode: programs.Bytecode}); err == nil || !strings.Contains(err.Error(), "invalid program name") {
				t.Fatalf("%s %q: got %v", op, id, err)
			}
		}
	}
}

func TestReplaceDirKeepsOldWhenNewIsMissing(t *testing.T) {
	dir := t.TempDir()
	final := filepath.Join(dir, "npm")
	if err := os.MkdirAll(final, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(final, "old"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replaceDir(filepath.Join(dir, "missing"), final); err == nil {
		t.Fatal("expected an error")
	}
	if _, err := os.Stat(filepath.Join(final, "old")); err != nil {
		t.Fatalf("previous installation lost: %v", err)
	}
}

func TestApplyRuleInstallsClaudeMatchesLegacyOnLinuxAndWindows(t *testing.T) {
	payload := []byte("claude-native-binary")
	sum := sha256.Sum256(payload)
	checksum := hex.EncodeToString(sum[:])

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/claude-code-releases/latest":
			w.Write([]byte("2.1.0\n"))
		case "/claude-code-releases/2.1.0/manifest.json":
			json.NewEncoder(w).Encode(map[string]any{
				"platforms": map[string]any{
					"linux-x64": map[string]any{"checksum": checksum, "size": len(payload)},
					"win32-x64": map[string]any{"checksum": checksum, "size": len(payload)},
				},
			})
		case "/claude-code-releases/2.1.0/linux-x64/claude", "/claude-code-releases/2.1.0/win32-x64/claude.exe":
			w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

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
	oldClient := client
	client = hc
	t.Cleanup(func() { client = oldClient })

	for _, osName := range []string{"linux", "windows"} {
		t.Run(osName, func(t *testing.T) {
			legacy, lf := fixture(t)
			legacy.OS = osName
			lf.output = "2.1.0 (Claude Code)\n"
			legacy.Manifest.Providers[0] = Provider{
				ID:     "claude",
				Binary: "claude",
				Source: "https://code.claude.com/docs/en/setup",
				Recipes: map[string]Recipe{
					osName: {Channel: "claude", UpdateURL: "https://downloads.claude.ai/claude-code-releases", BinDir: "bin"},
				},
			}
			wantRes, err := legacy.Apply(context.Background(), "install", "claude")
			if err != nil {
				t.Fatalf("legacy claude install failed: %v", err)
			}

			ruled, rf := fixture(t)
			ruled.OS = osName
			rf.output = "2.1.0 (Claude Code)\n"
			ruled.Manifest = legacy.Manifest
			gotRes, err := ruled.ApplyRule(context.Background(), "install", "claude", RuleOptions{
				Bytecode:   programs.Bytecode,
				HTTPClient: hc,
			})
			if err != nil {
				t.Fatalf("rule claude install failed: %v", err)
			}
			if gotRes.Provider != wantRes.Provider || gotRes.State != wantRes.State || gotRes.Channel != wantRes.Channel || gotRes.Version != wantRes.Version {
				t.Fatalf("result mismatch:\nwant: %+v\ngot:  %+v", wantRes, gotRes)
			}
			wantRelBin, _ := filepath.Rel(legacy.dir("claude"), wantRes.Binary)
			gotRelBin, _ := filepath.Rel(ruled.dir("claude"), gotRes.Binary)
			wantRelDir, _ := filepath.Rel(legacy.dir("claude"), wantRes.BinDir)
			gotRelDir, _ := filepath.Rel(ruled.dir("claude"), gotRes.BinDir)
			if gotRelBin != wantRelBin || gotRelDir != wantRelDir {
				t.Fatalf("path mismatch:\nwant bin=%s dir=%s\ngot  bin=%s dir=%s", wantRelBin, wantRelDir, gotRelBin, gotRelDir)
			}
			wantRec, _ := os.ReadFile(filepath.Join(legacy.dir("claude"), "receipt.json"))
			gotRec, _ := os.ReadFile(filepath.Join(ruled.dir("claude"), "receipt.json"))
			if string(gotRec) != string(wantRec) {
				t.Fatalf("receipt mismatch:\nwant:\n%s\ngot:\n%s", wantRec, gotRec)
			}
			if st, err := ruled.Status(context.Background(), "claude"); err != nil || st.State != "installed" {
				t.Fatalf("Status after rule install failed: %+v %v", st, err)
			}
			if entries, _ := filepath.Glob(filepath.Join(ruled.dir("claude"), "payload-stage-*")); len(entries) != 0 {
				t.Fatalf("staging directory left behind: %v", entries)
			}
		})
	}
}

func TestApplyRuleRejectsBadClaudeSizeAndChecksum(t *testing.T) {
	payload := []byte("claude-native-binary")
	sum := sha256.Sum256(payload)
	goodChecksum := hex.EncodeToString(sum[:])

	for _, tc := range []struct {
		name     string
		checksum string
		size     int
		wantErr  string
	}{
		{"wrong checksum", strings.Repeat("0", 64), len(payload), "checksum mismatch"},
		{"wrong size", goodChecksum, len(payload) + 10, "size mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/claude-code-releases/latest":
					w.Write([]byte("2.1.0\n"))
				case "/claude-code-releases/2.1.0/manifest.json":
					json.NewEncoder(w).Encode(map[string]any{
						"platforms": map[string]any{
							"linux-x64": map[string]any{"checksum": tc.checksum, "size": tc.size},
						},
					})
				case "/claude-code-releases/2.1.0/linux-x64/claude":
					w.Write(payload)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)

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
			oldClient := client
			client = hc
			t.Cleanup(func() { client = oldClient })

			m, f := fixture(t)
			m.OS = "linux"
			m.Manifest.Providers[0] = Provider{
				ID:     "claude",
				Binary: "claude",
				Source: "https://code.claude.com/docs/en/setup",
				Recipes: map[string]Recipe{
					"linux": {Channel: "claude", UpdateURL: "https://downloads.claude.ai/claude-code-releases", BinDir: "bin"},
				},
			}
			if _, err := m.ApplyRule(context.Background(), "install", "claude", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc}); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected %q, got %v", tc.wantErr, err)
			}
			if len(f.calls) != 0 {
				t.Fatalf("unverified binary executed: %v", f.calls)
			}
		})
	}
}

func TestApplyRuleInstallsAgyMatchesLegacyOnLinuxAndWindows(t *testing.T) {
	linuxTB := tarGzBytes(t, "nested/antigravity", []byte("agy-linux-binary"))
	linuxSum := sha512.Sum512(linuxTB)
	winBin := []byte("agy-windows-binary")
	winSum := sha512.Sum512(winBin)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifests/linux_amd64.json":
			json.NewEncoder(w).Encode(map[string]any{
				"version": "0.9.0",
				"url":     "https://antigravity.example.invalid/agy-linux.tar.gz",
				"sha512":  hex.EncodeToString(linuxSum[:]),
			})
		case "/agy-linux.tar.gz":
			w.Write(linuxTB)
		case "/manifests/windows_amd64.json":
			json.NewEncoder(w).Encode(map[string]any{
				"version": "0.9.0",
				"url":     "https://antigravity.example.invalid/agy-windows.exe",
				"sha512":  hex.EncodeToString(winSum[:]),
			})
		case "/agy-windows.exe":
			w.Write(winBin)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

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
	oldClient := client
	client = hc
	t.Cleanup(func() { client = oldClient })

	for _, tc := range []struct {
		osName string
		bin    string
	}{
		{"linux", "bin/agy"},
		{"windows", "bin/agy.exe"},
	} {
		t.Run(tc.osName, func(t *testing.T) {
			legacy, lf := fixture(t)
			legacy.OS = tc.osName
			lf.output = "agy 0.9.0\n"
			legacy.Manifest.Providers[0] = Provider{
				ID:     "agy",
				Binary: "agy",
				Source: "https://antigravity.google/download",
				Recipes: map[string]Recipe{
					tc.osName: {
						Channel:       "update-manifest",
						UpdateURL:     "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/" + tc.osName + "_amd64.json",
						ArchiveBinary: "nested/antigravity",
						Bin:           tc.bin,
						BinDir:        "bin",
					},
				},
			}
			wantRes, err := legacy.Apply(context.Background(), "install", "agy")
			if err != nil {
				t.Fatalf("legacy agy install failed: %v", err)
			}

			ruled, rf := fixture(t)
			ruled.OS = tc.osName
			rf.output = "agy 0.9.0\n"
			ruled.Manifest = legacy.Manifest
			gotRes, err := ruled.ApplyRule(context.Background(), "install", "agy", RuleOptions{
				Bytecode:   programs.Bytecode,
				HTTPClient: hc,
			})
			if err != nil {
				t.Fatalf("rule agy install failed: %v", err)
			}
			if gotRes.Provider != wantRes.Provider || gotRes.State != wantRes.State || gotRes.Channel != wantRes.Channel || gotRes.Version != wantRes.Version {
				t.Fatalf("result mismatch:\nwant: %+v\ngot:  %+v", wantRes, gotRes)
			}
			wantRelBin, _ := filepath.Rel(legacy.dir("agy"), wantRes.Binary)
			gotRelBin, _ := filepath.Rel(ruled.dir("agy"), gotRes.Binary)
			wantRelDir, _ := filepath.Rel(legacy.dir("agy"), wantRes.BinDir)
			gotRelDir, _ := filepath.Rel(ruled.dir("agy"), gotRes.BinDir)
			if gotRelBin != wantRelBin || gotRelDir != wantRelDir {
				t.Fatalf("path mismatch:\nwant bin=%s dir=%s\ngot  bin=%s dir=%s", wantRelBin, wantRelDir, gotRelBin, gotRelDir)
			}
			wantRec, _ := os.ReadFile(filepath.Join(legacy.dir("agy"), "receipt.json"))
			gotRec, _ := os.ReadFile(filepath.Join(ruled.dir("agy"), "receipt.json"))
			if string(gotRec) != string(wantRec) {
				t.Fatalf("receipt mismatch:\nwant:\n%s\ngot:\n%s", wantRec, gotRec)
			}
			if st, err := ruled.Status(context.Background(), "agy"); err != nil || st.State != "installed" {
				t.Fatalf("Status after rule install failed: %+v %v", st, err)
			}
			if entries, _ := filepath.Glob(filepath.Join(ruled.dir("agy"), "payload-stage-*")); len(entries) != 0 {
				t.Fatalf("staging directory left behind: %v", entries)
			}
		})
	}
}

func TestApplyRuleRejectsBadAgySHA512(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifests/linux_amd64.json":
			json.NewEncoder(w).Encode(map[string]any{
				"version": "0.9.0",
				"url":     "https://antigravity.example.invalid/agy-linux.tar.gz",
				"sha512":  strings.Repeat("0", 128),
			})
		case "/agy-linux.tar.gz":
			w.Write(tarGzBytes(t, "antigravity", []byte("tampered")))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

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
	oldClient := client
	client = hc
	t.Cleanup(func() { client = oldClient })

	m, f := fixture(t)
	m.OS = "linux"
	m.Manifest.Providers[0] = Provider{
		ID:     "agy",
		Binary: "agy",
		Source: "https://antigravity.google/download",
		Recipes: map[string]Recipe{
			"linux": {
				Channel:       "update-manifest",
				UpdateURL:     "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_amd64.json",
				ArchiveBinary: "antigravity",
				Bin:           "bin/agy",
				BinDir:        "bin",
			},
		},
	}
	if _, err := m.ApplyRule(context.Background(), "install", "agy", RuleOptions{Bytecode: programs.Bytecode, HTTPClient: hc}); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("unverified binary executed: %v", f.calls)
	}
}

type envRunner struct {
	fakeRunner
	homes []string
}

func (r *envRunner) Run(ctx context.Context, args []string, cwd string, env map[string]string, capture bool) (string, error) {
	r.homes = append(r.homes, env["HOME"])
	return r.fakeRunner.Run(ctx, args, cwd, env, capture)
}

// Without the catalog environment the version check runs in the home directory
// of the person, where the program may write next to the sign-in files.
func TestRuleRunsProgramInCatalogHome(t *testing.T) {
	m, _ := fixture(t)
	runner := &envRunner{fakeRunner: fakeRunner{output: "agy 0.9.0\n"}}
	m.Runner = runner
	m.Manifest.Providers[0] = Provider{ID: "agy", Binary: "agy", Recipes: map[string]Recipe{
		"linux": {Channel: "update-manifest", Bin: "bin/agy", BinDir: "bin", Env: map[string]string{"HOME": "{dir}/home"}},
	}}
	dir := m.dir("agy")
	stage := filepath.Join(dir, "payload-stage-1")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{".lminstall-owner": "agy\n", "payload-stage-1/agy": "binary"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	h := &ruleHooks{ctx: context.Background(), m: m, dir: dir, id: "agy", stage: stage, binRel: "payload-stage-1/agy", linkCmd: "agy"}
	if err := h.Publish("0.9.0"); err != nil {
		t.Fatal(err)
	}
	if st, err := m.RuleStatus(context.Background(), "agy"); err != nil || st.State != "installed" {
		t.Fatalf("status %+v %v", st, err)
	}
	if len(runner.homes) != 2 {
		t.Fatalf("runs: %v", runner.homes)
	}
	for _, home := range runner.homes {
		if filepath.Clean(home) != filepath.Join(dir, "home") {
			t.Fatalf("ran in home %q", home)
		}
	}
}
