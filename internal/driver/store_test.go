package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lmctl-ai/lminstall/programs"
)

func rulesManifestJSON(num int64, file string, bc []byte, rollback bool) []byte {
	sum := sha256.Sum256(bc)
	doc := map[string]any{
		"number":  num,
		"file":    file,
		"sha256":  hex.EncodeToString(sum[:]),
		"size":    len(bc),
		"date":    "2026-12-30T18:00:00Z",
		"commit":  strings.Repeat("a", 40),
		"unknown": "ignored",
	}
	if rollback {
		doc["rollback"] = true
	}
	b, _ := json.Marshal(doc)
	return b
}

func TestLoadRulesRemoteCacheRollbackAndFallback(t *testing.T) {
	bc := programs.Bytecode
	cacheDir := filepath.Join(t.TempDir(), "rules")

	var mode atomic.Value
	var fileHits atomic.Int32
	mode.Store("v2")

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := mode.Load().(string)
		switch r.URL.Path {
		case "/lminstall/v0/latest.json":
			switch m {
			case "v2":
				w.Write(rulesManifestJSON(2, "programs-2.dslb", bc, false))
			case "v2-badhash":
				var obj map[string]any
				json.Unmarshal(rulesManifestJSON(2, "programs-2.dslb", bc, false), &obj)
				obj["sha256"] = strings.Repeat("0", 64)
				doc, _ := json.Marshal(obj)
				w.Write(doc)
			case "v1-no-rollback":
				w.Write(rulesManifestJSON(1, "programs-1.dslb", bc, false))
			case "v1-rollback":
				w.Write(rulesManifestJSON(1, "programs-1.dslb", bc, true))
			case "v3-bad-size":
				var obj map[string]any
				json.Unmarshal(rulesManifestJSON(3, "programs-3.dslb", bc, false), &obj)
				obj["size"] = len(bc) + 10
				doc, _ := json.Marshal(obj)
				w.Write(doc)
			case "v3-bad-bytes":
				w.Write(rulesManifestJSON(3, "programs-3.dslb", bc[:len(bc)/2], false))
			case "down":
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			case "downgrade":
				http.Redirect(w, r, "http://example.invalid/latest.json", http.StatusFound)
			}
		case "/lminstall/v0/programs-2.dslb", "/lminstall/v0/programs-1.dslb":
			fileHits.Add(1)
			w.Write(bc)
		case "/lminstall/v0/programs-3.dslb":
			fileHits.Add(1)
			if m == "v3-bad-bytes" {
				w.Write(bc[:len(bc)/2])
			} else {
				w.Write(bc)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	url := srv.URL + "/lminstall/v0/latest.json"
	hc := srv.Client()

	// 1. Fresh host with remote down falls back to built-in copy.
	mode.Store("down")
	got, err := LoadRules(context.Background(), StoreOptions{ManifestURL: url, CacheDir: cacheDir, HTTPClient: hc})
	if err != nil || got.Source != "builtin" || len(got.Bytecode) == 0 {
		t.Fatalf("expected builtin fallback, got source=%s err=%v", got.Source, err)
	}

	// 2. Remote #2 downloads, validates, and caches.
	mode.Store("v2")
	got, err = LoadRules(context.Background(), StoreOptions{ManifestURL: url, CacheDir: cacheDir, HTTPClient: hc})
	if err != nil || got.Source != "remote" || got.Manifest == nil || got.Manifest.Number != 2 {
		t.Fatalf("expected remote #2, got source=%s manifest=%+v err=%v", got.Source, got.Manifest, err)
	}
	if fileHits.Load() != 1 {
		t.Fatalf("expected 1 file download, got %d", fileHits.Load())
	}

	// 3. Same #2 with same sha256 reuses cache without re-downloading.
	got, err = LoadRules(context.Background(), StoreOptions{ManifestURL: url, CacheDir: cacheDir, HTTPClient: hc})
	if err != nil || got.Source != "cache" || fileHits.Load() != 1 {
		t.Fatalf("expected cache reuse without download, got source=%s hits=%d err=%v", got.Source, fileHits.Load(), err)
	}

	// 4. Same #2 with changed sha256 is refused (immutable numbered file).
	mode.Store("v2-badhash")
	got, err = LoadRules(context.Background(), StoreOptions{ManifestURL: url, CacheDir: cacheDir, HTTPClient: hc})
	if err != nil || got.Source != "cache" || !strings.Contains(got.Notice, "changed checksum") {
		t.Fatalf("expected changed checksum refusal, got source=%s notice=%q err=%v", got.Source, got.Notice, err)
	}

	// 5. Older #1 WITHOUT rollback mark is refused; cache stays at #2.
	mode.Store("v1-no-rollback")
	got, err = LoadRules(context.Background(), StoreOptions{ManifestURL: url, CacheDir: cacheDir, HTTPClient: hc})
	if err != nil || got.Source != "cache" || got.Manifest.Number != 2 || !strings.Contains(got.Notice, "without rollback mark") {
		t.Fatalf("expected older number refused, got source=%s manifest=%+v notice=%q err=%v", got.Source, got.Manifest, got.Notice, err)
	}

	// 6. Bad size or truncated bytecode keeps cached #2.
	for _, m := range []string{"v3-bad-size", "v3-bad-bytes", "downgrade"} {
		mode.Store(m)
		got, err = LoadRules(context.Background(), StoreOptions{ManifestURL: url, CacheDir: cacheDir, HTTPClient: hc})
		if err != nil || got.Source != "cache" || got.Manifest.Number != 2 {
			t.Fatalf("%s: expected cached #2 kept, got source=%s manifest=%+v notice=%q err=%v", m, got.Source, got.Manifest, got.Notice, err)
		}
	}

	// 7. Older #1 WITH rollback: true is accepted and replaces the cache.
	mode.Store("v1-rollback")
	got, err = LoadRules(context.Background(), StoreOptions{ManifestURL: url, CacheDir: cacheDir, HTTPClient: hc})
	if err != nil || got.Source != "remote" || got.Manifest.Number != 1 || !strings.Contains(got.Notice, "rolled back") {
		t.Fatalf("expected rollback #2 -> #1 accepted, got source=%s manifest=%+v notice=%q err=%v", got.Source, got.Manifest, got.Notice, err)
	}

	// 8. Verify cache file on disk really holds #1.
	meta, _, err := readCachedRules(cacheDir, programs.SchemaV0, func(string) {})
	if err != nil || meta.Number != 1 {
		t.Fatalf("expected persisted cache #1, got %+v err=%v", meta, err)
	}

	// 9. Corrupt cached file falls back cleanly to built-in copy when remote is down.
	mode.Store("down")
	os.WriteFile(filepath.Join(cacheDir, meta.File), []byte("corrupt"), 0o600)
	got, err = LoadRules(context.Background(), StoreOptions{ManifestURL: url, CacheDir: cacheDir, HTTPClient: hc})
	if err != nil || got.Source != "builtin" {
		t.Fatalf("expected builtin fallback on corrupt cache, got source=%s err=%v", got.Source, err)
	}

	// 10. Non-HTTPS manifest URL is rejected (falls back to builtin).
	got, err = LoadRules(context.Background(), StoreOptions{ManifestURL: "http://example.invalid/latest.json", CacheDir: cacheDir, HTTPClient: hc})
	if err != nil || got.Source != "builtin" || !strings.Contains(got.Notice, "requires HTTPS") {
		t.Fatalf("expected HTTPS refusal, got source=%s notice=%q err=%v", got.Source, got.Notice, err)
	}
}

func TestLoadRulesRefusesRedirectToAnotherHost(t *testing.T) {
	bc := programs.Bytecode
	files := func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "latest.json") {
			w.Write(rulesManifestJSON(9, "programs-9.dslb", bc, false))
		} else {
			w.Write(bc)
		}
	}
	other := httptest.NewTLSServer(http.HandlerFunc(files))
	t.Cleanup(other.Close)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	got, err := LoadRules(context.Background(), StoreOptions{ManifestURL: srv.URL + "/latest.json", CacheDir: t.TempDir(), HTTPClient: srv.Client()})
	if err != nil || got.Source != "builtin" || !strings.Contains(got.Notice, "another host") {
		t.Fatalf("got source=%s notice=%q err=%v", got.Source, got.Notice, err)
	}
}

func TestCachedRulesSurviveStopBeforeManifest(t *testing.T) {
	bc := programs.Bytecode
	dir := t.TempDir()
	var m RulesManifest
	if err := json.Unmarshal(rulesManifestJSON(4, "programs-4.dslb", bc, false), &m); err != nil {
		t.Fatal(err)
	}
	if err := saveCachedRules(dir, m, bc, ""); err != nil {
		t.Fatal(err)
	}
	// Killed after the new file was written, before the manifest named it.
	if err := os.WriteFile(filepath.Join(dir, "programs-5.dslb"), []byte("newer"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, _, err := readCachedRules(dir, programs.SchemaV0, func(string) {})
	if err != nil || got.Number != 4 {
		t.Fatalf("got #%d err=%v", got.Number, err)
	}
}
