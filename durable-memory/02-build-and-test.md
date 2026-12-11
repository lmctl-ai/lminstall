# Build and test

```sh
CGO_ENABLED=0 go build -trimpath -o lminstall ./cmd/lminstall
go test ./...
```

Go version is pinned by `go.mod`. No API keys are needed to install or verify versions.

## CI and release

- `ci.yml` runs provider installs on linux amd64/arm64, macOS amd64/arm64 and Windows, with no npm, git or uv on PATH.
- `release.yml` runs on pushes to `main` that touch non-Markdown files: tests, mock tests, then builds and publishes the GitHub release and starts `npm-publish.yml` (npm trusted publishing, no token). Markdown-only pushes do not release.
- Re-run a failed publish with `gh workflow run npm-publish.yml -f tag=vX.Y.Z`. See `docs/releasing.md`.
