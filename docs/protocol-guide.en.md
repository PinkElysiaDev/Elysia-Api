# Protocol engine, editor and native Agent

[Documentation index](README.en.md) · [简体中文](protocol-guide.md) · [Definition reference](protocol-definition-reference.en.md) · [Validation](protocol-release-readiness.en.md)

One `backend/protocol` engine serves built-in and custom protocols. Maheshvara
(大自在天, core2) is the conversion hub: each Mapping only connects its own wire
protocol to and from that core. Spec declares the external contract; DSL supplies
provider-independent execution. The editor, Agent, previews, verification and
live forwarding share its compiler and immutable revisions. Only v5 / DSL 3
packages execute; v4 / DSL 2 packages can be [migrated](protocol-dsl3.en.md).

## Fidelity contract

Unmodified same-protocol content retains field values, unknown extensions, array
order, numeric values, tool associations and native payloads; JSON whitespace may
change. Cross-protocol conversion preserves capabilities with equivalent
representations. Unsupported tools, resources, signatures or events produce
diagnostics instead of silent deletion or fabricated success. This does not
promise equal model answers, automatic support for unknown mechanisms, or
cross-provider reuse of scoped cache resources.

```mermaid
flowchart LR
  A[Editor / Agent] --> B[Spec + Mapping package]
  B --> C[Compile and capability checks]
  C --> D[Fixture and combination verification]
  D --> E[Activate immutable revision]
  E --> F[Source Mapping → Maheshvara core → Target Mapping]
  F --> G[Target Spec validation → Delivery]
```

Requests pin revisions and account/resource scope. Reload affects subsequent
requests. Changing configuration invalidates old evidence; actual requests and
provider responses must still obey the verified contract.

## Support matrix

| Capability | Support and boundaries |
| --- | --- |
| Built-in adapters | Chat Completions, Responses, Anthropic and Gemini; request/response and stream directions |
| Bidirectional custom protocols | Independent HTTP directions; `/gateway/:protocolId/*path`; existing four public ingress paths retained |
| HTTP JSON / SSE / NDJSON | Declared mapping, framing, termination and usage tails; no generation replay after streaming starts |
| WebSocket | Bidirectional JSON and declared binary media, bounded queues/backpressure/timeouts/cancellation; no transcoding or undeclared session recovery |
| Async tasks | Submit/status/result/cancel, restart recovery and idempotent settlement; uncertain submission is not blindly retried |
| Tools | JSON function, free-text custom and source-identified hosted/native tools; no execution of client business tools |
| Cache | Request/block/tool breakpoints, TTL, key, retention, scoped references and read/creation usage; existing intent and correct declarations required |
| Native Agent | Authoring, verification, repair, migration and diagnosis; required model tool capabilities and existing permission/plan/approval policies apply |
| Unsupported | Runtime scripts/WASM, unimplemented transport/semantic mechanisms, automatic media transcoding and native extensions lacking equivalent target representations |

A text-only protocol can be enabled without tools. It cannot claim capabilities
it does not implement. Restricted composition profiles require explicit
contracts and independent evidence; requests are not stripped to fit a target.

## Editor workflow

1. Create a draft with identity, version, family, directions, transport and actual capabilities.
2. Read the live schema and independently author request/response directions; add event/session/task operations as needed.
3. Supply positive and negative fixtures with expected output. Tools need definitions, calls, results and multi-turn association; streams need terminal and usage-tail evidence.
4. Preview input, semantics, wire output and diagnostics. Forms and advanced JSON preserve metadata, long numbers, explicit zero and ordering.
5. Save the draft, verify offline, repair located diagnostics, and activate the exact verified revision.
6. Bind enabled source/group protocols with capability and transport constraints. Check composition reports and separately run real-provider probes when needed.

Saving does not activate. Revision comparison and rollback share the verifier;
an incompatible or unverified old revision cannot be activated.

Standalone source pairs are available in
[`text-alpha`](../backend/protocol/testdata/packages/text-alpha) and
[`text-beta`](../backend/server/testdata/protocols/text-beta). Combine their
Spec/Mapping sources as a schemaVersion 5 package before saving in the editor.
Real providers still require their own external contracts, bidirectional core
mappings and examples.

## Agent workflow

`elysia` is syntax for `elysia_cli`, not a shell executable. Start with
`elysia help protocol` and `elysia protocol schema`. Read vendor documentation
and examples, declare capabilities, draft, validate/preview/verify, repair,
save, then activate. The Agent must report unimplemented mechanisms rather
than hide them by deleting required fields, tools or tests.

`read`, `diff`, `diagnose` and `rollback` use the same service. Edit sessions
retain IDs; conditional saves use `--expected`. REST/A2A keep session approval;
MCP follows its existing permission model and reuses draft context within one
command batch. See the [CLI](agent-cli.en.md). Distributed binaries include
Go, frontend, preset and guide snapshots for `elysia code` inspection.

## Cache policy and accounting

An existing `cache_control.ttl` becomes one semantic field:

```json
{"kind":"breakpoint","location":"block","value":{"type":"ephemeral"},"ttl":"1h"}
```

Editing TTL changes the wire field; absence removes it and explicit null stays
null. Do not also store `value.ttl`. A Chat copy carrying block breakpoints must
declare and demonstrate `cache.breakpoints`; the built-in Chat definition does
not enable it for requests automatically. Keys/retention and Gemini cache
resources are separate capabilities.

Declare custom paths by mapping to request/node `cache` or `usage`. Absent
counters remain distinct from zero. Select aliases with `exists`, so an explicit
zero overrides earlier counters. The default gateway matrix,
`TestDefaultPackagesGatewayMatrix` in `backend/server/protocol_package_matrix_test.go`,
checks through the real local gateway that a `cache_control` carrying a TTL is
extracted and omitted per the target disposition; custom usage aliases have no
automated test. Requests without cache intent acquire no policy by default. Explicit source-level `cacheSynthesis` can add structural markers for targets declaring `cache.breakpoints`; see [cache contracts](cache-usage-contracts.en.md#cache-intent-and-breakpoint-synthesis).

## Initialization and recovery

This release does not support old database schemas, configuration aliases or
historical module semantics. Back up the old environment independently, then
initialize current-format databases and recreate required records using current
management APIs. At startup, schema 4 / DSL 2 custom revisions and drafts are
[migrated](protocol-dsl3.en.md) to the current format with the originals
archived; earlier formats have no importer, and there are no
`/protocols/migration/*` endpoints. Check the
protocol listing's `runtimeReady` and loaded revisions to confirm readiness.

The four shipped presets are read-only and follow the program version; copy to a
new ID for customization. Current-database custom revisions and bindings must
pass current compiler verification. See [deployment](deployment.en.md),
[preset recovery (Chinese)](protocol-preset-recovery.md) and
[runtime contract](protocol-cutover-v2.md).

Revision rollback differs from executable/database rollback. Restore a matching
old program/database/configuration/key set for the latter; `git revert` alone
does not restore persisted data.

## Validation and release

Offline evidence binds definition hash, compiler version and fixtures. Upstream
evidence separately identifies target/model/configuration. HTTP 200 does not
prove fidelity, and mocks do not prove cache hits. Test caching with a fixed
account/model and sufficiently long stable prefix, repeated within TTL, and
inspect returned provider usage. See the [release checklist](protocol-release-readiness.en.md)
for commands, evidence levels, performance methods, builds and upgrade checks. Record run results against their exact commit.

## Implementation references

| Topic | Contents |
| --- | --- |
| [Semantic model](protocol-semantic-contract.md) · [Definition execution](protocol-definition-v2.md) | Field presence, codecs, native preservation and resource scope |
| [Conversion rules (Chinese)](conversion-implementation.md) · [Boundaries (Chinese)](protocol-pair-guarantees.md) | Mappings, approximation, signature recovery and rejection |
| [Reasoning and storage (Chinese)](protocol-reasoning.md) · [Cache contracts](cache-usage-contracts.en.md) | Model controls, store, cache intent and accounting |
| [Bindings](protocol-gateway-v2.md) · [Revisions](protocol-revisions-v2.md) · [Verification](protocol-verification-v2.md) | Routing contracts, immutable versions and evidence |
| [Editor](protocol-editor-v2.md) · [Agent authoring](protocol-agent-v2.md) | Drafts, preview, verification and activation |
| [WebSocket](protocol-sessions-v2.md) · [Jobs](protocol-jobs-v2.md) | Events, backpressure, recovery and settlement |
