package driver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lmctl-ai/lminstall/programs"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fakePlanClient(t *testing.T, handler http.HandlerFunc) *http.Client {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	base := srv.Client().Transport
	host := strings.TrimPrefix(srv.URL, "https://")
	return &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			c := r.Clone(r.Context())
			u := *c.URL
			u.Host = host
			c.URL = &u
			return base.RoundTrip(c)
		}),
	}
}

func stepArgs(p ProgramPlan, op string) [][]string {
	var out [][]string
	for _, s := range p.Steps {
		if s.Op == op {
			out = append(out, s.Args)
		}
	}
	return out
}

func TestPlanAllFourProgramsAcrossSixSystems(t *testing.T) {
	hash64 := strings.Repeat("a", 64)
	hash64b := strings.Repeat("b", 64)
	hash64c := strings.Repeat("c", 64)
	hash64d := strings.Repeat("d", 64)
	hash128 := strings.Repeat("e", 128)

	client := fakePlanClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/lmctl-ai/lmtui/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{
				"tag_name": "v0.2.8",
				"assets": [
					{"name":"lmtui-linux-x64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/lmctl-ai/lmtui/releases/download/v0.2.8/lmtui-linux-x64.tar.gz"},
					{"name":"lmtui-linux-arm64.tar.gz","digest":"sha256:` + hash64b + `","browser_download_url":"https://github.com/lmctl-ai/lmtui/releases/download/v0.2.8/lmtui-linux-arm64.tar.gz"},
					{"name":"lmtui-darwin-arm64.tar.gz","digest":"sha256:` + hash64c + `","browser_download_url":"https://github.com/lmctl-ai/lmtui/releases/download/v0.2.8/lmtui-darwin-arm64.tar.gz"},
					{"name":"lmtui-windows-x64.zip","digest":"sha256:` + hash64d + `","browser_download_url":"https://github.com/lmctl-ai/lmtui/releases/download/v0.2.8/lmtui-windows-x64.zip"}
				]
			}`))
		case "/@earendil-works/pi-coding-agent/latest":
			w.Write([]byte(`{"version":"1.2.3"}`))
		case "/claude-code-releases/latest":
			w.Write([]byte("2.1.0\n"))
		case "/claude-code-releases/2.1.0/manifest.json":
			w.Write([]byte(`{
				"platforms": {
					"linux-x64":      {"checksum":"` + hash64 + `","size":326460080},
					"linux-x64-musl": {"checksum":"` + hash64b + `","size":112},
					"linux-arm64":    {"checksum":"` + hash64c + `","size":113},
					"darwin-x64":     {"checksum":"` + hash64 + `","size":211},
					"darwin-arm64":   {"checksum":"` + hash64b + `","size":212},
					"win32-x64":      {"checksum":"` + hash64c + `","size":311},
					"win32-arm64":    {"checksum":"` + hash64d + `","size":312}
				}
			}`))
		case "/manifests/linux_amd64.json", "/manifests/linux_arm64.json",
			"/manifests/darwin_amd64.json", "/manifests/darwin_arm64.json",
			"/manifests/windows_amd64.json", "/manifests/windows_arm64.json":
			ext := ".tar.gz"
			if strings.Contains(r.URL.Path, "windows_") {
				ext = ".exe"
			}
			w.Write([]byte(`{"version":"0.9.0","url":"https://example.invalid/agy` + ext + `","sha512":"` + hash128 + `"}`))
		default:
			http.NotFound(w, r)
		}
	})

	systems := []struct {
		spec          string
		lmtuiOK       bool
		lmtuiFile     string
		lmtuiExe      string
		claudePlat    string
		claudeExe     string
		claudeSize    string
		agyTarball    bool
		agyLinkTarget string
	}{
		{"linux-amd64", true, "lmtui-linux-x64.tar.gz", "lmtui", "linux-x64", "claude", "326460080", true, "antigravity"},
		{"linux-amd64-musl", true, "lmtui-linux-x64.tar.gz", "lmtui", "linux-x64-musl", "claude", "112", true, "antigravity"},
		{"linux-arm64", true, "lmtui-linux-arm64.tar.gz", "lmtui", "linux-arm64", "claude", "113", true, "antigravity"},
		{"darwin-amd64", false, "", "", "darwin-x64", "claude", "211", true, "antigravity"},
		{"darwin-arm64", true, "lmtui-darwin-arm64.tar.gz", "lmtui", "darwin-arm64", "claude", "212", true, "antigravity"},
		{"windows-amd64", true, "lmtui-windows-x64.zip", "lmtui.exe", "win32-x64", "claude.exe", "311", false, "agy.exe"},
		{"windows-arm64", false, "", "", "win32-arm64", "claude.exe", "312", false, "agy.exe"},
	}

	for _, sys := range systems {
		t.Run(sys.spec, func(t *testing.T) {
			osName, cpu, libc, err := ParseSystem(sys.spec)
			if err != nil {
				t.Fatal(err)
			}
			plans, err := Plan(context.Background(), Options{
				OS:         osName,
				CPU:        cpu,
				Libc:       libc,
				HTTPClient: client,
				Filter:     []string{"lmtui", "pi", "claude", "agy"},
			})
			if err != nil {
				t.Fatal(err)
			}
			byName := map[string]ProgramPlan{}
			for _, p := range plans {
				byName[p.Program] = p
			}
			if len(byName) != 4 {
				t.Fatalf("expected 4 programs, got %d: %+v", len(byName), plans)
			}

			// lmtui
			lt := byName["lmtui"]
			if len(lt.OldNames) != 1 || lt.OldNames[0] != "tuiauto" {
				t.Fatalf("lmtui missing old_name tuiauto: %+v", lt)
			}
			if sys.lmtuiOK {
				if lt.Status != "ok" || lt.Version != "v0.2.8" {
					t.Fatalf("lmtui unexpected status: %+v", lt)
				}
				fetches := stepArgs(lt, "fetch")
				if len(fetches) != 1 || !strings.HasSuffix(fetches[0][0], sys.lmtuiFile) || !strings.HasPrefix(fetches[0][1], "sha256:") {
					t.Fatalf("lmtui fetch mismatch: %+v", fetches)
				}
				links := stepArgs(lt, "link")
				if len(links) != 1 || links[0][0] != "lmtui" || links[0][1] != sys.lmtuiExe {
					t.Fatalf("lmtui link mismatch: %+v", links)
				}
				if len(stepArgs(lt, "publish")) != 1 {
					t.Fatalf("lmtui missing publish: %+v", lt.Steps)
				}
			} else if lt.Status != "unavailable" {
				t.Fatalf("lmtui expected unavailable on %s, got %+v", sys.spec, lt)
			}

			// pi
			pi := byName["pi"]
			if pi.Status != "ok" || pi.Version != "1.2.3" {
				t.Fatalf("pi unexpected status: %+v", pi)
			}
			if npms := stepArgs(pi, "npm"); len(npms) != 1 || npms[0][0] != "@earendil-works/pi-coding-agent@1.2.3" {
				t.Fatalf("pi npm mismatch: %+v", npms)
			}

			// claude
			cl := byName["claude"]
			if cl.Status != "ok" || cl.Version != "2.1.0" {
				t.Fatalf("claude unexpected status: %+v", cl)
			}
			cf := stepArgs(cl, "fetch")
			wantURL := "https://downloads.claude.ai/claude-code-releases/2.1.0/" + sys.claudePlat + "/" + sys.claudeExe
			if len(cf) != 1 || cf[0][0] != wantURL || cf[0][2] != sys.claudeSize || !strings.HasPrefix(cf[0][1], "sha256:") {
				t.Fatalf("claude fetch mismatch: %+v (want url=%s size=%s)", cf, wantURL, sys.claudeSize)
			}

			// agy
			ag := byName["agy"]
			if ag.Status != "ok" || ag.Version != "0.9.0" {
				t.Fatalf("agy unexpected status: %+v", ag)
			}
			af := stepArgs(ag, "fetch")
			if len(af) != 1 || !strings.HasPrefix(af[0][1], "sha512:") {
				t.Fatalf("agy fetch mismatch: %+v", af)
			}
			au := stepArgs(ag, "unpack")
			wantEntry := ""
			if sys.agyTarball {
				wantEntry = "antigravity"
			}
			if len(au) != 1 || au[0][0] != wantEntry {
				t.Fatalf("agy unpack mismatch: %+v (want %q)", au, wantEntry)
			}
			al := stepArgs(ag, "link")
			if len(al) != 1 || al[0][0] != "agy" || al[0][1] != sys.agyLinkTarget {
				t.Fatalf("agy link mismatch: %+v (want %q)", al, sys.agyLinkTarget)
			}
		})
	}
}

func TestLMTuiFallbackToSHA256SUMSAndPublicRedirect(t *testing.T) {
	hash64 := strings.Repeat("f", 64)
	t.Run("missing digest uses SHA256SUMS", func(t *testing.T) {
		client := fakePlanClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/lmctl-ai/lmtui/releases/latest":
				w.Write([]byte(`{"tag_name":"v0.2.8","assets":[
					{"name":"lmtui-linux-x64.tar.gz","digest":null,"browser_download_url":"https://github.com/lmctl-ai/lmtui/releases/download/v0.2.8/lmtui-linux-x64.tar.gz"},
					{"name":"SHA256SUMS","browser_download_url":"https://github.com/lmctl-ai/lmtui/releases/download/v0.2.8/SHA256SUMS"}
				]}`))
			case "/lmctl-ai/lmtui/releases/download/v0.2.8/SHA256SUMS":
				w.Write([]byte(hash64 + "  lmtui-linux-x64.tar.gz\n"))
			default:
				http.NotFound(w, r)
			}
		})
		plans, err := Plan(context.Background(), Options{OS: "linux", CPU: "x64", Filter: []string{"lmtui"}, HTTPClient: client})
		if err != nil || len(plans) != 1 || plans[0].Status != "ok" {
			t.Fatalf("unexpected plan: %+v %v", plans, err)
		}
		if fetches := stepArgs(plans[0], "fetch"); len(fetches) != 1 || fetches[0][1] != "sha256:"+hash64 {
			t.Fatalf("expected SHA256SUMS digest, got %+v", fetches)
		}
	})

	t.Run("API 429 falls back to public release redirect", func(t *testing.T) {
		client := fakePlanClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/lmctl-ai/lmtui/releases/latest":
				http.Error(w, "rate limited", http.StatusTooManyRequests)
			case "/lmctl-ai/lmtui/releases/latest":
				http.Redirect(w, r, "https://github.com/lmctl-ai/lmtui/releases/tag/v0.2.9", http.StatusFound)
			case "/lmctl-ai/lmtui/releases/tag/v0.2.9":
				w.Write([]byte("release page"))
			case "/lmctl-ai/lmtui/releases/download/v0.2.9/SHA256SUMS":
				w.Write([]byte(hash64 + "  lmtui-linux-x64.tar.gz\n"))
			default:
				http.NotFound(w, r)
			}
		})
		plans, err := Plan(context.Background(), Options{OS: "linux", CPU: "x64", Filter: []string{"lmtui"}, HTTPClient: client})
		if err != nil || len(plans) != 1 || plans[0].Status != "ok" || plans[0].Version != "v0.2.9" {
			t.Fatalf("unexpected redirect fallback plan: %+v %v", plans, err)
		}
		fetches := stepArgs(plans[0], "fetch")
		if len(fetches) != 1 || fetches[0][1] != "sha256:"+hash64 {
			t.Fatalf("expected redirect fallback fetch digest, got %+v", fetches)
		}
	})
}

func TestDriverRefusesTruncatedBytecode(t *testing.T) {
	cut := programs.Bytecode[:len(programs.Bytecode)/2]
	if _, err := Plan(context.Background(), Options{Bytecode: cut}); err == nil {
		t.Fatal("truncated bytecode accepted")
	}
}

func TestDriverWatchdogFiresOnEndlessLoop(t *testing.T) {
	loopFile := filepath.Join("testdata", "loop.dslb")
	b, err := os.ReadFile(loopFile)
	if err != nil {
		t.Skip("loop fixture not present:", err)
	}
	var fired atomic.Bool
	_, err = Plan(context.Background(), Options{
		Bytecode:    b,
		OS:          "linux",
		CPU:         "x64",
		IdleTimeout: 100 * time.Millisecond,
		OnAbort: func(rule, reason string) {
			fired.Store(true)
		},
	})
	if err == nil || !fired.Load() {
		t.Fatalf("expected watchdog timeout, got err=%v fired=%v", err, fired.Load())
	}
}

func TestDriverPathAndSchemeGuards(t *testing.T) {
	if isSafeRelPath("../evil") || isSafeRelPath("/abs/bin") || isSafeRelPath("C:\\bin") || isSafeRelPath(".") || isSafeRelPath("") {
		t.Fatal("unsafe relative path accepted")
	}
	if !isSafeRelPath("lmtui") || !isSafeRelPath("nested/bin/tool.exe") {
		t.Fatal("valid relative path rejected")
	}
	if isSafeCommand("../evil") || isSafeCommand("a/b") || isSafeCommand("a\\b") || isSafeCommand("") {
		t.Fatal("unsafe command accepted")
	}
	if isValidDigest("md5:1234") || isValidDigest("sha256:abc") {
		t.Fatal("invalid digest accepted")
	}
	if !isValidDigest("sha256:"+strings.Repeat("0", 64)) || !isValidDigest("sha512:"+strings.Repeat("f", 128)) {
		t.Fatal("valid digest rejected")
	}
}

func TestDriverRefusesPublishWithoutChecksumAndHTTPSDowngrade(t *testing.T) {
	// HTTPS -> HTTP downgrade in read must fail instead of falling back.
	downgradeClient := fakePlanClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.invalid/downgraded", http.StatusFound)
	})
	plans, err := Plan(context.Background(), Options{OS: "linux", CPU: "x64", Filter: []string{"pi"}, HTTPClient: downgradeClient})
	if err != nil {
		t.Fatal(err)
	}
	if len(plans) != 1 || plans[0].Status != "error" || !strings.Contains(plans[0].Reason, "requires HTTPS") {
		t.Fatalf("expected HTTPS downgrade error, got %+v", plans)
	}
}

// testdata/hostile.dslb is compiled from hostile.lms next to it.
func TestDriverRefusesHostileRules(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "hostile.dslb"))
	if err != nil {
		t.Fatal(err)
	}
	client := fakePlanClient(t, http.NotFound)
	for rule, want := range map[string]string{
		"flood":      "more than 500 calls",
		"reads":      "more than 50 addresses",
		"outside":    "unsafe link target path",
		"trailing":   "unsafe link target path",
		"command":    "unsafe link command",
		"name":       "names another program",
		"nosum":      "without checksum",
		"second":     "without checksum",
		"success":    "nothing",
		"unfinished": "without publish",
		"late":       "after publish",
		"version":    "invalid version",
		"spec":       "NAME@VERSION",
		"control":    "control characters",
	} {
		t.Run(rule, func(t *testing.T) {
			plans, err := Plan(context.Background(), Options{Bytecode: b, OS: "linux", CPU: "x64", Filter: []string{rule}, HTTPClient: client})
			if err != nil || len(plans) != 1 || plans[0].Status != "error" || !strings.Contains(plans[0].Reason, want) {
				t.Fatalf("want an error with %q, got %+v %v", want, plans, err)
			}
		})
	}
	if _, err := Plan(context.Background(), Options{Bytecode: b, Filter: []string{"nosuch"}}); err == nil {
		t.Fatal("unknown program accepted")
	}
	if _, err := Plan(context.Background(), Options{Bytecode: []byte{}}); err == nil {
		t.Fatal("empty bytecode accepted")
	}
}
