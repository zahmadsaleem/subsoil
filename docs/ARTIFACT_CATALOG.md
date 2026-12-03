# Subsoil artifact catalog v1

This draft defines two producer-independent result packages for work based on an
issued IFC. A viewer can read an opening reservation or a fire coordination
result without opening the original authoring app. Each result keeps its own
revision history and identifies the exact issue and IFC file used for that
revision.

## Package and file types

Both profiles use an OCI image manifest with `schemaVersion: 2` and manifest
`mediaType: application/vnd.oci.image.manifest.v1+json`. The top-level
`artifactType` selects the package profile. Each layer's `mediaType` describes
its bytes, and the descriptor annotation `dev.subsoil.role` describes the
file's purpose in the package. The config uses the OCI empty descriptor for the
two bytes `{}`. The examples use `org.opencontainers.image.title` for the
package title and file names. Readers use the role and media type to find
files, independent of title or layer order.
[OCI Image Manifest](https://github.com/opencontainers/image-spec/blob/v1.1.1/manifest.md) ·
[OCI descriptors](https://github.com/opencontainers/image-spec/blob/v1.1.1/descriptor.md)

| Package `artifactType` | Layer role | Layer `mediaType` | Count |
| --- | --- | --- | --- |
| `application/vnd.subsoil.opening-reservations.v1` | `result` | `application/vnd.subsoil.opening-reservations.v1+json` | One |
| | `reference` | `application/x-step` | Zero or one for an OCI source, one for a local source |
| `application/vnd.subsoil.fire-design.v1` | `metadata` | `application/vnd.subsoil.fire-design.v1+json` | One |
| | `result` | `application/x-step` | One generated fire coordination IFC |
| | `reference` | `application/x-step` | Zero or one for an OCI source, one for a local source |
| | `editable-state` | Producer-specific, for example `application/vnd.fire-expert.project.v1+json` | Zero or one |

Each layer has one role. Readers may skip layers with unknown roles. Extension
layers contain only data that readers can skip. A missing required role, a
duplicate role the profile defines, or an unsupported media type for a required
role makes the package unusable as that profile. An independent viewer can
ignore the editable-state layer.

The Subsoil vendor names above are draft names. `application/x-step` is the
current IFC label used by the apps and this profile. IANA registers
`model/step` for STEP product models, with the specific EXPRESS schema
identified in the file header. Coordinate any adoption for IFC separately
across publishers, readers and CDE capabilities. [IANA registration for model/step](https://www.iana.org/assignments/media-types/model/step)

## Source IFC Reference

Both JSON payloads use the [Source IFC Reference v1 schema](artifact-catalog/schemas/source-ifc-reference-v1.schema.json).
Every reference has `version: 1` and one of these forms.

| `kind` | Fields | Meaning |
| --- | --- | --- |
| `oci` | `registry`, `repository`, `manifestDigest`, `ifcLayerDigest`, optional `layerIndex` | The exact issue and IFC descriptor used |
| `local` | `ifcDigest` | A file opened locally, with no known issue |

`registry` is the configured HTTP(S) origin in canonical URL form, with no
trailing slash, credentials, path, query, fragment, or default port. Use HTTPS
for hosted connections. `repository` is the OCI repository name. Digests in
v1 are lowercase `sha256:` digests of raw bytes. Producers take the origin,
repository and manifest digest from the verified handoff and capture the file
descriptor from the pinned manifest. Readers verify the original manifest
bytes by digest, then verify the selected IFC's media type, digest and size.
Use configured registry connections and their own authorization when resolving
references. [Browser handoff](ARCHITECTURE.md#browser-handoff)

When the handoff selects `?layer=N`, write `layerIndex: N`. The index is
zero-based in the original manifest's complete `layers` array, and must match
the stored IFC digest and media type. Without an index, exactly one eligible
layer must have that digest. If two eligible descriptors in the issue carry
the same digest, a producer must record the index. Older incoming handoffs
that pin the issue alone can still be used once the exact IFC has been
selected and verified.

The tuple of origin, repository and manifest digest identifies the issue.
The layer digest verifies byte equality, and a resolved index distinguishes
repeated descriptors within an issue. An optional `reference` layer contains
the original IFC byte for byte. Its digest must match the source reference
and its size must match the bytes. It can make a result portable when project
policy permits redistributing the model. A copied IFC remains associated with
the original issue recorded in the payload. For local work, the included
reference file provides the input for a portable export. A later revision may
pin an issue after the user confirms it and the publisher verifies the IFC
bytes against that issue.

### Output revisions

Both payloads require a `revision` with a stable UUID `seriesId`, a positive
integer `number` and publication attribution. Revision 1 starts a series.
Every subsequent revision points to the preceding output by origin,
repository and manifest digest in `previous`. The preceding output has the
same artifact type and series ID, and its number is one lower. Two branches
may have the same number. An output's own manifest digest identifies the exact
revision. Keep the original source reference on each output and update it
only when that output was actually based on a different input. A reservation
can have a workflow number that differs from the package revision number.
[Shared revision schema](artifact-catalog/schemas/common-v1.schema.json)

Attribution consists of a display label and an RFC 3339 timestamp with an
explicit offset, plus an optional stable actor ID qualified by its system.
Treat attribution as a statement made by the publisher. Authorization,
signatures and approval requirements depend on the project.

## Opening reservations

The [opening reservations schema](artifact-catalog/schemas/opening-reservations-v1.schema.json)
requires the source, output revision, title, frame and list of reservations.
Each reservation has a stable ID unique within the series, one host IFC
GlobalId, geometry, a positive workflow number, a status and the author of
that workflow revision. An optional service GlobalId points to an element in
the same IFC. A description can identify the purpose of the reservation.
The current snapshot can contain zero reservations.
[IFC GlobalId](https://standards.buildingsmart.org/IFC/RELEASE/IFC4_3/HTML/lexical/IfcGloballyUniqueId.htm)

All geometry is relative to the World Coordinate System of the three-dimensional
top-level `IfcGeometricRepresentationContext` named by `contextStepId`. Step
ID 4 means entity `#4` in the exact IFC bytes. Resolve the IFC placement chains
in that context, then convert between the IFC length unit and the payload's
`lengthUnit` (`m` or `mm`). A reader uses the same frame for overlay and
picking. Map conversion or viewer-centering offsets are outside this frame.

A box uses full width along local X, full height along local Y and full depth
along local Z. A cylinder uses its full diameter in the local XY plane and
full depth along its local Z axis. Both are centered on `center` and use a
right-handed active unit quaternion `[x, y, z, w]` rotating shape-local axes
into the named model frame. The quaternion norm must be within 0.000001 of
one. These solids describe requested openings. The host IFC remains
as issued.

Increment the reservation's workflow number when the author changes the
geometry or resubmits after a decision. A decision attaches to the current
number. `draft` has author attribution. `pending-review` also has a
submission time. `changes-requested`, `approved` and `rejected` include the
submission time and a reviewer with the decision time. Reviews may include a
note, and a request for changes may supply proposed geometry in the same
frame. Authorship, submission and review times occur in that order. To see
older states, follow the output revisions that captured them.

## Fire design

The [fire design schema](artifact-catalog/schemas/fire-design-v1.schema.json)
requires a title, source, output revision, coordination status, generated IFC
reference and element list. The required `result` IFC contains fire
coordination geometry, such as separation markers, fire volumes and egress
routes, with any spatial hierarchy needed to view it. The unchanged
architectural IFC is available through the source reference or its optional
`reference` copy. The generated IFC is a distinct file for viewing alongside
the source and has its own GlobalIds and byte digest. An optional design
basis records the standard and edition identified by the publisher.

`coordinationIfc.ifcLayerDigest` must match the generated IFC descriptor.
`sourceContextStepId` and `resultContextStepId` select the top-level 3D model
context in each exact IFC. To overlay the result, resolve placements in each
model frame and convert both models' project length units to metres. Rotate
each result point into the source frame with the same quaternion convention
as opening reservations, then add `translationMetres`. Use the identity
quaternion and zero translation when the model frames already coincide.
Coordinate systems that require scaling beyond IFC unit conversion or a
non-rigid transform are outside this profile.

Each metadata element names one unique generated IFC GlobalId and a
coordination kind. It can include source IFC GlobalIds, a fire-resistance
label and a description. A source GlobalId points to a relevant source
element, such as the wall underlying a separation marker. The list can be
empty. The `draft`, `for-review` and `issued` values describe the
coordination package's status. Independent viewers use these records and the
fire IFC for inspection. An app may need its own optional editable-state
layer to reopen a project for editing.

## Finding related work

For an OCI source, a result published in the same registry and repository
includes a `subject` descriptor for the source manifest. Its digest, size and
media type describe the manifest bytes. In other repositories, and for local
sources, omit `subject`. Cross-repository provenance travels in the payload.
Copying the source blob to a destination does not change where the issued
version came from.

A same-repository reader can query
`/v2/<repository>/referrers/<source manifest digest>` and use the OCI
referrers tag fallback when the API is unavailable. It filters candidates by
`artifactType`, verifies each result and checks its payload's source issue and
selected file. A subject points to the whole issue, so a release with several
IFC files still needs that payload check. For other repositories, a CDE can
index readable result payloads by source issue and selected layer at
publication or during an authorized scan. It must respect access to both the
result and its source when showing links.
[OCI Distribution referrers discovery and fallback](https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md#listing-referrers)

A CDE can resolve the source issue to a display label such as **Based on
Architectural v12**. If its own version history says Architectural v13 is a
newer issue of that file, it can offer **Check against v13**. Identical bytes
across two issues do not move the recorded provenance. Readers with access
to the payload alone can display the declared reference and show that the
source could not be verified. For local work, show **Local IFC** until a
revision records an issued source.

## Compatibility and rollout

Register the exact package `artifactType` for shared result readers. For a
file-only launch, use the exact layer media type and respect the file index
in the pinned manifest. Advertise edit capability only when an app can
interpret the package and save a valid revision. Unknown package versions
can remain downloadable as files. The schemas use closed objects, and a
change to required fields, accepted payload vocabulary, geometry semantics or
layer roles needs a new profile version. Separate schema versions may share a
manifest media type. Bundle the checked-in JSON Schemas when validating
offline. Their identifiers resolve references within the schema set.
[App registration](ARCHITECTURE.md#app-registration) ·
[JSON Schema 2020-12](https://json-schema.org/draft/2020-12)

Keep the established app packages readable and publish them in their existing
formats during rollout. Opening Maniac's
`application/vnd.opening-maniac.project.v1` carries its unchanged IFC and
`application/vnd.opening-maniac.reservations.v1+json`. Fire Expert's
`application/vnd.fire-expert.project.v1` carries the generated IFC
(`application/x-step`), editable project JSON
(`application/vnd.fire-expert.project.v1+json`) and original reference IFC
(`application/vnd.fire-expert.reference-ifc.v1`). Existing readers match
these types exactly. Add reading support for the new profiles before publishing
them, and use separate manifests and publication names if both formats are
needed for the same release. They can reuse unchanged blobs. Only migrate
legacy packets to an issued-source reference when the exact issue can be
established independently of the legacy file checksum or app parent digest.

## Examples and validation

| Manifest | Repository | Payload |
| --- | --- | --- |
| [Architectural v12](artifact-catalog/fixtures/manifests/riverside/architecture/architectural-v12.json) | `riverside/architecture` | [Architectural IFC](artifact-catalog/fixtures/blobs/architectural.ifc) |
| [Opening reservations](artifact-catalog/fixtures/manifests/riverside/architecture/opening-reservations-v1.json) | `riverside/architecture` | [Approved reservation through Wall A](artifact-catalog/fixtures/blobs/opening-reservations.json) |
| [Fire design](artifact-catalog/fixtures/manifests/riverside/fire/fire-design-v1.json) | `riverside/fire` | [Coordination metadata](artifact-catalog/fixtures/blobs/fire-design.json) and [fire coordination IFC](artifact-catalog/fixtures/blobs/fire-coordination.ifc) |

The examples share the fixture origin `https://registry.example.org`.
Opening reservations uses a subject to point to Architectural v12. Fire
design uses a cross-repository source reference and includes a copy of the
architectural IFC. Both results resolve to layer 0 of the same manifest.
The sample IFCs have one wall or separation marker each.

Run from the repository root. Validation uses the local schema and fixture
files. The first run may install the Python validator dependency.

```sh
uv run --script tools/validate_artifact_catalog.py
```

The validator checks schema and payload conformance, timestamps, geometry
rotations, manifest and blob descriptor bytes, the subject and copied source,
and resolution of both results to the same issue and layer. It also checks
local references, ambiguous layer selection and the case where two issues
contain identical IFC bytes.
