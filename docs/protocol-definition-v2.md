# Protocol package execution

This URL remains for existing documentation links. The supported configuration
is a schemaVersion 5 package, with [DSL 3 regions](protocol-dsl3.en.md) and the Maheshvara Core2 model.
The old Definition/Module language is retired and has no importer. The [three-part contract](protocol-three-part-contract.md)
is the normative execution reference.

## Sources and the conversion hub

`spec.json` declares external documents, operations, constraints and stream
lifecycle. `mapping.json` declares that protocol's independent wire-to-core and
core-to-wire programs, native ownership, model policy, target dispositions and
samples. Both sources form one immutable package and one activation unit.

Maheshvara is the center of the conversion topology. A request from protocol A
to B executes A's decoder and B's encoder through the core. Responses and events
use the reverse pairing. No Mapping parses another provider's wire format, and
no supplier-pair converter bypasses the core. DSL operations are generic
mechanisms; they do not dispatch on provider names.

`CompileSources` and complete-package compilation use the same backend. A
request pins its compiled revision, limits, model and resource scope. Updating
configuration affects subsequent requests; it does not recompile or mutate an
in-flight execution.

## Validation and ownership

Spec checks the external input before Mapping decodes it. Core checks enforce
semantic associations, resource ownership and lifecycle. Target dispositions
handle only declared representation changes. Final wire validation applies
after encoding and any user wire changes. These checks concern different
objects; one cannot replace another merely because it ran earlier.

Missing, null, false, zero and empty containers remain distinct. Numeric values
are not routed through floating-point conversion. Unknown fields retain their
namespace and source ownership; undeclared cross-protocol use is rejected.
Native replay requires matching provenance, scope, semantic state and delivery
conditions, and cannot restore intentionally removed fields.

Streaming state belongs to one flow. Failed frames do not commit state or
delivery positions. A terminal must be observed, not fabricated from EOF.
Declared usage snapshots, tool fragments and protected continuation state keep
their distinct accounting and ownership rules.

## Configuration and evidence

The live catalog publishes package, spec, mapping, semantic and binding schemas,
the DSL operation catalog and generic conversion actions. It does not advertise
modules or the retired definition schema. Configuration objects are strictly
decoded, and authoring never installs executable code.

Every package supplies static examples of expected output and rejection.
Verification binds the package, compiler and sample identities; saving alone
does not activate a revision. Editor, Agent, preview, verification and actual
forwarding share this contract. Full fixtures live under
`backend/protocol/testdata/packages` and the default source pairs under
`backend/protocol/builtin/packages`.

Schema 4 / DSL 2 custom revisions and drafts are migrated to schema 5 / DSL 3
rather than left untranslated: at startup the server migrates what is active or
stored, archives the original bytes in protocol history with reason
`dsl3_migrated`, and re-verifies each migrated revision before the active
pointer and affected bindings change (see [DSL 3](protocol-dsl3.en.md)). A
revision that cannot migrate stays unavailable with diagnostics; a failed draft
is kept but read-only in the editor. The retired Definition/Module format is not
imported. There is no runtime fallback: the old engine has been deleted, and the
new engine was never compared with it byte for byte.
