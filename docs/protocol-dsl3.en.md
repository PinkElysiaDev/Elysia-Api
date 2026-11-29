# DSL 3 regions and migration

[简体中文](protocol-dsl3.md) · [Package reference](protocol-definition-reference.en.md)

Executable packages use `schemaVersion: 5`, `mapping.dslVersion: 3`, and `mapping.coreVersion: 2`. The separate Spec and Mapping files remain authoritative; there is no provider-specific source generation or runtime Go toolchain requirement. Policy and semantic document versions remain 2.

## Regional programs

The compiler uses expression trees to type-check the source and prove region ownership. A published document direction has a VM entry address; evaluating its main program or a Mapping effect condition does not look up the authored expression. Wire stream field selectors, action conditions, and identity keys are likewise bound at compilation. These are interpreted VM instructions, not JIT-generated machine code.

`from_entries` accepts `first`, `last`, `reject`, or `identical` for decoded-key collisions. `first` and `last` choose the first or last value without an `onConflict` diagnostic; `identical` compares encoded bytes. Even a losing entry must complete its authored evaluation and resource checks.

| Expression | `region` | Compiler proof |
| --- | --- | --- |
| `visit`, `walk` | `wire` | A fixed read of part of the original wire document. Lexical aliases retain provenance only when their source does. |
| `visit`, `walk` | `core` | A typed Core2 `Node` (`visit`) or node array (`walk`). A `filter` can narrow the original region without changing ownership. |
| `walk` | `schema` | A singleton array of `{schema, path}` records, seeded by a fixed schema read. Recursive records may select only `schema.items` or values enumerated from `schema.properties`. |
| `visit` | `value` | One selected value with no recursive body. A computed selection does not establish original-wire provenance. |
| `recur` | Enclosing region | A strict child edge of the nearest lexical traversal, not a root, sibling, retained value or reconstructed tree. Core2 edges are `children` and `reasoningContent`. |
| `capture_native`, `capture_source` | `wire` | A fixed read tied to the original wire location, direction, revision, and scope. Native capture retains the value when preservation is enabled; source capture retains only its provenance. |

`visit` must declare `domain: "item"`. It binds one selected value to `$item` without exposing an array index; an array, if selected, is one value, not a sequence of visits. Use `walk` for a recursive array domain. `region: "value"` grants neither recursive descent nor wire capture from `$item`.

For example, `{"op":"visit","domain":"item","region":"wire","source":"$input/message","body":{"op":"capture_source","region":"wire","source":"$item"}}` records the location of the original `/message`. Capturing a literal, constructed object, context value, or state slot cannot assert original-wire ownership. Capturing an entire original frame is allowed; using the whole input document as a traversal source is not, including through an alias or computed selector. Traversal uses the pinned node and depth budgets. Recursive `ref` cycles are still forbidden.

An expression `{"op":"reject", ...}` is a terminal assertion. Without `scope` it declares no traversal and needs no `region`; wire validation and ordinary Mapping assertions use this form. With `scope: "node"` it must declare `region: "core"` and occur inside a proven Core2 `visit` or `walk`. Branch conditions inside that traversal that select the rejection, and any computed diagnostic pointer, must use only that node region and constants. The expression rejects the selected branch; it does not scan additional nodes. The diagnostic still requires a reason, classification, and exactly one of `path` or `source`.

An encode effect with `kind: "reject"` and `scope: "node"` or `"metadata"` must enumerate a nonempty `regions` list. Select a subset in the order below; duplicates, unknown regions, and `""` are errors. A content/item root includes nested `children` and `reasoningContent`. `node` tests each node; `metadata` tests metadata on the selected owners. Conditions see only the selected owner; the first rejection remains declaration-major.

| Direction | Node regions | Metadata regions |
| --- | --- | --- |
| `encode_request` | `/content` | `/content` |
| `encode_response` | `/content` | `/metadata`, `/content` |
| `encode_event`, `encode_upstream_event` | `/item`, `/response/content`, `/request/content` | `/metadata`, `/item`, `/response/metadata`, `/response/content`, `/request/content` |

## Import, startup, and rollback

- The only automatic source upgrade is package 4 / DSL 2 / Core2. The compiler derives read and child-edge proofs in each use of a named expression, adds `domain: "item"` to proven `visit` expressions, expands legacy owner scopes to their ordered roots, and checks the transformed package again. Ordinary `reject` assertions remain unscoped. Migration edits the version and required declaration spans without reserializing unrelated authored values. The same input yields the same output and SHA-256 receipt (`sourceDigest` / `targetDigest`). Unproven regions or recursion fail at the authored path; they never enable a legacy execution fallback.
- `POST /api/admin/protocols/migrate` dry-runs the transformation. Saving a legacy package as a draft writes the DSL 3 source and exact original to history in one optimistic transaction. Saving never activates a protocol. The editor shows and saves the migrated source returned by the server; offline verification is still required.
- Startup migrates active custom revisions and stored editable drafts. Successful active migrations get new hashes and verification; the activation and affected bindings change atomically after the transaction checks the exact target bytes. Previous revisions and original drafts remain available in history, and updates that overwrite existing state take a pre-change snapshot. A failed custom activation remains unavailable with a diagnostic; it does not prevent other protocols from loading. A failed draft is retained for editing.
- Rolling back a retained DSL 2 revision transforms it and verifies the DSL 3 target before committing. The exact original, target bytes, fresh evidence and activation compare-and-swap are committed together. A conflicting archive, target or active hash leaves them unchanged. Rollback does not silently rebind model authorization. To restore the old executable itself, restore the matching pre-upgrade database, configuration and encryption key. The new engine never executes DSL 2.

Stored revisions must match their historical content addresses before migration or rollback; an old report provides only the compiler version used to calculate that address. It does not grant execution. Compiler-bound policy hashes in diagnostics also change with the revision; frozen conversion tests still compare output bytes and all other diagnostic fields exactly.

## Stream Pair Execution

Before sending an HTTP stream to the provider, the gateway binds the event directions of the pinned package pair. Lifecycle, message, tool, response, usage, and metadata regions are available as slots that the target Mapping reads. Lexical bindings, indexed `remember`/`recall`, and batch iteration do not require an intermediate Core2 `EventFrame`. Source usage is accounted before target projection. Delivery reuses schema and assertion results only for the exact immutable output, validator, and effective limits; the independent output lifecycle still runs per frame. Each Mapping output frame flushes once before delivery is committed. If continuation expands that frame into multiple carrier frames, the expanded batch keeps its single flush and commit boundary.

Nested traversal results keep their array boundaries until an authored `flatmap` flattens them. A computed source member or batch is validated as a semantic event just like a fixed field projection. Lexical indexes preserve aliases across `remember` and `recall`; persistent indexes still enforce their declared schema, duplicate policy and retention budget. Only `retainSource` preserves real source receipts. Neither stored JSON nor an authored `parse_json` expression can reconstruct that authority. Whole-event equality and `json_digest` read regions without serializing the event; `stringify_json` creates JSON text because it is the authored result.

`check_usage` can inspect an alias through its ordered regional children. Absent fields are skipped, explicit null is checked, and an earlier malformed field cannot be hidden by a later duplicate. If the source optimizer cannot specialize a legal program, the compiled direction evaluates the original branches and passes its unencoded result to the same regional validator. The target writer, observation, finalizer and event policy run compiled expressions over the regional inputs; an optimization proof is not a condition for accepting a legal Mapping. Resource limits and the first diagnostic remain unchanged.

For a proven same-wire binding, native replay requires equivalent event decoder and encoder hashes, unchanged projected semantics, and a compatible scope. The target still evaluates `nativeWhen`, semantic ranges, owner effects, observation, and state updates. If changed semantics select explicit rendering, different Mapping revisions need not replay a frame. If a frame would be replayed but its bindings differ, the stream reports an error. Isolated native reconciliation uses the pinned target decoder and applies the existing single-frame and scope checks. Unmapped evidence must come from original-wire capture; reconstructed envelopes cannot claim replay authority.

The four shipped HTTP protocols use this path in all 16 ordered directions. Resolved event rules still run, including authored diagnostics and edits, generated openings, same-frame usage, and stream dispositions. A target can write projected event regions directly into its declared wire document, including values selected from bounded recursive results. Auxiliary and control records require receipts issued by the independent source validator. Omitting a protected record requires a matching target disposition; matching wire identity alone is not authority to forward it. Authenticated continuation uses the existing capture, retention, and carrier delivery boundary; a write or flush failure aborts delivery.

WebSocket sessions pin both client and upstream frame directions before upgrade. The same regional reads feed session lifecycle, routing model checks, and independent response accounting. Session combination verification replays an interleaved trace through that adapter and checks it against the authored semantic or wire expectations; separate passing direction fixtures alone are not combination evidence. The last successful socket write in an output batch acknowledges delivery; an enqueued batch or a failed write does not.

Agent and probe HTTP streams prepare the pinned source program and its validator before sending the provider request. They feed the source decoder's regions directly into the response collector, which returns the declared response object to the host without invoking the compatibility `EventFrame` codec.

The live HTTP, WebSocket and collector paths do not select a compatibility event codec. The reference codecs remain available for offline verification and differential tests. Invalid directions or operation bindings fail before provider submission (or WebSocket upgrade); runtime expression and validation errors preserve their original boundaries and do not trigger a second generation.
