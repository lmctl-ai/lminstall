package driver

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/lmctl-ai/lminstall/programs"
)

// Fault 4: kimi and muse must reject manifests with wrong version, channel, or checksum algorithm.
func TestKimiAndMuseManifestValidation(t *testing.T) {
	hash64 := strings.Repeat("a", 64)

	t.Run("kimi wrong manifest version", func(t *testing.T) {
		client := fakePlanClient(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/kimi-code/latest":
				w.Write([]byte("1.2.3\n"))
			case "/kimi-code/binaries/1.2.3/manifest.json":
				w.Write([]byte(`{"version":"9.9.9","platforms":{"linux-x64":{"filename":"kimi-linux-x64","checksum":"` + hash64 + `"}}}`))
			default:
				http.NotFound(w, r)
			}
		})
		plans, err := Plan(context.Background(), Options{OS: "linux", CPU: "x64", Filter: []string{"kimi"}, HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		if len(plans) != 1 || plans[0].Status != "error" || !strings.Contains(plans[0].Reason, "another version") {
			t.Fatalf("expected kimi manifest version error, got %+v", plans)
		}
	})

	for _, tc := range []struct {
		name    string
		channel string
		version string
		algo    string
	}{
		{"wrong channel", "muse-beta", "2.0.0", "sha256"},
		{"wrong release version", "muse-stable", "9.9.9", "sha256"},
		{"wrong checksum algorithm", "muse-stable", "2.0.0", "md5"},
	} {
		t.Run("muse "+tc.name, func(t *testing.T) {
			client := fakePlanClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/muse-code/channels/muse-stable":
					w.Write([]byte(`{"channel":"` + tc.channel + `","version":"2.0.0","manifest_url":"https://api.meta.ai/muse-code/releases/2.0.0/manifest.json","urgency":"none","notification_text":""}`))
				case "/muse-code/releases/2.0.0/manifest.json":
					w.Write([]byte(`{"version":"` + tc.version + `","checksum_algorithm":"` + tc.algo + `","artifacts":{"x86_linux":{"url":"https://api.meta.ai/muse-linux-x64","checksum":"` + hash64 + `","size":555}}}`))
				default:
					http.NotFound(w, r)
				}
			})
			plans, err := Plan(context.Background(), Options{OS: "linux", CPU: "x64", Filter: []string{"muse"}, HTTPClient: client})
			if err != nil {
				t.Fatal(err)
			}
			if len(plans) != 1 || plans[0].Status != "error" || !strings.Contains(plans[0].Reason, "invalid Muse release manifest") {
				t.Fatalf("expected muse manifest validation error for %s, got %+v", tc.name, plans)
			}
		})
	}
}

// Fault 6: GitHub token is sent only to api.github.com (never to other hosts or across redirects).
func TestReadSendsGitHubTokenOnlyToAPIHost(t *testing.T) {
	hash64 := strings.Repeat("a", 64)
	var mu sync.Mutex
	seen := map[string]string{}

	client := fakePlanClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path] = r.Header.Get("Authorization")
		mu.Unlock()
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

	t.Setenv("GITHUB_TOKEN", "test-gh-token")
	t.Setenv("GH_TOKEN", "")
	plans, err := Plan(context.Background(), Options{OS: "linux", CPU: "x64", Filter: []string{"lmtui"}, HTTPClient: client})
	if err != nil || len(plans) != 1 || plans[0].Status != "ok" {
		t.Fatalf("unexpected plan: %+v %v", plans, err)
	}
	if got := seen["/repos/lmctl-ai/lmtui/releases/latest"]; got != "Bearer test-gh-token" {
		t.Fatalf("expected GITHUB_TOKEN on api.github.com, got %q", got)
	}
	if got := seen["/lmctl-ai/lmtui/releases/download/v0.2.8/SHA256SUMS"]; got != "" {
		t.Fatalf("token leaked to non-API host: %q", got)
	}

	// GH_TOKEN is used when GITHUB_TOKEN is unset.
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "fallback-gh-token")
	seen = map[string]string{}
	plans, err = Plan(context.Background(), Options{OS: "linux", CPU: "x64", Filter: []string{"lmtui"}, HTTPClient: client})
	if err != nil || len(plans) != 1 || plans[0].Status != "ok" {
		t.Fatalf("unexpected plan with GH_TOKEN: %+v %v", plans, err)
	}
	if got := seen["/repos/lmctl-ai/lmtui/releases/latest"]; got != "Bearer fallback-gh-token" {
		t.Fatalf("expected GH_TOKEN on api.github.com, got %q", got)
	}
	if got := seen["/lmctl-ai/lmtui/releases/download/v0.2.8/SHA256SUMS"]; got != "" {
		t.Fatalf("GH_TOKEN leaked to non-API host: %q", got)
	}
}

func TestOldNameTuiautoResolvesToLMTui(t *testing.T) {
	aliases, err := RuleAliases(programs.Bytecode, nil)
	if err != nil {
		t.Fatal(err)
	}
	if aliases["tuiauto"] != "lmtui" {
		t.Fatalf("expected tuiauto -> lmtui alias, got %+v", aliases)
	}

	hash64 := strings.Repeat("c", 64)
	client := fakePlanClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/lmctl-ai/lmtui/releases/latest":
			w.Write([]byte(`{"tag_name":"v0.2.8","assets":[
				{"name":"lmtui-linux-x64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/lmctl-ai/lmtui/releases/download/v0.2.8/lmtui-linux-x64.tar.gz"}
			]}`))
		default:
			http.NotFound(w, r)
		}
	})
	plans, err := Plan(context.Background(), Options{OS: "linux", CPU: "x64", Filter: []string{"tuiauto"}, HTTPClient: client})
	if err != nil || len(plans) != 1 || plans[0].Program != "lmtui" || plans[0].Status != "ok" {
		t.Fatalf("expected tuiauto plan to resolve to lmtui, got %+v %v", plans, err)
	}
}
