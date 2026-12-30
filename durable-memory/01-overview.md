# Overview

lminstall installs, verifies, upgrades and uninstalls coding-provider CLIs from their official channels using only Go code. It never starts npm, git, curl, tar, unzip, PowerShell, bash, uv or a vendor installer script.

## Layout

- `cmd/lminstall`: the CLI (`list`, `install`, `status`, `upgrade`, `uninstall`). `cmd/lminstall-live-e2e`: live end-to-end driver.
- `internal/install`: provider recipes, archive handling, the Go npm client, launchers; manifest in `providers.json`.
- `internal/launch`: launching installed providers.
- `configure/`, `env/`: GitHub Actions composite actions. `action.yml`: the root action. `examples/`: consumer examples.
- `docs/releasing.md`: release and npm publishing flow.

## Design constraints

- Each provider has its own owned prefix; unowned directories are refused and concurrent operations on one provider fail busy.
- Install is idempotent only after the managed binary passes `--version`.
- For `lmctl` (`channel: "npm"` with `repository: "lmctl-ai/lmctl"`), the Go npm client checks `latest.json` on GitHub releases first (8 s timeout, 8 KiB cap, unknown fields ignored, `.tgz` capped at 128 MiB with exact size + SHA-256 verification), installs its dependencies from npm, and falls back to the npm registry only when GitHub is unreachable or missing the manifest (never on checksum, size, or validation failure).
- On Windows, release/hermes/claude launchers and npm-channel bin links each publish both `.cmd` and extension-less POSIX `sh` shims (for Git Bash) and validate them in `Status()` (including verifying that npm shim targets exist on disk).
- All requests use HTTPS through every redirect; missing or wrong checksums fail before execution.
- Child output goes to stderr; JSON stays on stdout. Exit codes: 1 operation failure, 2 invalid CLI or data, 3 declared unavailable distribution.
