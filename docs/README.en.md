# Documentation

[Project](../README.en.md) · [简体中文](README.md) · **English**

Deployment, protocols, APIs, and development for Elysia API. Start with [quick start](../README.en.md#quick-start) for the first request.

## Deployment and operations

| Document | Contents |
| --- | --- |
| [Deployment](deployment.en.md) | Binaries, macOS app, Docker, configuration, logs, upgrades, and recovery |

## Protocols and integration

| Document | Contents |
| --- | --- |
| [Protocol v2](protocol-guide.en.md) | Unified engine, editor, Agent, support matrix and migration |
| [DSL 3 regions and migration](protocol-dsl3.en.md) | Schema 5 package format, region proofs, legacy package migration, startup and rollback |
| [Authenticated continuation (Chinese)](protocol-continuation.md) | Carrier extraction, recovery rules and host delivery boundaries |
| [Tool option dispositions (Chinese)](protocol-tool-options.md) | Target rules for strict, strictDefault and input-streaming hints |
| [Tool result dispositions (Chinese)](protocol-tool-results.md) | Write permissions, result envelopes and target rules |
| [Custom protocols](protocol-definition-reference.en.md) | JSON definitions, field mappings, conditions, stream frames, and model discovery |
| [Configurable conversion (Chinese)](conversion-implementation.md) | Rule inheritance, diagnostics, client output and signature recovery |
| [Conversion boundaries (Chinese)](protocol-pair-guarantees.md) | Four-protocol capabilities, lossy mappings and rejection conditions |
| [Reasoning and storage intent (Chinese)](protocol-reasoning.md) | Model capabilities, budgets, output limits, candidate isolation and store |
| [Cache contracts](cache-usage-contracts.en.md) | Cache intent, breakpoint synthesis, usage fields and validation |
| [Preset recovery (Chinese)](protocol-preset-recovery.md) | Startup recovery, retained custom data and diagnostics |

## Management APIs

| Document | Contents |
| --- | --- |
| [Management API](webui-api.en.md) | Configuration, sources, groups, tokens, usage, and logs |
| [Data model](webui-data-model.en.md) | Field semantics, identifiers, secrets, pagination, and type sources |
| [Remote agent](remote-agent-api.en.md) | REST, MCP, A2A, authentication, sessions, and approvals |
| [CLI reference](agent-cli.en.md) | `elysia_cli` commands, arguments, batching, and limits |
| [Agent tools](agent-tools-catalog.en.md) | Tool responsibilities, help sources, and permissions |
| [Agent approval supersession (Chinese)](agent-superseded-approval.md) | History handling when a new instruction replaces a turn awaiting approval |

## Development and validation

| Document | Contents |
| --- | --- |
| [Architecture (Chinese)](architecture.md) | Module responsibilities, request flow, Agent, sessions and jobs |
| [Database reference (Chinese)](storage-schema.md) | Tables, encryption, migrations and accounting constraints |
| [Protocol validation and release](protocol-release-readiness.en.md) | Test layers, commands, provider checks, performance and upgrades |
| [Development](development.en.md) | Environment, local development, tests, cross-compilation, and release artifacts |
| [Backend performance](backend-performance.en.md) | Isolated allocation, resource reuse, burst-memory and idle-recovery measurements |
| [WebUI development](../packages/webui/README.en.md) | Frontend commands, proxies, builds, and interaction conventions |
| [macOS validation](macos-testing.en.md) | Native toolchain, automated checks, and device acceptance |
| [Login assets](../scripts/login-trace/README.en.md) | Extraction, review, asset validation, and performance reproduction |

## Historical records

The documents below carry a historical banner: they describe the implementation before DSL 3 / schema 5 and are kept as process and measurement records. See [DSL 3 regions and migration](protocol-dsl3.en.md) for the current description.

| Document | Contents |
| --- | --- |
| [DSL migration history (Chinese)](protocol-dsl-migration.md) | Migration process, baseline and staged status for dev.78–dev.101 |
| [DSL stream contract migration (Chinese)](protocol-dsl-streams.md) | Spec stream validation, state and index primitives at the 2026-10-31 stage |
| [Declarative cache intent dispositions (Chinese)](protocol-cache-dispositions.md) | Cache disposition prototype from the 2026-10-29 stage |
| [DSL capability status (Chinese)](protocol-dsl-capability-status.md) | Capability snapshot at dev.157 |
| [Tracking identity migration boundary (Chinese)](protocol-tracking-identity.md) | Comparison record for the `parameters.user` declaration migration |
| [User identity JSON equivalence fix (Chinese)](user-identity-equivalence-2026-10-30.md) | String and null representation fixes in dev.80 and dev.81 |
| [Responses stream identity investigation (Chinese)](protocol-stream-identity-investigation.md) | Source and sample investigation from 2026-10-30 |
| [Anthropic → Gemini thinking retention fix (Chinese)](anthropic-thinking-retention-fix-2026-10-29.md) | Behaviour fix and performance comparison in dev.78 |

See the [changelog](../CHANGELOG.md) for changes by release.

## Conventions

- Documentation describes the checked-out revision. Use the corresponding Git tag for older releases.
- Original paths contain Chinese; `.en.md` contains English. Field names, commands, endpoints, and protocol identifiers remain unchanged.
- Angle-bracket values such as `<RELAY_TOKEN>` are placeholders. Structures containing ellipses are labeled as illustrative fragments.
- Panel tokens, relay tokens, and Agent keys serve different purposes. See [authentication](remote-agent-api.en.md#authentication).
- Resolve discrepancies against routes, types, configuration loaders, and tests. See [documentation maintenance](development.en.md#documentation-maintenance).
