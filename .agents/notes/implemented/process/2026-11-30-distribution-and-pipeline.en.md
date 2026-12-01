# Agent Note: Distribution size and pipelines: compressing the source snapshot, pruning the login-trace sources, hardening release and protocol CI

Status: implemented

## Problem

**The binary carried bytes nobody read.** Vite copies `public/` verbatim, so the login animation's original trace (6.5 MiB) and its manifest were embedded in every binary although the page only requests the generated `login-trace/*.json` chunks. The source snapshot behind `elysia code` (about 17 MB) was embedded uncompressed. The web entry preloaded 435 kB of charting code on every page, the login page included, to obtain the `clsx` that Rollup had folded into the `charts` chunk — the opposite of what the comments in `vite.config.ts` and `App.tsx` say.

**The release pipeline was neither reproducible nor free of repeated work.** `release.yml` ran `npm install` three times (no lockfile; the `Dockerfile` even passed `--package-lock=false`), the macOS job rebuilt all six targets and the web UI a second time, the Docker build never received `APP_VERSION` so `/health` always reported `dev`, and no job had a timeout.

**Protocol CI ran superseded commits to the end.** `push` (all branches) and `pull_request` both trigger the workflow with no concurrency group, so one commit runs the near-hour suite twice and a run superseded by a newer push is never cancelled. ESLint never ran in CI although the local gate is zero warnings.

**The performance runner kept a micro-benchmark step** that selected deleted benchmarks and was already refused for production runs.

## Decision

- **`prune-delivery.mjs`** deletes the two source files from `dist/assets/` at the end of the production web build. It lives in the web build rather than in the standalone build because the Docker image copies the web output directly; both paths are covered this way.
- **The source snapshot is gzipped per file**: `copySnapshotPlan` writes `<repository path>.gz` for every source; the `elysia code` listing strips the suffix and reads go through `readSnapshotFile`, which decompresses. The placeholder README is still read as plain text. No archive format and no new dependency.
- **`clsx` is listed in the `vendor` chunk explicitly**, so `charts` is referenced only by the three pages that draw charts.
- **Release**: both build jobs and the `Dockerfile` use `npm ci` (with the npm cache); `build-standalone.mjs` accepts `ELYSIA_BUILD_TARGETS`, the Linux job builds only the four Windows/Linux targets it ships, the macOS job only the two darwin targets its app bundle needs, and an unknown target name fails the build; the Docker build receives `APP_VERSION` and uses the GHA layer cache; the four jobs get timeouts; runs for the same ref queue instead of cancelling each other.
- **Protocol CI**: runs are grouped by branch or pull-request head with superseded runs cancelled, and ESLint runs next to the type check. The runner loses its `micro` mode and keeps `measure`, `profile` and the default `all` (both plus one cancellation diagnostic).

## Measurements

The branch's windows/amd64 standalone binary: 81.9 MB → 68.8 MB. The source snapshot goes from 17 MB to 3.8 MB and the embedded web output from 25 MB to 18 MB. The `modulepreload` tags in `dist/index.html` go from `vendor` + `charts` to `vendor` alone; the chunks referencing `charts` are only `overview`, `usage-stats` and the Agent page. Embedded resources are never touched after mapping, so none of this changes resident memory (see the idle-memory paragraph of [the startup GC budget note](../performance/2026-11-30-startup-gc-budget-and-conversion-memo.en.md)).

## Testing

`TestReadSnapshotFileGunzips` covers decompression, the plain-text fallback and a missing file over `fstest.MapFS`; `source-snapshot.test.mjs` asserts that the copied files carry `.gz` and decompress byte for byte. A single-target build verified `code ls` (612 files, no `.gz` suffix leaking) and `code read` (correct decompression) against the real release snapshot. The release workflow changes can only be exercised by the next tag.

## Alternatives considered

**One zip or tar archive for the snapshot.** Rejected: the standard library has no tar reader and a zip wants a directory built at start; per-file gzip needs only `compress/gzip` and listing stays a walk of the embedded directory.

**Move the login-trace sources out of `public/`.** Rejected: the dev server, `prepare-delivery.mjs` and the Playwright spec read them where they are; pruning the output is the smaller change.

**Move `git diff --check` to right after checkout.** Rejected: on a clean checkout it compares the tree with itself and does nothing; after the generator steps it still has a purpose.

**Cancel superseded release runs too.** Rejected: a release cancelled halfway leaves incomplete artifacts; queuing is safer.

## Consequences

Every binary is 13 MB smaller, and each `elysia code` read adds one decompression (microseconds for source files). File names inside `_snapshot` end in `.gz`; anything that reads the embedded directory directly needs to know. Each binary is built once per release and the image's `/health` reports the real tag; the price is that the release pipeline cannot be confirmed end to end before the next release. A superseded protocol CI run is cancelled midway and its evidence artifacts are lost with it — use a manual dispatch when the evidence of an older run is needed.
