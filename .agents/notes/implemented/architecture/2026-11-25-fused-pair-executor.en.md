# Agent Note: Fusing protocol pairs at compile time

Status: implemented

## Problem

Protocol conversion was not hardcoded: `spec.json` + `mapping.json` declared how each external protocol related to Core2, and `backend/protocol/` compiled that declaration into expression trees, output plans, meters and validators — then interpreted it once per request. The four builtin mappings totalled 81 operators and 35,195 nodes, and cost about 44.5 MiB resident once compiled.

Measured with Instruments Time Profiler on deploy and dev.173 (2026-11-26), conversion, the allocation it did and the GC that allocation caused took **79–95% of gateway CPU in all eight scenarios**. Scheduler wakeups, socket writes and network polling together took 1–8%. Within conversion the cost was repetition:

- a `ctx.Err()` check on every interpreter step (`backend/protocol/evaluation.go`, deleted with the interpreter): 7–15% of CPU everywhere except `image2`;
- validation re-checking output that was just built: 12–47% of CPU, highest on streams, where each encoded frame was decoded again by `WireStreamValidation`;
- the same input bytes scanned by the member reader, the meter and the validator in turn: in `image2`, sonic `skip_one` was 27% and `typedMeter.scanRaw` about 22%;
- native preservation encoding a second time: 14–23% on the non-stream scenarios except `chat-anthropic` (1.5%);
- allocation 30.6× the body bytes on `history256k` and 124× on `stream256-cross`.

Two earlier rounds (incremental tuning, then an arena/epoch/COW semantic document) reached only 1.01×–1.22× and 0.86×–1.11× of dev.173 respectively. The conclusion: on a pipeline dominated by interpreted execution and repeated traversal, making the generic tree cheaper to copy and compare does not remove the copies and comparisons.

## Decision

Protocol conversion is compiled, not interpreted. The DSL stays authoritative: authors still write one Spec and one Mapping per protocol, and `spec.json` + `mapping.json` remain the only sources of a protocol.

- **A VM executes compiled per-direction programs.** Each mapping direction (`decode_*` / `encode_*`) still compiles into a direction program; `backend/protocol/vm` holds the instruction set and `backend/protocol/vm_runtime.go` executes it. These are interpreted fixed-width instructions, not JIT-generated machine code.
- **Core2 exists only as the compile-time canonical form.** Expression trees type-check the source and prove region ownership; neither they nor a Core2 document are evaluated or built on the request path. For a stream the gateway binds the event directions of the pinned package pair, and the target Mapping reads the source's regions as slots without an intermediate Core2 `EventFrame`.
- **Native codecs take the fast path.** The four shipped packages have hash-pinned AOT Go codecs, `backend/protocol/builtin/codec_<id>_generated.go`, which `backend/internal/protocolgen` generates from the two sources through `backend/protocol/codegen`; at compile time the package hash selects one. Every other DSL 3 package gets a runtime flat codec instead (`backend/protocol/native_specialize.go`). Whatever path no codec takes runs the compiled direction's VM instructions: the VM is the fallback.
- **Generation is a development-time step only.** `go generate` from `backend/protocol/builtin` writes the codecs. Running or activating a package needs no Go toolchain.
- **DSL 3 is totally fusable.** Packages declare `schemaVersion: 5`, `mapping.dslVersion: 3` and `mapping.coreVersion: 2`; whole-document `visit` and `reject` give way to region-declared forms, and an unproven region fails at its authored path. The old interpreter is deleted and the new engine never executes DSL 2: a legacy package is transformed and verified as DSL 3 before it can run (import, startup and rollback migration are specified in `docs/protocol-dsl3.md`).

## Evidence

**Attribution.** The earlier claim that small requests were dominated by scheduler wakeups (60%) and streams by socket writes (80%) came from Go's CPU profiler, which on the Apple measurement device assigns most samples to whichever thread is in a system call. A control program with a known split (writes about 2% of CPU) came back from pprof as 85% writes. Instruments Time Profiler recovered the control's true split and agreed with `getrusage` to within 94.6–100.9% on every gateway capture. With it, `chat-short` wakeups are 1.0% (pprof said 63.2%) and `stream256-cross` writes 1.6% (pprof said 76.6%). Evidence: `.tmp-dev/perf-attribution-2026-11-26.md`.

**Gateway levers, measured directly.** Each was a temporary patch with five interleaved `getrusage` A/B pairs, after a trace confirmed the targeted goroutines were gone: request context instead of `http.Client.Timeout`, `WithoutCancel` for SQLite usage writes, a synchronous Otter executor, shorter usage linger, skipping usage persistence entirely, and flushing before the next upstream read. Every paired range crossed zero; all combined gave at best 1.07×. Flush coalescing did not even reduce `writev` calls (261 per request either way), because the upstream flushes every frame.

**External research** (source of eight gateways, their issues and PRs, published data on JSON transcoding and compiled execution):

- **No gateway compiles a complete user-authored protocol description into a specialized executor at startup.** Portkey comes closest but walks a TypeScript table per request; Bifrost is a typed hub with guarded native fast paths; Helicone's Rust gateway is a registry of precompiled functions. Elysia's design had no precedent to copy, and no external data underwrote 4×.
- The mechanism that works is **less materialization and fewer repeated observations**, not different dispatch: simdjson's full transform is only 1.4× over its DOM, Perry's "specialized" parser is 4× slower than a generic tape because it still materializes at its boundary, LiteLLM saved 0.8–1.0 ms/request by removing one duplicate serialization, and Bifrost's specialized SSE decoder's leaf-level win was diluted at handler scope.
- **The investigation disagreed with this design**: it recommended keeping Core2 as the runtime ABI and not fusing, because moving target-first fields forward requires O(input) buffering and because no precedent shows N×(N−1) fused programs are maintainable.

The decision rested on three specific properties of this repository, against that recommendation: output key order was already a compile-time canonical order with no runtime reordering; `Value` was `{raw string}` with numbers keeping their lexeme, so unmodified values were range copies; and the input was a complete request body rather than a true one-way stream, so one forward pass could read from anywhere. None of the three is externally validated; the Measurements section records what the shipped engine achieved.

## Measurements

Recorded 2026-11-29 on Windows 11 (Core Ultra 7 270K Plus, Go 1.27.2, `GOMAXPROCS=2`) over a frozen eight-scene fixture. The baseline is the pre-merge deploy; memory is also given against v1.7.0.

| Metric | Pre-merge deploy | Shipped engine |
| --- | ---: | ---: |
| Throughput, per scene | 1× | 1.8–4.1× |
| CPU per request | baseline | −57…−83% |
| Peak working set | 247–287 MiB | 126–146 MiB |
| Startup ready | 1.58 s | 2.63 s |

Against the proposal's acceptance criteria, and on this baseline rather than dev.173: throughput reaches 4× in some scenes only; the peak working set is about half the pre-merge figure but 1.4–2.0× v1.7.0's; and byte-identical output against a frozen corpus was never established, because the interpreter was deleted without a parity oracle. Startup takes about a second longer.

## Alternatives considered

**Keep the DSL authoritative but hand-write Go converters per pair.** Rejected: it requires a Go toolchain at activation, breaks runtime compilation of custom packages, and splits the source of truth in two — hand-written converters and the DSL would diverge silently. The AOT codecs that did ship are derived from the two sources by `protocolgen`, so there is no second source of truth, and they are generated at development time only.

**Gateway-side work first (the previous plan).** Rejected: measured and dropped; see Evidence.

**Replace only the executor and keep a runtime Core2 document (the investigation's recommendation).** Rejected: lowest risk, but it leaves the most expensive work — materialization, the second encode and validating output after it is built — on the path. Those repetitions, not dispatch, are where the measured CPU was.

**A byte-level transcoder that builds no semantic document.** Rejected as a separate layer: it was worth attempting only once the semantic document itself was the remaining cost, and the shipped programs no longer build that document per request.

**Keep the interpreter permanently as a differential oracle.** Rejected: it would keep two artifact sets resident and make two engines a permanent tax on DSL evolution. A frozen corpus was to replace it; that scaffolding was later removed, so no parity oracle exists ([DSL 3 follow-up scope](../process/2026-11-30-dsl3-followup-scope.en.md)).

**Retain a materializing slow path for constructs that cannot fuse.** Rejected: that means two runtime engines, and custom-package incompatibility would never surface at import. DSL 3 requires total fusability instead, and an unproven package fails at its authored path without a legacy execution fallback.

## Consequences

Gateway CPU is no longer dominated by conversion: the eight-scene fixture runs at 1.8–4.1× the pre-merge throughput for 57–83% less CPU per request and about half the peak working set. The interpreter went with most of the protocol and server tests and with every benchmark the 2026-11-16 notes cite; they are deliberately not restored ([DSL 3 follow-up scope](../process/2026-11-30-dsl3-followup-scope.en.md)), so nothing automatically proves that the new engine agrees with the old one. Startup is slower. A custom protocol written for DSL 2 must migrate or be rewritten by hand.

The rewrite did bring behaviour changes and regressions, found by targeted checks rather than by an oracle. A single-candidate conversion adopted the client's request object, so the response `model`, the usage structure diagnostic and the continuation parent digest described the upstream request ([Single-candidate gateway request aliasing](../bug-fix/2026-11-30-owned-request-snapshot.en.md)). The malformed-JSON error text changed (`invalid_input at /: invalid JSON value`). With a Gemini backend the Agent's default session settings are rejected with `invalid thinking level`. Without a differential oracle, divergences in key order, number formatting, escaping or diagnostic precedence cannot be excluded; the exact assertions listed in [DSL 3 follow-up scope](../process/2026-11-30-dsl3-followup-scope.en.md) are what stands in for one.

Whole-document `visit` / `reject` stopped being an obstacle: a region declaration is now a condition of compiling. This note records no observation on the growth of nested `phi` nodes. The attribution evidence comes from a macOS host where Go's CPU profiler misassigns most samples; the 2026-11-29 figures come from a Windows host and are process-level (throughput, CPU per request, working set), not profiler shares. Shares must come from Instruments Time Profiler and gains from `getrusage` A/B, or the next round will repeat the earlier mistake.

## Deferred

There is no byte-for-byte parity oracle and no differential fuzzing against the old engine, and the `coreplan` and `semanticmeter` generators cannot reproduce their outputs. [DSL 3 follow-up scope](../process/2026-11-30-dsl3-followup-scope.en.md) records why these stay open.
