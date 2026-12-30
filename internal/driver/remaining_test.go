package driver

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestPlanRemainingThirteenProgramsAcrossSixSystems(t *testing.T) {
	hash64 := strings.Repeat("a", 64)
	client := fakePlanClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/@google/gemini-cli/latest":
			w.Write([]byte(`{"version":"0.1.0"}`))
		case "/@deepseek-ai/dsh/latest":
			w.Write([]byte(`{"version":"0.2.0"}`))
		case "/@lmctl-ai/lmctl/latest":
			w.Write([]byte(`{"version":"0.2.540"}`))
		case "/lmctl-ai/miniplayer/HEAD/package.json":
			w.Write([]byte(`{"name":"@lmctl-ai/miniplayer","version":"0.3.0"}`))
		case "/lmctl-ai/lmctl/releases/latest/download/latest.json":
			w.Write([]byte(`{"version":"0.2.547","file":"lmctl-ai-lmctl-0.2.547.tgz","sha256":"` + hash64 + `","size":1234,"commit":"` + strings.Repeat("b", 40) + `","date":"2026-12-30T18:00:00Z"}`))
		case "/repos/github/copilot-cli/releases/latest":
			w.Write([]byte(`{"tag_name":"v1.0.0","assets":[
				{"name":"copilot-linux-x64.tar.gz","browser_download_url":"https://github.com/github/copilot-cli/releases/download/v1.0.0/copilot-linux-x64.tar.gz"},
				{"name":"copilot-linux-arm64.tar.gz","browser_download_url":"https://github.com/github/copilot-cli/releases/download/v1.0.0/copilot-linux-arm64.tar.gz"},
				{"name":"copilot-darwin-x64.tar.gz","browser_download_url":"https://github.com/github/copilot-cli/releases/download/v1.0.0/copilot-darwin-x64.tar.gz"},
				{"name":"copilot-darwin-arm64.tar.gz","browser_download_url":"https://github.com/github/copilot-cli/releases/download/v1.0.0/copilot-darwin-arm64.tar.gz"},
				{"name":"copilot-win32-x64.zip","browser_download_url":"https://github.com/github/copilot-cli/releases/download/v1.0.0/copilot-win32-x64.zip"},
				{"name":"copilot-win32-arm64.zip","browser_download_url":"https://github.com/github/copilot-cli/releases/download/v1.0.0/copilot-win32-arm64.zip"},
				{"name":"SHA256SUMS.txt","browser_download_url":"https://github.com/github/copilot-cli/releases/download/v1.0.0/SHA256SUMS.txt"}
			]}`))
		case "/github/copilot-cli/releases/download/v1.0.0/SHA256SUMS.txt":
			w.Write([]byte(
				hash64 + "  copilot-linux-x64.tar.gz\n" +
					hash64 + "  copilot-linux-arm64.tar.gz\n" +
					hash64 + "  copilot-darwin-x64.tar.gz\n" +
					hash64 + "  copilot-darwin-arm64.tar.gz\n" +
					hash64 + "  copilot-win32-x64.zip\n" +
					hash64 + "  copilot-win32-arm64.zip\n",
			))
		case "/repos/anomalyco/opencode/releases/latest":
			w.Write([]byte(`{"tag_name":"v1.1.0","assets":[
				{"name":"opencode-linux-x64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/anomalyco/opencode/releases/download/v1.1.0/opencode-linux-x64.tar.gz"},
				{"name":"opencode-linux-arm64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/anomalyco/opencode/releases/download/v1.1.0/opencode-linux-arm64.tar.gz"},
				{"name":"opencode-darwin-x64.zip","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/anomalyco/opencode/releases/download/v1.1.0/opencode-darwin-x64.zip"},
				{"name":"opencode-darwin-arm64.zip","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/anomalyco/opencode/releases/download/v1.1.0/opencode-darwin-arm64.zip"},
				{"name":"opencode-windows-x64.zip","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/anomalyco/opencode/releases/download/v1.1.0/opencode-windows-x64.zip"},
				{"name":"opencode-windows-arm64.zip","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/anomalyco/opencode/releases/download/v1.1.0/opencode-windows-arm64.zip"}
			]}`))
		case "/repos/QwenLM/qwen-code/releases":
			if r.URL.Query().Get("page") == "2" {
				w.Write([]byte(`[
					{"tag_name":"v2.1.0-preview","prerelease":true,"assets":[]},
					{"tag_name":"v2.0.0","assets":[
						{"name":"qwen-code-linux-x64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/QwenLM/qwen-code/releases/download/v2.0.0/qwen-code-linux-x64.tar.gz"},
						{"name":"qwen-code-linux-arm64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/QwenLM/qwen-code/releases/download/v2.0.0/qwen-code-linux-arm64.tar.gz"},
						{"name":"qwen-code-darwin-x64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/QwenLM/qwen-code/releases/download/v2.0.0/qwen-code-darwin-x64.tar.gz"},
						{"name":"qwen-code-darwin-arm64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/QwenLM/qwen-code/releases/download/v2.0.0/qwen-code-darwin-arm64.tar.gz"},
						{"name":"qwen-code-win-x64.zip","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/QwenLM/qwen-code/releases/download/v2.0.0/qwen-code-win-x64.zip"},
						{"name":"qwen-code-win-arm64.zip","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/QwenLM/qwen-code/releases/download/v2.0.0/qwen-code-win-arm64.zip"}
					]}
				]`))
				return
			}
			w.Header().Set("Link", `<https://api.github.com/repos/QwenLM/qwen-code/releases?per_page=50&page=2>; rel="next"`)
			w.Write([]byte(`[{"tag_name":"sdk-v0.1.0","assets":[]}]`))
		case "/repos/lmctl-ai/lmplayer/releases/latest":
			w.Write([]byte(`{"tag_name":"v3.0.0","assets":[
				{"name":"lmplayer-3.0.0-linux-x64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/lmctl-ai/lmplayer/releases/download/v3.0.0/lmplayer-3.0.0-linux-x64.tar.gz"},
				{"name":"lmplayer-3.0.0-linux-arm64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/lmctl-ai/lmplayer/releases/download/v3.0.0/lmplayer-3.0.0-linux-arm64.tar.gz"},
				{"name":"lmplayer-3.0.0-darwin-x64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/lmctl-ai/lmplayer/releases/download/v3.0.0/lmplayer-3.0.0-darwin-x64.tar.gz"},
				{"name":"lmplayer-3.0.0-darwin-arm64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/lmctl-ai/lmplayer/releases/download/v3.0.0/lmplayer-3.0.0-darwin-arm64.tar.gz"},
				{"name":"lmplayer-3.0.0-windows-x64.zip","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/lmctl-ai/lmplayer/releases/download/v3.0.0/lmplayer-3.0.0-windows-x64.zip"},
				{"name":"lmplayer-3.0.0-windows-arm64.zip","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/lmctl-ai/lmplayer/releases/download/v3.0.0/lmplayer-3.0.0-windows-arm64.zip"}
			]}`))
		case "/repos/lmctl-ai/kimi-code/releases/latest":
			w.Write([]byte(`{"tag_name":"v1.5.0","assets":[
				{"name":"kimi-code-linux-x64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/lmctl-ai/kimi-code/releases/download/v1.5.0/kimi-code-linux-x64.tar.gz"},
				{"name":"kimi-code-linux-arm64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/lmctl-ai/kimi-code/releases/download/v1.5.0/kimi-code-linux-arm64.tar.gz"},
				{"name":"kimi-code-darwin-x64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/lmctl-ai/kimi-code/releases/download/v1.5.0/kimi-code-darwin-x64.tar.gz"},
				{"name":"kimi-code-darwin-arm64.tar.gz","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/lmctl-ai/kimi-code/releases/download/v1.5.0/kimi-code-darwin-arm64.tar.gz"}
			]}`))
		case "/repos/lmctl-ai/guiauto-dist/releases/latest":
			w.Write([]byte(`{"tag_name":"v0.4.0","assets":[
				{"name":"guiauto-windows-x64.zip","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/lmctl-ai/guiauto-dist/releases/download/v0.4.0/guiauto-windows-x64.zip"},
				{"name":"guiauto-windows-arm64.zip","digest":"sha256:` + hash64 + `","browser_download_url":"https://github.com/lmctl-ai/guiauto-dist/releases/download/v0.4.0/guiauto-windows-arm64.zip"}
			]}`))
		case "/kimi-code/latest":
			w.Write([]byte("1.2.3\n"))
		case "/kimi-code/binaries/1.2.3/manifest.json":
			w.Write([]byte(`{"version":"1.2.3","platforms":{
				"linux-x64":{"filename":"kimi-linux-x64","checksum":"` + hash64 + `"},
				"linux-arm64":{"filename":"kimi-linux-arm64","checksum":"` + hash64 + `"},
				"darwin-x64":{"filename":"kimi-darwin-x64","checksum":"` + hash64 + `"},
				"darwin-arm64":{"filename":"kimi-darwin-arm64","checksum":"` + hash64 + `"},
				"win32-x64":{"filename":"kimi-win32-x64.exe","checksum":"` + hash64 + `"},
				"win32-arm64":{"filename":"kimi-win32-arm64.exe","checksum":"` + hash64 + `"}
			}}`))
		case "/muse-code/channels/muse-stable":
			w.Write([]byte(`{"channel":"muse-stable","version":"2.0.0","manifest_url":"https://api.meta.ai/muse-code/releases/2.0.0/manifest.json","urgency":"none","notification_text":""}`))
		case "/muse-code/releases/2.0.0/manifest.json":
			w.Write([]byte(`{"version":"2.0.0","checksum_algorithm":"sha256","artifacts":{
				"x86_linux":{"url":"https://api.meta.ai/muse-linux-x64","checksum":"` + hash64 + `","size":555},
				"aarch64_linux":{"url":"https://api.meta.ai/muse-linux-arm64","checksum":"` + hash64 + `","size":556},
				"x86_macos":{"url":"https://api.meta.ai/muse-darwin-x64","checksum":"` + hash64 + `","size":557},
				"aarch64_macos":{"url":"https://api.meta.ai/muse-darwin-arm64","checksum":"` + hash64 + `","size":558},
				"x86_windows":{"url":"https://api.meta.ai/muse-windows-x64.exe","checksum":"` + hash64 + `","size":559},
				"aarch64_windows":{"url":"https://api.meta.ai/muse-windows-arm64.exe","checksum":"` + hash64 + `","size":560}
			}}`))
		default:
			http.NotFound(w, r)
		}
	})

	remaining := []string{"gemini", "dsh", "miniplayer", "lmctl", "copilot", "opencode", "qwen", "lmplayer", "kimifix", "guiauto", "kimi", "muse", "claudemock"}
	for _, spec := range []string{"linux-amd64", "linux-amd64-musl", "linux-arm64", "darwin-amd64", "darwin-arm64", "windows-amd64", "windows-arm64"} {
		t.Run(spec, func(t *testing.T) {
			osName, cpu, libc, err := ParseSystem(spec)
			if err != nil {
				t.Fatal(err)
			}
			plans, err := Plan(context.Background(), Options{
				OS:         osName,
				CPU:        cpu,
				Libc:       libc,
				HTTPClient: client,
				Filter:     remaining,
			})
			if err != nil {
				t.Fatal(err)
			}
			byName := map[string]ProgramPlan{}
			for _, p := range plans {
				byName[p.Program] = p
			}
			if len(byName) != len(remaining) {
				t.Fatalf("expected %d programs, got %d", len(remaining), len(byName))
			}

			// Verify every single rule matches expected status & platform rules.
			for _, name := range []string{"gemini", "dsh", "miniplayer", "lmctl", "copilot", "opencode", "qwen", "lmplayer", "muse"} {
				if byName[name].Status != "ok" {
					t.Errorf("%s failed on %s: %+v", name, spec, byName[name])
				}
			}
			if byName["claudemock"].Status != "unavailable" {
				t.Errorf("claudemock should be unavailable: %+v", byName["claudemock"])
			}
			if osName == "windows" {
				if byName["kimifix"].Status != "unavailable" {
					t.Errorf("kimifix should be unavailable on windows: %+v", byName["kimifix"])
				}
				if byName["guiauto"].Status != "ok" {
					t.Errorf("guiauto should be ok on windows: %+v", byName["guiauto"])
				}
			} else {
				if byName["kimifix"].Status != "ok" {
					t.Errorf("kimifix should be ok on %s: %+v", spec, byName["kimifix"])
				}
				if byName["guiauto"].Status != "unavailable" {
					t.Errorf("guiauto should be unavailable on %s: %+v", spec, byName["guiauto"])
				}
			}
			if osName == "linux" && libc == "musl" {
				if byName["kimi"].Status != "unavailable" {
					t.Errorf("kimi should be unavailable on linux-musl: %+v", byName["kimi"])
				}
			} else if byName["kimi"].Status != "ok" {
				t.Errorf("kimi should be ok on %s: %+v", spec, byName["kimi"])
			}

			// Verify qwen uses exec wrapper on POSIX and qwen.cmd on Windows.
			ql := stepArgs(byName["qwen"], "link")
			wantMode := "exec"
			wantTarget := "qwen"
			if osName == "windows" {
				wantMode = ""
				wantTarget = "qwen.cmd"
			}
			if len(ql) != 1 || ql[0][1] != wantTarget || ql[0][2] != wantMode {
				t.Errorf("qwen link mismatch on %s: %+v", spec, ql)
			}
			// Verify lmctl uses GitHub release latest.json -> fetch + npm("").
			lf := stepArgs(byName["lmctl"], "fetch")
			ln := stepArgs(byName["lmctl"], "npm")
			if len(lf) != 1 || lf[0][2] != "1234" || len(ln) != 1 || ln[0][0] != "" {
				t.Errorf("lmctl steps mismatch on %s: fetch=%+v npm=%+v", spec, lf, ln)
			}
			// Verify miniplayer uses git+https spec.
			if mn := stepArgs(byName["miniplayer"], "npm"); len(mn) != 1 || mn[0][0] != "git+https://github.com/lmctl-ai/miniplayer.git" {
				t.Errorf("miniplayer npm mismatch: %+v", mn)
			}
		})
	}
}
