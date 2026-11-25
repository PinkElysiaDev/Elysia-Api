# Agent Note: Fusing protocol pairs at compile time

Status: proposed

## Problem

Protocol conversion is not hardcoded: `spec.json` + `mapping.json` declare how each external
protocol relates to Core2, and `backend/protocol/` compiles that declaration into expression trees,
output plans, meters and validators — then interprets it once per request. The four builtin
mappings total 81 operators and 35,195 nodes, and cost about 44.5 MiB resident once compiled.

Measured with Instruments Time Profiler on deploy and dev.173 (2026-11-26), conversion, the
allocation it does and the GC that allocation causes take **79–95% of gateway CPU in all eight
scenarios**. Scheduler wakeups, socket writes and network polling together take 1–8%. Within
conversion the cost is repetition:

- a `ctx.Err()` check on every interpreter step (`backend/protocol/evaluation.go:64`): 7–15% of CPU
  everywhere except `image2`;
- validation re-checking output that was just built: 12–47% of CPU, highest on streams, where each
  encoded frame is decoded again by `WireStreamValidation`;
- the same input bytes scanned by the member reader, the meter and the validator in turn: in
  `image2`, sonic `skip_one` is 27% and `typedMeter.scanRaw` about 22%;
- native preservation encoding a second time: 14–23% on the non-stream scenarios except
  `chat-anthropic` (1.5%);
- allocation 30.6× the body bytes on `history256k` and 124× on `stream256-cross`.

Two earlier rounds (incremental tuning, then an arena/epoch/COW semantic document) reached only
1.01×–1.22× and 0.86×–1.11× of dev.173 respectively. The conclusion: on a pipeline dominated by
interpreted execution and repeated traversal, making the generic tree cheaper to copy and compare
does not remove the copies and comparisons.

## Proposal

Replace "interpret two trees" with "compile a pair of programs":

1. Each mapping direction (`decode_*` / `encode_*`) still compiles into a direction program.
2. For a source/target protocol pair, fuse `decode_A` and `encode_B` **at compile time**: build a
   producer map, substitute, eliminate dead code, collapse branches, eliminate common
   subexpressions. Core2 exists only at compile time; no Core2 document is built per request.
3. Lower the fused result into fixed-width instructions, a constant pool and a fixed-length slot
   table, executed by a single executor. Slots hold input byte ranges without copying; output key
   order is fixed at compile time and numbers keep their original lexeme, so most output is
   `COPY_SPAN`.
4. Fold metering and structural validation into the same forward pass; checks that cannot be
   lowered run through `RUN_RESIDUAL`.
5. Compile a pair **lazily** on first use, caching under the immutable registry revision, and warm
   the pairs the routing configuration uses asynchronously after startup.

Constraints: the DSL stays authoritative (authors write N mappings, not N² converters), no Go
toolchain is required at runtime, and output is byte-identical to the current interpreter. That
requires DSL 3 to be **totally fusable** — whole-document `visit` and whole-document `reject` must
become region-declared forms, and packages that fail are rejected at import rather than degraded
silently.

With the interpreter deleted, a golden corpus generated from the current interpreter is the only
oracle, so it must be generated and frozen before the rewrite begins.

No gateway-side work is included: the per-request goroutine, usage-persistence and flush-coalescing
changes were each measured and none moved CPU per request outside noise.

## Evidence

**Attribution.** The earlier claim that small requests were dominated by scheduler wakeups (60%) and
streams by socket writes (80%) came from Go's CPU profiler, which on this Apple device assigns most
samples to whichever thread is in a system call. A control program with a known split (writes about
2% of CPU) came back from pprof as 85% writes. Instruments Time Profiler recovered the control's true
split and agreed with `getrusage` to within 94.6–100.9% on every gateway capture. With it,
`chat-short` wakeups are 1.0% (pprof said 63.2%) and `stream256-cross` writes 1.6% (pprof said
76.6%). Evidence: `.tmp-dev/perf-attribution-2026-11-26.md`.

**Gateway levers, measured directly.** Each was a temporary patch with five interleaved `getrusage`
A/B pairs, after a trace confirmed the targeted goroutines were gone: request context instead of
`http.Client.Timeout`, `WithoutCancel` for SQLite usage writes, a synchronous Otter executor, shorter
usage linger, skipping usage persistence entirely, and flushing before the next upstream read. Every
paired range crossed zero; all combined gave at best 1.07×. Flush coalescing did not even reduce
`writev` calls (261 per request either way), because the upstream flushes every frame.

**External research** (source of eight gateways, their issues and PRs, published data on JSON
transcoding and compiled execution):

- **No gateway compiles a complete user-authored protocol description into a specialized executor
  at startup.** Portkey comes closest but walks a TypeScript table per request; Bifrost is a typed
  hub with guarded native fast paths; Helicone's Rust gateway is a registry of precompiled
  functions. Elysia's design has no precedent to copy, and no external data underwrites 4×.
- The mechanism that works is **less materialization and fewer repeated observations**, not
  different dispatch: simdjson's full transform is only 1.4× over its DOM, Perry's "specialized"
  parser is 4× slower than a generic tape because it still materializes at its boundary, LiteLLM
  saved 0.8–1.0 ms/request by removing one duplicate serialization, and Bifrost's specialized SSE
  decoder's leaf-level win was diluted at handler scope.
- **The investigation disagrees with this proposal**: it recommends keeping Core2 as the runtime
  ABI and not fusing, because moving target-first fields forward requires O(input) buffering and
  because no precedent shows N×(N−1) fused programs are maintainable.

This proposal argues those conditions do not hold here, on three specific properties of this
repository: output key order is already a compile-time canonical order with no runtime reordering;
`Value` is `{raw string}` with numbers keeping their lexeme, so unmodified values are range copies;
and the input is a complete request body rather than a true one-way stream, so one forward pass can
read from anywhere. None of the three is externally validated; only a prototype can confirm them.

## Alternatives considered

**Keep the DSL authoritative but hand-write Go converters per pair.** Highest ceiling, but it
requires a Go toolchain at activation, breaks runtime compilation of custom packages, and splits the
source of truth in two — hand-written converters and the DSL would diverge silently.

**Gateway-side work first (the previous plan).** Measured and dropped; see Evidence.

**Replace only the executor and keep a runtime Core2 document (the investigation's
recommendation).** Lowest risk, but leaves the most expensive work — materialization, the second
encode and validating output after it is built — on the path. Those repetitions, not dispatch, are
where the measured CPU is.

**A byte-level transcoder that builds no semantic document.** The investigation says to attempt
this only once a prototype shows the semantic document itself is the remaining cost; the slot table
here already reduces the document to a fixed-length array, so a separate transcoder layer is no
longer needed.

**Keep the interpreter permanently as a differential oracle.** It would keep two artifact sets
resident and make two engines a permanent tax on DSL evolution. Replaced by a frozen corpus.

**Retain a materializing slow path for constructs that cannot fuse.** That means two runtime
engines, and custom-package incompatibility would never surface at import. Replaced by total
fusability in DSL 3 plus rejection at import.

## Acceptance criteria

- Output byte-identical to the frozen corpus, with identical diagnostic codes and order and
  identical resource counts.
- Against dev.173, per scenario: ≥ 4× throughput or ≥ 2× peak memory. All eight scenarios have an
  arithmetic ceiling above 4×; the required pipeline speedups are in the design doc §7.1.
- First step: amortize the per-step `ctx.Err()` check in the current interpreter and A/B it. A gain
  far from its profiled 7–15% means the attribution is wrong; stop and re-examine.
- Prototype gate: stop and report if, with the request direction fused, `history256k` gateway CPU per
  request (unprofiled `getrusage`, ≥5 interleaved pairs) is not at most 1/3.5 of deploy's.
- After the interpreter is deleted, paths the corpus does not cover are recorded explicitly as
  uncovered.

## Risks

- Key order, number formatting, escaping, diagnostic precedence, limits and post-edit intent — any
  one of them changing is a silent regression.
- Whole-document `visit` / `reject` are the biggest obstacle to fusion, and how many need rewriting
  across the four builtin packages has not been surveyed.
- Several conditional writes to the same Core2 path produce nested `phi` nodes and can grow the
  fused program exponentially.
- Lazy compilation pushes cost onto the first request, creating tail latency.
- `chat-short` needs a 9.7× pipeline speedup to reach 4× (twice what most scenarios need; 6.3×
  even with free conversion) and may miss it.
- Go's CPU profiler misattributes on the measurement host; shares must come from Instruments Time
  Profiler and gains from `getrusage` A/B, or the next round will repeat this one's mistake.
