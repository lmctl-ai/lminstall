# Status and next

## Status

Active. The provider inventory follows lmctl's native adapter registry and is listed in `internal/install/providers.json`. Releases are versioned `0.1.<run_number>` and published to GitHub and npm on every non-docs push to `main`.

## Next

- Keep provider recipes in step with vendor channel changes; the live Actions matrix is the source of truth for per-platform availability.
- Adding a brand-new npm package name needs a one-time manual first publish (see `docs/releasing.md`).
