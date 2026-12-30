package install

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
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
