# Agent Note: The startup GC budget becomes 40 / 48 MiB and resolved gateway conversions are memoized

Status: implemented

## Problem

**Startup is CPU bound, and the collector owns most of it.** Protocol runtime initialization compiles the four shipped packages under GOGC 10 and a 24 MiB soft memory limit. That limit sits far below the live heap during compilation, so the runtime collects continuously. A fresh and a warm database cost the same (the `runtime_refresh` stage takes about 2.1 s in both cases): the expense is the compilation every start performs, not the first offline verification.

**Conversion resolution grows with the number of models.** Every start runs an evidence check for every binding, and that check resolves one conversion per ingress protocol × model × operation. A single resolution compiles the complete policy layers — 3–5 ms measured — and the result is discarded.

## Decision

**`tightenSetupGC` uses GOGC 40 and a 48 MiB soft limit**, and only protocol runtime initialization calls it: `New` no longer wraps itself, so opening the store and building the engine run under the process defaults. The second, duplicate `FreeOSMemory` is gone (the exit of `tightenSetupGC` already scavenges). The manual protocol reload (`adminProtocolReload`) still goes through the same initialization function and therefore tightens GC briefly while serving; it is a rare repair path and keeps its protection of the peak working set.

**`resolveGatewayConversion` memoizes on policy-layer content** (`resolveLayeredConversion`): the key is the SHA-256 of both package hashes and each encoded layer, bounded to 256 entries; when full, the next insert starts a table holding only the new entry. Equal layer lists share one compiled conversion. The request path already shared `*CompiledConversion` across requests, so sharing is safe.

## Measurements

Environment: Windows 11, Go 1.27.2, `GOMAXPROCS=2`, `GOGC=100`, `GOMEMLIMIT=2GiB`, the branch's windows/amd64 standalone binary, idle machine. Startup was measured with a one-off script (not committed; `.tmp-dev/opt-stage2/startup.py`): a fresh temporary directory per run, waiting for `/health` only without polling any admin endpoint, then six idle seconds, reading process CPU time and peak working set with psutil; medians. **Do not request admin endpoints while measuring startup**: before this round the admin handlers tightened GC themselves, and polling lowered the apparent startup working set by about 35 MiB.

Startup (fresh / warm database, 7 runs each):

| | Ready | Process CPU | Peak working set | GC cycles |
| --- | ---: | ---: | ---: | ---: |
| Before, GOGC 10 / 24 MiB | 2.52 s / 2.52 s | 4.02 s / 3.91 s | 116.1 / 116.4 MiB | 921 / 923 |
| After, GOGC 40 / 48 MiB | 1.53 s / 1.53 s | 1.69 s / 1.67 s | 116.6 / 116.2 MiB | 169 / 170 |

GC grid (warm database, medians of 5; measured through a temporary environment override of `tightenSetupGC` that was never committed):

| GOGC / soft limit | Ready | CPU | Peak vs before |
| --- | ---: | ---: | ---: |
| 10 / 24 (old) | 2.52 s | 3.97 s | 0 |
| 10 / 64 | 2.01 s | 2.38 s | +2.9 MiB |
| 20 / 48, 30 / 48, 40 / 48, 100 / 48 | 1.53 s | 1.7–1.9 s | −0.7…0 MiB |
| 40 / 56, 50 / 56 | 1.53 s | 1.4 s | +5.1 MiB |
| 50 / 64 | 1.03 s | 1.31 s | +13.0 MiB |
| 100 / no limit | 1.02 s | 0.97 s | +85.5 MiB |

Readiness falls into three bands. The 1.0 s band needs GOGC ≥ 50 and a soft limit ≥ 64 and costs at least +13 MiB of peak, beyond the owner's bound of 10 MiB. 40 / 48 is the fastest band inside the bound, with the peak unchanged.

Conversion memoization: a source binding with 100 models brings the startup protocol refresh from 3205 ms to 514 ms (temporary Go probe, median of three). The fixture's source must carry a `BaseURL`; otherwise no model reference resolves, the loop never runs and the measurement shows no difference — the first probe did exactly that.

Execution tiers (repository fixture, `node scripts/benchmark-performance.mjs --execution=production --mode=measure --cases=chat-short,anthropic-short,responses-short,gemini-short,chat-responses --requests=512 --repeats=3`, same environment):

| Lane | CPU/request | Allocated/request | Allocations | Requests/s |
| --- | ---: | ---: | ---: | ---: |
| chat → chat (native kernel + fast path) | 153 µs | 38 KiB | 396 | 5818 |
| anthropic → anthropic (native kernel) | 183 µs | 43 KiB | 418 | 5303 |
| chat → responses (VM target) | 488 µs | 141 KiB | 1246 | 1586 |
| gemini → gemini (VM) | 732 µs | 262 KiB | 2784 | 1195 |
| responses → responses (VM) | 916 µs | 298 KiB | 3077 | 907 |

The same-protocol lanes on the VM cost 4–6× the CPU and 7–8× the allocations of the native-kernel lanes. By the owner's decision this round only quantifies and leaves the engine alone: native kernels for Responses and Gemini, and lifting the hardcoded IDs of the same-protocol fast path, are left for the next round.

Idle memory: the live heap is about 18 MiB and the idle heap pages are fully released; RSS is about 103 MiB, the rest being the binary image and the runtime. The embedded web UI and source snapshot are never touched after mapping and take no resident memory (a control binary without the 40 MB of embedded resources had the same RSS).

## Measured and then not done

- **Second parse of preset revisions**: `ParseValueText` takes 1.2 ms on a 1.6 MB package text; eight of them at startup are about 9 ms, below the 30 ms threshold.
- **"Custom packages compile twice"**: not real. The refresh plan holds the compiled graph throughout, the process-wide weak cache hits on the publication path, and the initialization takes about 125 ms with or without extra retention.
- **In-flight p99 (left over from the previous round)**: on the loopback the Windows I/O granularity of about 15.6 ms swallows millisecond stalls; before the fix the in-window p99 was 34.7–35.0 ms, on the current branch 32.4–42.7 ms — inconclusive. That admin handlers no longer tighten GC is guaranteed by the source guard test instead.
- **Throughput re-measurement of the hashed cache key (left over)**: allocation counts are identical and throughput differs by −2.2%…+1.3%, within the 3% noise; kept.

## Alternatives considered

**Go to 50 / 64 or looser for a 1.0 s start.** Rejected: at least +13 MiB of peak, beyond the owner's bound.

**Compile the four presets in parallel.** Rejected: it removes no CPU, only spreads the 1.1 s of compilation over two cores, while four transient compilation graphs alive at once raise the peak.

**Put the memo into `ResolveConversion` in the `protocol` package.** Rejected: that is the engine and should not own a process-level cache; assembling the layer list (default policy, matched global policies, binding-level selections) belongs to the server.

**Skip the binding evidence check at startup.** Rejected: it decides whether a binding needs a refresh and is part of activation authority.

## Consequences

Startup readiness drops by about 39% and startup CPU by about 57% with the peak working set unchanged; every full server instance built by the test suite benefits the same way. A manual protocol reload while serving still tightens GC, less severely than before but still there. The memo holds at most 256 compiled conversions and in return keeps the startup of installations with large model sources from growing linearly with the model count. The 4–6× gap between the VM tier and the native tier is the largest performance lever for the next round; this round left it untouched.
