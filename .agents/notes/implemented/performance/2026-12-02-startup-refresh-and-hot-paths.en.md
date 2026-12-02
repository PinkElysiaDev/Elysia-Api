# Agent Note: A healthy start does no unusable work, and cache synthesis encodes once

Status: implemented

## Problem

- Every start ran `refreshProtocolCompilation`, which hashed fourteen whole tables row by row — including every revision's full definition in `protocol_history` — before learning whether anything had changed. A healthy restart changes nothing, so both fingerprints were computed and discarded.
- The start-up refresh resolves a conversion per ingress protocol × model × operation for every binding. With the memo, compilation no longer repeated, but each lookup still rebuilt the pair's default policy and re-hashed its encoding.
- `POST /api/admin/protocols/reload` ran the same function as the process start: it tightened the GC settings of the whole process and ran a full collection while the gateway was serving.
- A source with cache breakpoint synthesis encoded its synthesized request twice per request: the preparation probe encoded it to prove the synthesized form valid and dropped it, and the attempt synthesized the request again and encoded it again.
- `FindContinuation` counted each hit or miss with a SQLite `UPDATE`: in a continuing conversation, one write and one write lock on the main database per restored node.

## Decision

- The two baselines are computed only after `prepareProtocolRefresh` reports a change. Nothing is read when nothing changed.
- A pair's default policy is a pure function of its two packages: the policy and its digest are cached per package hashes and shared as immutable values; the conversion memo key is that digest plus the selected additional layers.
- The start keeps `initializeProtocolRuntime` (the startup lock and the GC budget); refresh and publication moved to `loadProtocolRuntime`, which the manual reload calls directly. Everything else about the reload is unchanged, including its brief not-ready window — removing that window needs its own confirmation that the old view keeps serving during a refresh, which this round did not do.
- The probe keeps the synthesized request, its wire value and its diagnostics; the attempt takes the wire, replays the diagnostics into the record's sink, and runs synthesis once more only to produce the "too many caller breakpoints" warning — it places nothing further on an already synthesized request.
- Hits and misses accumulate in memory, are written back at most every five seconds and on Close, and `ContinuationStats` includes the pending counts. A crash loses at most five seconds of statistics, never a continuation record.
- Inheriting settings for a remote session reads the latest row only (`LatestAgentSession`) instead of loading every session with its per-session message aggregate.
- A revision's in-flight counter is deleted when it returns to zero instead of accumulating for the life of the process.

## Measurements

Same environment as the [startup GC budget](2026-11-30-startup-gc-budget-and-conversion-memo.en.md).

| Measurement | Before | After |
| --- | ---: | ---: |
| Memoized `resolveGatewayConversion` (chat → anthropic) | 660 µs, 1.5 MB, 492 allocations | 163 ns, 256 B, 2 allocations |
| Clone + synthesize + encode of a 256 KiB Anthropic request | 740 µs, twice per request | 740 µs, once per request |
| `FindContinuation` including its counter write | 32 µs, one of them a write | one read |
| Start-up, fresh / warm database (median of 7 each, empty database) | 1.541 / 1.535 s, CPU 1.91 / 1.89 s, peak 117.3 / 116.9 MiB | 1.535 / 1.535 s, CPU 1.89 / 1.88 s, peak 116.6 / 116.8 MiB |

The start-up comparison shows no difference on an empty database: the work that was removed grows with revision history, models and bindings and was near zero there. The synthesized wire is byte-identical before and after (the same request sent through the old and the new implementation, upstream bodies compared).

## Measured and left alone

- The 16 KiB buffer retention of `vmTape.reset`: at 1 MiB the chat → responses VM encode allocates the same count and bytes for 4 KiB, 64 KiB and 256 KiB of text.
- Repeated `CREATE TABLE` statements on a warm start: reopening an existing database takes about 16 ms, a fresh one 18–35 ms, so the repeated part is under 10 ms; skipping it would weaken the self-healing of a missing table.
- The repeated `pinProtocolRequest` (three times) and `CheckDocumentRevision` (three times): one writes a context value, the other does a map lookup; both take nanoseconds.
- The second `CheckScopedOperationValueInput` at attempt time: about 12 µs for a 256 KiB wire; skipping it means carrying the value validated during preparation all the way to the attempt.
- Closing the gzip reader in `readSnapshotFile`: the checksum is verified when the read reaches EOF.
- A JSON prefilter in `WriteLevel` and the small allocations in `updateRecordProtocolUsage` and `appendStreamEvent`: microseconds per log line or usage event.
- The lock scope of `sweepAssets`, the per-row deletes of `PruneLogBatch` and an early skip for `BodyOnErrorOnly`: each changes the cleanup-versus-write design for an unclear gain or one that only appears under a particular configuration.

Two claims from the exploration report did not hold: `ensureProtocol` does not read the revision a second time (it receives the definition the caller already read), and the temporary logger at start-up has no measurable cost.

## Alternatives considered

**Removing the not-ready window of the manual reload.** Not done: source refreshes already refresh and publish while ready, which is evidence in favour, but it was not verified for the manual reload specifically; this round removed only the GC tightening.

**Dropping the hit statistics entirely.** Rejected: the panel shows the continuation hit rate, so the statistics are useful — they only need not be written on every lookup.

## Consequences

On an installation with large model sources and a long revision history, the resolution cost of the start-up refresh drops from 660 µs per lookup per binding to sub-microsecond; on an empty database the start-up time is unchanged. A request with cache synthesis saves one full encode. A continuing conversation no longer contends for the main database's write lock on every restored node. The manual reload no longer tightens the GC while serving.
