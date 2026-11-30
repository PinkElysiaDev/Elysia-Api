# Protocol Conversion Engine Rewrite: A Compile-Time Fused Pair Executor

Status: implemented; merged in `b5ff1778` (PR #101). Written 2026-11-25; evidence corrected 2026-11-26. The "present state", measurements and source locations in section 1 describe the dev.173 interpreter before the rewrite; see [protocol-dsl3.en.md](../protocol-dsl3.en.md) for the current implementation.

This document supersedes the three earlier incremental rewrite plans as the direction for protocol-conversion performance work.

**Verification boundary:** sections 2, 6 and 7 make byte-level comparison against a frozen golden corpus the acceptance basis, and that comparison was never carried out. The old interpreter is deleted; the rewritten engine was never compared with it byte for byte, there is no differential fuzzing, and the frozen-corpus scaffolding has been removed.

The external evidence comes from a read-only investigation on 2026-11-25 (source of eight
gateways, their issues and PRs, and published data on JSON transcoding and compiled execution),
recorded in `.tmp-dev/conversion-research-2026-11-25.md`. This document cites only the entries
that carry a design decision.

---

## 1. The Problem

### 1.1 Present state

Conversion is not hardcoded. Each of the four protocol packages under
`backend/protocol/builtin/packages/` has a `spec.json` (180–470 KB) and a `mapping.json`
(1.2–1.6 MB, about 500 KB minified, roughly half of which is the named `expressions` library).
`backend/protocol/` compiles them into expression trees, output plans, resource meters and output
validators — and then **interprets all of it once per request**.

The conversion path is external A → A Mapping → Core2 → B Mapping → external B.

Across the four builtin mappings that is **81 distinct operators and 35,195 nodes**. The frequent
operators are `read` (7,275), `literal` (6,154), `ref` (4,087), `if` (2,860), `equal` (2,150),
`exists` (1,595), `object` (1,479), `let` (1,322). In other words, the overwhelming majority of
nodes are value fetches, constants and conditionals, not semantically complex transformation.

### 1.2 Cost (deploy `0ed2abca` and dev.173, Apple device, macOS 27.3, Go 1.27.3, `GOMAXPROCS=2`)

Measured on 2026-11-26 with Instruments Time Profiler, three captures per scenario per revision,
each one reconciled against `getrusage` over the same window (94.6–100.9%). Flat shares of gateway
CPU, deploy; dev.173 is within a few points on every row.

| Scenario | Conversion | Allocation | GC | Network, scheduler, upstream client | Usage / SQLite | Other |
|---|---:|---:|---:|---:|---:|---:|
| `chat-short` | 67.1% | 7.1% | 10.6% | 6.6% | 2.4% | 6.2% |
| `chat-anthropic` | 59.1% | 8.0% | 11.8% | 8.3% | 3.6% | 9.2% |
| `burst4` | 68.4% | 11.0% | 9.8% | 2.8% | 2.7% | 5.4% |
| `tools32` | 75.6% | 6.7% | 12.4% | 1.9% | 0.7% | 2.7% |
| `history256k` | 64.2% | 6.6% | 23.1% | 1.2% | 0.4% | 4.5% |
| `image2` | 73.9% | 1.0% | 17.1% | 1.0% | 0.1% | 6.8% |
| `stream256` | 75.0% | 6.9% | 10.8% | 5.2% | 0.2% | 1.9% |
| `stream256-cross` | 78.8% | 6.0% | 9.4% | 3.8% | 0.1% | 1.8% |

"Other" includes ingress JSON parsing (up to 3.0% in `image2`) and 0.4–5.8% of unsymbolized samples.

Within conversion, the three largest parts (share of all CPU):

| Scenario | Validation and resource checks | Output-plan interpretation | Native preservation |
|---|---:|---:|---:|
| `chat-short` | 12.2% | 24.9% | 21.8% |
| `tools32` | 23.6% | 19.7% | 20.6% |
| `history256k` | 24.2% | 18.8% | 14.1% |
| `image2` | 37.6% | 16.8% | 14.4% |
| `stream256-cross` | 43.9% | 27.7% | 0.0% |

Three specific costs stand out:

- **Per-step cancellation checks.** `evaluation.advance` calls
  `ctx.Err()` on every interpreter step; together with the same check in
  `wireSchemaPlan.accepts` that is 7–15% of CPU in every scenario except `image2` (0.4%).
- **Rescanning the same bytes.** In `image2`, sonic's `skip_one` is 27% of CPU, because each member
  lookup re-parses the object around a 2 MiB string; `typedMeter.scanRaw` adds
  about 22% scanning the same string again.
- **Allocation.** Allocation is 30.6× the body bytes for `history256k` and 124× for `stream256-cross`
  (12.4 MB per request, about 48 KiB per 256-byte frame). The largest allocation sites are
  `stringslite.Clone`, `objectFieldBuilder.finish`, `jsonOutputParts.add`, `JSONObject`,
  `validateWireAssertions` and sonic `newLazyObject`.

Live heap after a request settles is 44–53 MiB, of which 44.5 MiB is the compiled protocol packages
themselves.

**These numbers replace the earlier table taken on `fabb0bf8`.** That table and a first re-run on
2026-11-25 both used Go's CPU profiler, which on this Apple device attributes most samples to
whichever thread is in a system call. A control program with a known split (100 µs of user code plus
one loopback write per operation; the write is about 2% of the CPU) came back from pprof as 85% write
and 8% user code; Time Profiler recovered the true split. The headline figures that drove the
earlier conclusions were artifacts:

| Claim from pprof | Time Profiler |
|---|---:|
| `chat-short`: scheduler wakeups 63.2% | 1.0% |
| `chat-short`: network poll 11.0% | 2.0% |
| `stream256-cross`: socket writes 76.6% | 1.6% |
| `history256k`: request handling 51.6% | conversion 64.2% + its GC 23.1% |

The absolute measurements from those rounds (CPU per request, requests per second, allocation,
heap, trace event counts) are unaffected.

Evidence: `.tmp-dev/perf-attribution-2026-11-26.md` (method, calibration, every run);
`.tmp-dev/perf-attribution-2026-11-25.md` (absolute numbers, peak memory).

### 1.3 Conclusion

**There is one cost, not three.** Conversion, the allocation it does and the GC that allocation
causes together take 79–95% of gateway CPU in all eight scenarios. Scheduler wakeups, socket writes
and network polling together take 1–8%.

Within conversion, the cost is repetition rather than any single expensive operation: a
cancellation check on every step, the same input bytes scanned by the reader, the meter and the
validator in turn, every output frame validated again after it is built, and a second encode for
native preservation. The rewrite in §4 removes those repetitions; it is the only lever that can move
any of the eight scenarios by more than a few percent.

---

## 2. Constraints Settled for This Design

The following eight items are inputs, not open questions:

1. **The DSL stays authoritative.** `spec.json` + `mapping.json` remain the single source of truth
   for every protocol, including custom packages users author at runtime. Hand-written per-protocol
   Go converters are not allowed, and a Go toolchain must not be required at activation. The
   property "authors write N mappings, not N² converters" is preserved.
2. **The DSL format may evolve** (DSL 3 / package schema 5). As long as it stays declarative and
   authoritative, constructs may be reshaped to suit the compiler.
3. **The acceptance bar is unchanged**: relative to dev.173, ≥ 4× throughput or ≥ 2× peak memory,
   with conversion output **byte-identical** to the current interpreter.
4. **Compile-time fusion of A→B.** Core2 exists only at compile time; no Core2 document is built
   per request.
5. **Per-pair lazy compilation with caching**, keyed to the immutable registry revision.
6. **DSL 3 must be totally fusable**, with no "materialize Core2" fallback path.
7. **The interpreter is deleted**, and a golden corpus generated from it becomes the only oracle.
8. Gateway-side changes (per-request goroutines, usage persistence, stream flushing) were in scope
   and have been measured; §5 records why none of them is part of the plan.

---

## 3. External Evidence

The investigation covered LiteLLM (Python and the Rust core), new-api, one-api, Bifrost, Portkey,
Cloudflare AI Gateway, Helicone (Worker and Rust), Manifest's llm-gateway, Agentgateway and
TensorZero.

### 3.1 There is no precedent; the gap is real

**Not one of the inspected gateways compiles a complete user-authored protocol description into a
specialized executor at startup.** They are:

- **LiteLLM / new-api / one-api / Manifest / Helicone / Agentgateway / TensorZero**: hand-written
  adapters over a typed hub (OpenAI-shaped objects or their own internal types), one converter per
  leg.
- **Portkey**: the closest declarative implementation — TypeScript tables declare renames,
  defaults, required fields and callbacks, and `transformUsingProviderConfig` **walks the table on
  every request**. It is not compiled at activation.
- **Bifrost**: a typed hub plus carefully guarded native fast paths; the deepest comparison.
- **Helicone Rust**: a `(source_endpoint, target_endpoint)` registry pointing at precompiled Rust
  generic `TypedEndpointConverter` implementations. That is compile-time specialization, but not
  generation from declarative semantics.

The conclusion: Elysia's "declarative, compiled at runtime with no Go toolchain" is a genuine
differentiator with no implementation to copy. That grants design freedom and it also means **no
external evidence can underwrite 4×**.

### 3.2 The mechanism that actually works: less materialization, fewer repeated observations

Evidence that has nothing to do with dispatch:

- **simdjson On-Demand**: a full JSON→MessagePack transform runs at 2.3–2.5 GiB/s (DOM 1.7–1.8),
  while partial extraction runs at 8.0–8.7 GiB/s (DOM 3.1–3.3). **Once every node must be visited,
  indexing's advantage falls from 4.5× to 1.4×.**
- **Perry's typed JSON**: a nominally "specialized" parser was slower than a generic lazy tape
  (589 vs 144 ms parse, 580 vs 72 ms re-serialize) because it still materialized eagerly at its
  boundary.
- **LiteLLM #51440**: eliminating one duplicate log serialization alone saved 0.8–1.0 ms of CPU on
  a ~214 KB request.
- **Bifrost #8137**: a specialized SSE decoder took decoding from 187 µs to 124 µs, but the handler
  only moved from 829 µs to 741 µs — **a large ratio win at the leaf is diluted at handler scope.**
- **Bifrost #7097 / #5657**: selective shallow copies and copy-on-write do beat deep clones; but
  compacting JSON output changes wire bytes, so it cannot be traded for speed.

Together these say: **the gain comes from building fewer trees, scanning fewer bytes and
serializing one fewer time — not from turning the tree into bytecode.** Bytecode itself (Shi et
al., VM Showdown: register VMs average 1.48× over stack VMs, on Java workloads) addresses dispatch,
and dispatch is not the dominant term in the current profile.

### 3.3 Where the evidence disagrees with this document

The investigation recommended "keep Core2 as the runtime ABI; do not fuse", because:

- fusion must prove that target order, tool association, final edits and validation can all be
  resolved without materialization;
- in general, moving a field that appears first in target order past tokens that come later
  requires buffering everything in between — O(input) worst case;
- no external precedent shows that compiling N×(N−1) fused programs is affordable or maintainable.

This document chooses fusion under the constraints in §2, and argues that those objections rest on
conditions that do not hold here. Three specific properties of this repository make the difference
(detailed in §4.4):

1. **Output key order is a compile-time canonical order** (`hasCanonicalKeys` /
   `hasSortedFields`), so nothing is reordered at runtime and the "target-first field" buffering
   problem does not arise.
2. **`Value` is `{raw string}`; numbers retain their original JSON spelling**, and strings are kept
   verbatim unless semantic compaction is required. Most output values are therefore copies of input
   byte ranges, not re-encoded values.
3. **The input is a complete request body**, not a true one-way stream, so a single forward pass may
   read from anywhere.

So fusion here is not "a general streaming compiler for arbitrary DSL"; it is "two known programs
composed over a known key order". That is not isomorphic to the O(input) buffering worst case in
the literature.

This must be stated honestly: **it has not been validated by any external precedent**, and only the
prototype in §7 can confirm it.

---

## 4. Design

### 4.1 Three compilation layers

```
spec.json + mapping.json
        │  ① per-direction compile (semantics unchanged)
        ▼
direction programs (decode_request / encode_request / decode_response /
                    encode_response / decode_event / encode_event)
        │  ② pair fusion (new)
        ▼
fused program (A→B, exists only at compile time)
        │  ③ lower to fixed-width instructions
        ▼
typed plan ([]Instr + constant pool + slot table)
```

Layer ① keeps the existing compiler's work: expression trees, `ref` resolution, scope, permissions,
`Capability` checks, resource limits. It survives, but only to compile — never to execute.

Layer ② is new and is the core of this document.

Layer ③ lowers the fused program into a fixed-width instruction array for a single executor.

### 4.2 Fusion algebra

A direction program P has two static properties: `writes(P)` is the set of Core2 paths it writes and
`reads(P)` is the set it reads. For a pair (A, B):

1. **Build the producer map**: `producer[p] = (expr, guard)` from `decode_A`. Where a path is
   written in several places (conditional branches or overwrites), `producer[p]` is a `phi` node
   whose guard is the condition under which that write is reached.
2. **Substitute**: every `read /p` in `encode_B` is replaced by the expression tree of
   `producer[p]`. When `p ∉ writes(decode_A)` it becomes `Missing`, preserving existing
   `exists`/`present` semantics.
3. **Dead-code elimination**: nodes in `decode_A` that produce paths nobody reads are removed. This
   is the single largest source of work eliminated — a protocol typically decodes far more Core2
   than the other protocol needs.
4. **Branch collapse**: `if exists(/p)` is unwrapped when `producer[p]` is unconditional, and
   replaced by the source predicate when the condition derives from input. `equal`/`type`/`enum`
   tests that A's schema decides statically fold to constants.
5. **Common-subexpression elimination**: a Core2 path read n times is evaluated once into a slot.

Correctness requirement: **for every input, the substituted program must produce the same bytes,
the same diagnostic order and the same resource counts as `encode_B(decode_A(input))`.**

Size control: fusion happens at the expression layer, and the result is bounded by a budget (node
count, slot count). Exceeding it fails activation with a diagnostic (§4.9) rather than degrading
silently.

### 4.3 Executor

**Register model.** A fused program's intermediate state is no longer a document but a fixed-length
**slot table**, sized at compile time to the number of paths in
`reads(encode_B) ∩ writes(decode_A)`. Slot types:

```
Missing | Null | Bool | Integer | Decimal(lexeme range) | String(range or owned) |
ArrayStart/ArrayEnd | ObjectRef | RawSpan(source, start, end) | Opaque
```

Nothing but `String`/`RawSpan` holds a Go pointer, and ranged slots point into the **input buffer**
without copying.

**Instruction format.** A fixed-size struct — not an interface, not a closure:

```go
type Instr struct {
    Op  uint8
    A   uint16 // destination slot / branch target
    B   uint16 // source slot
    C   uint16 // additional operand
    K   uint32 // constant / path / diagnostic index
}
```

**Instruction set (first cut)**:

| Instruction | Effect |
|---|---|
| `LOAD_CONST` | load from the constant pool (pre-escaped keys, literals) |
| `READ_WIRE` | read from input by path/prefix into a slot |
| `READ_ITEM` | read the current element inside a loop |
| `GUARD` | branch on slot state (`Missing`/present/type) |
| `ENUM_BRANCH` | branch on an enum value (role, type, finish_reason, …) |
| `EQ` / `PREFIX` / `TYPE` | predicates whose result lands in a slot |
| `MAP_BEGIN`/`MAP_NEXT` | bounded loop, metered in `MAP_NEXT` |
| `WRITE_KEY` | write a key (static order, no sorting) |
| `WRITE_SCALAR` | write a scalar (numbers and strings keep their lexeme) |
| `COPY_SPAN` | copy a proven input range |
| `SPLICE_RAW` | splice one proven whole native object |
| `END_OBJECT` | required-set and depth close checks |
| `RUN_RESIDUAL` | residual checks that could not be lowered |
| `REJECT` | fail with path and diagnostic code |

**Execution loop**: one `for pc < len(code)` over a `switch`, with no recursion, no `defer` and no
reflection. Expensive operations (`map`, `merge`, `join`, registry lookups) are **prebound Go
kernels** called from instructions, rather than each instruction implementing its own loop.

### 4.4 The byte-identical output writer

This decides whether the design holds, and it is the thinnest part of the external evidence. Three
properties keep it tractable:

1. **Key order is canonical.** An output object's key order is fixed at compile time
   (`hasCanonicalKeys` / `hasSortedFields`), so the `WRITE_KEY` sequence is static, there is no
   runtime sorting cost, and the "target-first field needs buffering" problem does not exist.
2. **Numbers keep their lexeme.** `Value` is `{raw string}`; "Numbers retain their JSON spelling".
   An unmodified number is therefore a **copy of an input range**, not a reformatting.
3. **Strings follow the semantic compaction rule.** `compactValueString` re-encodes only when
   `needsSemanticCompaction` is true (HTML escapes, line separators, exceptional spellings); the
   common path returns the string unchanged.

`COPY_SPAN` is therefore defined as **a lexically compacted range copy**: strip whitespace outside
strings, keep bytes inside strings verbatim. That matches what the interpreter produces when it
materializes.

**Transactionality**: the writer emits into a request-private output buffer, and the bytes become
visible only after every check for that frame/request passes (the existing `CommitDelivery`
semantics are unchanged). A later failing check discards the buffer; no half-written JSON escapes.

**Strictly forbidden**: compacting output, reordering keys, changing number formatting or changing
escaping for performance. The older documents already record that Bifrost #5657 could not be
adopted precisely because compacting output changed the wire bytes.

### 4.5 Validation and metering in the same forward pass

Today the path is "produce a tree → materialize → validate separately → meter separately". After
fusion all three happen in one pass:

- **Structural validation**: `END_OBJECT` checks the required-field masks; `WRITE_*` only ever
  produces structures conforming to the target schema, so conformance is guaranteed by
  construction.
- **Logical metering** (`Nodes`, `BufferBytes`, step count): the compiler inserts counters at
  production points. The covered semantics must be preserved: an optimized-away DSL operation
  **must not** change a step-limit verdict, so steps are charged per *DSL operation*, not per
  instruction.
- **Depth and other budgets**: a `RawSpan` is charged for its subtree depth when spliced.
- **Residual checks**: cross-field assertions, alternative branches, Unicode key uniqueness,
  `finalCheck`, and post-edit intent checks that cannot be lowered run through `RUN_RESIDUAL`. This
  part makes no promise of disappearing.

**First-error order** must match the interpreter: diagnostics are produced in instruction order, and
instruction order follows the compile-time-preserved evaluation order. The compiler attaches a
source-path index to every instruction that can fail.

### 4.6 Native preservation without a second encode

Today `preserveMappedNative` reconstructs the original wire, decodes it again, compares it with the
current output and reconciles. After fusion no reconstruction is needed, because **every output slot
carries an "equals a source range" flag as it is written**:

- When every target-owned field comes from an unmodified source range and target order matches
  source order, the output is the (compacted) input itself — one `COPY_SPAN`, zero writes.
- When some fields were modified by the mapping program, only those go through `WRITE_*` and the
  rest remain `COPY_SPAN`.
- Reconciliation degrades to a check over the flag array instead of a re-encode and byte comparison.

Risk: the three-way `before`/`current` reconciliation semantics (`request_workspace.go`,
`native_reconcile.go`) involve model policy, host edits and context and cannot rest on flags alone.
The fast path therefore applies **only when the read set is pure, the bindings are equivalent and
the diagnostic and count outcomes are proven identical**; otherwise the existing path is retained.

### 4.7 Streaming

Each stream direction (`decode_event` / `encode_event`) is fused per pair as well. Each stream holds
a small slot table under its stream identity (tool-call index, accumulated text, positions).

Incremental operations such as `resume_text`/`track_text`/`track_array` keep their semantics and
merely move from tree interpretation to slot operations.

**Flushing stays one per frame.** Flush coalescing per upstream read was measured and dropped (§5):
socket writes are 1.6–2.0% of stream CPU, and with an upstream that flushes every frame, as the
benchmark fixture does, coalescing does not reduce the number of writes at all.

For streams the cost that matters is validation: validation and resource checks are 44–47% of
`stream256`/`stream256-cross` CPU, mostly `WireStreamValidation` decoding each frame that was just
encoded and `validateWireAssertions` re-checking it. Folding these into the encode pass (§4.5) is
the main stream saving.

### 4.8 Memory and caching

- **Lazy per-pair compilation**: the cache key is the immutable tuple
  `(source revision, target revision, direction, compiler ABI, contract version)`. A warmer
  compiles, asynchronously after startup, the pairs the routing configuration actually uses, so the
  common path never hits a first compile.
- **First-compile cost is visible**: it lands on the first request needing that pair and counts
  toward that request's latency. The budget is bounded by the size limits in §4.2 (exceeding them
  rejects rather than compiling without limit).
- **Retained memory**: the goal is to replace 44.5 MiB of compiled packages with instruction arrays,
  constant pools and path tables. Measure the *retained graph*, not `len(code)` — the constant pool,
  key bytes, diagnostic tables and parsed Specs all count.
- **Revision switching**: caches for old revisions drain and release through the existing flow; two
  full artifact sets must not be resident at once.

### 4.9 Totality of DSL 3

"Totally fusable" means the compiler can produce a fused program for any valid package, so DSL 3
must give every construct a fusable shape. Handling the current 81 operators by class:

| Class | Existing constructs | DSL 3 shape |
|---|---|---|
| Fetch/constant/reference | `read` `literal` `ref` | unchanged; compile to `READ_WIRE` / `LOAD_CONST` / inline |
| Conditions | `if` `exists` `present` `equal` `type` `enum` `all` `any` `not` | unchanged; compile to `GUARD` / `ENUM_BRANCH` |
| Construction | `object` `array` | unchanged; key order fixed at compile time |
| Binding | `let` `remember` `recall` | explicit slot allocation, statically scoped |
| Bounded loops | `map` `filter` `flatmap` `with_index` `with_input` | `MAP_BEGIN`/`MAP_NEXT` kernel, metered inside |
| Container operations | `merge` `merge_deep` `project` `omit` `keys` `entries` `from_entries` `index` | prebound kernels |
| Structural traversal | `visit` | **must declare its traversal domain and provenance**; may not traverse "the whole document" |
| Effects | `reject` (`scope: node`) | **must bind to a declared Core2 region**; may not inspect the whole document |
| Native capture | `capture_native` `capture_source` | declared wire ranges with ownership and lifetime marks |
| Size/digest | `json_digest` `length` `stringify_json` `split_data_uri` `pointer_join` | prebound kernels; `stringify_json` preserves lexemes |

Migration rule: DSL 2 constructs that do not fit the shapes above (mainly whole-document `visit` and
whole-document `reject`) are rewritten during automatic migration into explicit regional versions.
Packages that cannot be rewritten automatically **fail import with a path-bearing error** rather
than degrading silently.

### 4.10 Custom package migration

- Stored custom packages are migrated once at startup; the result is written alongside the new
  compiled artifacts and the original package is kept as a rollback point.
- Migration is a pure function: the same input package always yields the same DSL 3 package, and is
  verified by digest.
- A failed migration does not block startup: that package is marked unusable with a diagnostic and
  other protocols are unaffected.

---

## 5. Gateway side: measured and dropped

The earlier plan treated small requests and streams as gateway problems, on the strength of the
pprof shares in the superseded table. Each lever was tested on 2026-11-26 as a temporary patch in a
scratch worktree of deploy, measured by gateway `getrusage` CPU per request over five interleaved
A/B pairs. A Go execution trace confirmed that each patch removed what it targeted before its
timing was accepted.

| Lever | Mechanism removed (confirmed by trace) | Δ CPU per request, `chat-short` | Verdict |
|---|---|---:|---|
| Request context instead of `http.Client.Timeout` (`backend/relay/timeout_client.go`) | 2 goroutines + 1 timer per request from `net/http`'s legacy cancellation path | −0.2 µs [−21.5, +4.5] | no measurable effect |
| `context.WithoutCancel` for `SaveUsageBatch` | 2 SQLite interrupt goroutines per request | −0.8 µs [−17.1, +20.2] | no measurable effect |
| Synchronous Otter executor for the affinity cache | 1 drain goroutine per request | −0.2 µs [−8.0, +5.9] | no measurable effect |
| Usage linger 50 ms → 5 ms | — (more transactions) | +22.7 µs [−153.5, +181.5] | no measurable effect |
| Skip usage persistence entirely (upper bound) | all usage SQL | −7.9 µs [−89.4, +48.5] | no measurable effect |
| Flush before the next upstream read (`stream256-cross`) | none: still 261 `writev` per request | −285 µs [−1264, +1184] of ~42,600 | no measurable effect |
| All of the above together | — | +14.6 µs [−110, +98] | best case across scenarios 1.07× (`burst4`) |

`chat-short` uses about 766 µs of CPU per request. The goroutines removed are real, but they cost
a few microseconds each, inside the run-to-run noise. Results for `chat-anthropic`, `burst4`,
`tools32` and the other scenarios are the same; every paired range crosses zero.

None of these changes is part of this design. The `http.Client.Timeout` and Otter executor changes
are reasonable hygiene and may be made separately, but they are not performance work and are not
counted towards acceptance.

---

## 6. Correctness strategy

Once the interpreter is deleted, **the golden corpus is the only byte-level oracle**, which makes
the corpus itself the critical asset.

### 6.1 Corpus composition

- Every direction of every builtin package, every `samples` entry (41–57 per protocol), across all
  12 ordered pairs.
- Adversarial inputs: very long escapes, `\u` surrogate pairs, duplicate keys, Unicode-equivalent
  keys, deep nesting, empty array versus absent, `null` versus absent, zero values, integers above
  64 bits, non-canonical decimal spellings (`1e3`, `1.0`, `-0`).
- Errors and limits: one case per `reject` effect, one boundary case per limit (Tokens/Nodes/Bytes/
  depth), covering both "just passes" and "just fails".
- Streaming: complete SSE transcripts including tool calls, reasoning, signatures, empty frames,
  terminal frames and failure frames.

### 6.2 Generation and freezing

The corpus is generated by **the current interpreter** before the rewrite begins, frozen once, and
committed together with the commit ID, configuration and limit values used. Later interpreter
changes never affect the corpus.

### 6.3 Gates

- The fused executor's output must be byte-identical to the corpus, with identical diagnostic codes
  and order, and identical resource counts.
- Differential fuzzing: the same input goes to a snapshot of the old implementation kept in the test
  tooling and to the new executor.
- Paths the corpus does not cover must be recorded explicitly as uncovered; "not tested" is never
  treated as "not broken".

---

## 7. Measurement and acceptance

### 7.1 What 4× requires

Let *s* be the share of gateway CPU in conversion, its allocation, its GC and ingress parsing
(§1.2), and *r* the throughput of deploy relative to dev.173 (unprofiled, 2026-11-25). Reaching 4×
relative to dev.173 needs that pipeline to get *k* times cheaper, with everything else unchanged:

  *k* = *s* / (*s* − 1 + *r*/4)

| Scenario | *s* | deploy / dev.173 (*r*) | Needed from deploy | Required pipeline speedup *k* | Ceiling if the pipeline were free |
|---|---:|---:|---:|---:|---:|
| `chat-short` | 84.8% | 0.96× | 4.17× | **9.7×** | 6.3× |
| `chat-anthropic` | 79.0% | 1.38× | 2.89× | 5.8× | 6.6× |
| `burst4` | 89.2% | 1.03× | 3.88× | 5.9× | 9.6× |
| `tools32` | 94.8% | 1.03× | 3.90× | 4.6× | 19.7× |
| `history256k` | 94.9% | 1.16× | 3.46× | 4.0× | 22.7× |
| `image2` | 95.1% | 1.52× | 2.63× | 2.9× | 31.1× |
| `stream256` | 92.7% | 1.02× | 3.93× | 5.1× | 13.9× |
| `stream256-cross` | 94.2% | 1.17× | 3.41× | 4.0× | 20.2× |

What follows:

1. **4× is arithmetically possible in all eight scenarios**: even the lowest ceiling (`chat-short`,
   6.3×) is above it. The previous version of this section said the opposite; that came from the
   biased shares.
2. **The required pipeline speedup is 2.9–5.1× for five scenarios** (`image2`, `history256k`,
   `stream256-cross`, `tools32`, `stream256`), **about 6× for `chat-anthropic` and `burst4`, and
   9.7× for `chat-short`**. `chat-short` is the hardest case: its response is tiny, so fixed
   per-request conversion setup dominates, and the remaining 15% outside the pipeline caps it at
   6.3× even if conversion were free.
3. Allocation and GC are counted inside *s* because conversion causes them. If the rewrite removes
   conversion work but not its allocation, *k* is not reached, so allocation per request is
   measured alongside CPU.

The acceptance bar stays as set in §2: 4× throughput relative to dev.173, or 2× peak memory, per
scenario. The table above is the planning estimate, not a revised bar. The 2× peak-memory
alternative is unproven: the 2026-11-25 measurements put the headroom at 1.9–4.4× only if the
observed live floor holds.

### 7.2 Measurement protocol

- Use `scripts/benchmark-performance.mjs` with fixed `--execution=production --mode=measure`,
  `GOMAXPROCS`, `GOGC`, `GOMEMLIMIT`, `-pgo=off`, Go version, cooldown window and repetition count.
- Report all eight existing scenarios, no averages. Each scenario reports its own ratio against
  dev.173.
- Additional cases: a 256 KiB cross-protocol variant (the current `history256k` has no Anthropic
  target; add a variant rather than overwriting it), heavy escaping, Unicode, large integers, dense
  tool JSON, malformed tails, failing/blocked stream writes, and concurrent activation.
- Metrics: single-worker CPU (not latency), conversion stage and end-to-end reported separately,
  allocations and bytes per request, bytes scanned and copied, instructions per region, retained
  compiled artifact size, flush counts, GC counts, Go heap peak and process RSS (both, with the
  contractual one identified).
- **"Unmeasured" must be written as "unmeasured"**; estimates are never substituted.

### 7.3 Order of work and gates

1. Generate and freeze the golden corpus (§6). This is the first step, not the last.
2. Amortize the per-step cancellation check in the current interpreter (check `ctx.Err()` every
   N steps and at loop heads instead of on every `advance`). Expected gain 7–15% on every scenario
   except `image2`. It is worth doing first for a second reason: an A/B of its CPU per request is
   a direct check of the Time Profiler shares that this plan rests on. If the measured gain is far
   from the profiled share, stop and re-examine the attribution before building on it.
3. Fused executor prototype: start with `openai-chat → openai-chat` `encode_request` (same
   protocol, no cross-protocol semantics), then `openai-chat → anthropic`.
   **Stop condition**: halt and report if, with the request direction fused, `history256k` gateway CPU
   per request (unprofiled, `getrusage`, ≥5 interleaved pairs) has not fallen to at most 1/3.5 of
   deploy's, which is the 4× bar relative to dev.173.
   Mind the denominator: both conversion-stage and end-to-end numbers must be reported, and a failed
   gate must not be quietly redefined as a microbenchmark success.
4. Cover every operator and all 12 ordered pairs; run the corpus differentially.
5. Delete the interpreter and make the rebuilt golden corpus the only oracle.

### 7.4 Delivery

One branch, one merge. Every step happens on the same branch, with measurements archived under the
temporary directory.

---

## 8. Risks

1. **Semantic and diagnostic drift.** Key order, number formatting, escaping, defaults, omission,
   diagnostic precedence, limits and post-edit intent — any change is a regression. Mitigation:
   frozen corpus, byte-level gate, and diagnostic and count comparison too.
2. **Constructs that cannot fuse.** Whole-document `visit` / `reject` are the biggest obstacle.
   Mitigation: DSL 3 enforces regional scope and migration refuses rather than degrades — which also
   means **migration may fail**, so implementation must begin with a survey of which constructs in
   the four existing packages need rewriting.
3. **Tail latency from first compilation.** Lazy compilation pushes cost onto the first request.
   Mitigation: post-startup warming plus a compile size limit.
4. **Fusion size explosion.** A Core2 path written from several conditional sites produces nested
   `phi` nodes and can grow exponentially. Mitigation: node limit, `phi` normalization, reject on
   overflow.
5. **Missing the memory target.** 44.5 MiB of artifacts replaced by instruction arrays need not
   shrink proportionally; RSS is driven by per-request allocation. Mitigation: measure the retained
   graph and per-request allocation separately.
6. **`chat-short` needs a 9.7× pipeline speedup** to reach 4×, about twice what most scenarios need;
   it may miss 4× even if every other scenario passes. See §7.1.
7. **Profiler bias.** Go's CPU profiler is not usable for attribution on the measurement host (§1.2).
   All shares must come from Time Profiler and all gains from `getrusage` A/B.
8. **When the native fast path does not hold**, full three-way reconciliation is still required.
   Mitigation: keep the existing implementation and enable the fast path only for provable read
   sets.

---

## 9. Non-goals

- No Go toolchain, Wasm, JIT or embedded JS engine.
- No hand-written Go converters for individual protocols, and no generated Go source.
- No change to the authoritative role of `spec.json` / `mapping.json`, and no third protocol
  language.
- No change to output bytes for performance (compaction, reordering, number formatting).
- No weakening of limits, no widening of budgets, no deletion of corpus entries or assertions.

---

## 10. Unverified

The following had no measured data when this document was written and must not be treated as settled
before implementation:

- The node blow-up factor after fusion, and how many constructs in the four builtin packages cannot
  fuse directly.
- Per-pair compile time and retained memory.
- Whether the byte-identical output writer covers `image2`'s base64 and data URI paths
  (`split_data_uri` requires string-level rewriting and may not allow a wholesale `COPY_SPAN`).
- Whether the fused executor reaches the per-scenario pipeline speedups in §7.1. The shares are
  measured; the speedup is not.
- The external investigation found no comparable production precedent, so **there is no external
  data supporting the yield of "fusion + typed plans"** — only the three repository properties in
  §4.4.
