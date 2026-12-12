# AGENTS.md — lminstall

lminstall is a single static Go application that installs, verifies, upgrades and uninstalls coding-provider CLIs (claude, codex, gemini, copilot, opencode, kimi, qwen, pi, dsh, lmctl, miniplayer, ...) through their official distribution channels. It never shells out to npm, git, curl, tar or vendor scripts; downloads, checksum checks, extraction and the npm client are all Go.

## Start here

Read `durable-memory/index.md` first, then only the chapters relevant to your task. The README holds the full behavior contract.

## Relationships

```repo-map
repo: lmctl-ai/lminstall
depends_on: lmctl-ai/miniplayer, lmctl-ai/lmplayer, lmctl-ai/kimi-code, url:github.com/lmctl-ai/tuiauto-dist/releases, lmctl-ai/guiauto-dist, npm:@lmctl-ai/lmctl # Installs these distributions, including the lmctl CLI from npm.
publishes_to: npm:@lmctl-ai/lminstall, url:github.com/lmctl-ai/lminstall/releases # Publishes release binaries and the npm launcher.
dependents: lmctl-ai/provider-mock-e2e, lmctlhq/claude-ollama-live-runner, lmctlhq/lmctl-mono
```

## Build and test

```sh
CGO_ENABLED=0 go build -trimpath -o lminstall ./cmd/lminstall
go test ./...
./lminstall list
```

## Rules

- Never start an external installer process; only the installed provider's own `--version` may run.
- All network requests are HTTPS through every redirect; checksums are never skipped.
- The provider manifest is `internal/install/providers.json`; keep README tables in step with it.
- No secrets, tokens or transcripts in the repository; do not change `.github/` workflows unless the task is about them. Pushes to `main` that touch non-Markdown files trigger the release workflow.
- Update the relevant `durable-memory/` chapter when behavior or status changes.
