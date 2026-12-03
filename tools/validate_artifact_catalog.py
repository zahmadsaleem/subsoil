# /// script
# requires-python = ">=3.11"
# dependencies = ["jsonschema[format-nongpl]>=4.22,<5"]
# ///
"""Validate the checked-in v1 catalog examples against their offline fixture store."""

import hashlib
import json
import math
import sys
from datetime import datetime
from pathlib import Path

from jsonschema import Draft202012Validator, ValidationError
from referencing import Registry, Resource

CATALOG = Path(__file__).resolve().parents[1] / "docs/artifact-catalog"
FIXTURES = CATALOG / "fixtures"
ORIGIN = "https://registry.example.org"
MANIFEST_TYPE = "application/vnd.oci.image.manifest.v1+json"
EMPTY_TYPE = "application/vnd.oci.empty.v1+json"
STEP = "application/x-step"
ISSUED_TYPE = "application/vnd.subsoil.file.v1"
OPENING_TYPE = "application/vnd.subsoil.opening-reservations.v1"
FIRE_TYPE = "application/vnd.subsoil.fire-design.v1"
ROLE = "dev.subsoil.role"


def require(condition, message):
    if not condition:
        raise ValueError(message)


def digest(raw):
    return "sha256:" + hashlib.sha256(raw).hexdigest()


def descriptor(raw, media_type):
    return {"mediaType": media_type, "digest": digest(raw), "size": len(raw)}


def check_descriptor(entry, raw, media_type):
    for key, expected in descriptor(raw, media_type).items():
        require(entry.get(key) == expected, f"Descriptor {key} must be {expected!r}")


def validators():
    schemas = {}
    registry = Registry()
    for path in sorted((CATALOG / "schemas").glob("*.schema.json")):
        schema = json.loads(path.read_bytes())
        Draft202012Validator.check_schema(schema)
        schemas[path.name.removesuffix(".schema.json")] = schema
        registry = registry.with_resource(schema["$id"], Resource.from_contents(schema))
    return {
        name: Draft202012Validator(schema, registry=registry, format_checker=Draft202012Validator.FORMAT_CHECKER)
        for name, schema in schemas.items()
    }


def load_manifests(blobs):
    manifests = {}
    directory = FIXTURES / "manifests"
    for path in sorted(directory.rglob("*.json")):
        raw = path.read_bytes()
        repository = path.relative_to(directory).parent.as_posix()
        manifest = json.loads(raw)
        require(manifest.get("schemaVersion") == 2, f"{path.name}: expected OCI schemaVersion 2")
        require(manifest.get("mediaType") == MANIFEST_TYPE, f"{path.name}: expected OCI image manifest")
        check_descriptor(manifest["config"], b"{}", EMPTY_TYPE)
        for entry in [manifest["config"], *manifest["layers"]]:
            blob = blobs.get(entry["digest"])
            require(blob is not None, f"{path.name}: missing blob {entry['digest']}")
            require(type(entry["size"]) is int and entry["size"] == len(blob), f"{path.name}: wrong blob size")
            require(isinstance(entry.get("mediaType"), str) and "/" in entry["mediaType"], f"{path.name}: missing media type")
        manifests[ORIGIN, repository, digest(raw)] = (raw, manifest)
    return manifests


def location(reference):
    return reference["registry"], reference["repository"], reference["manifestDigest"]


def select_ifc(source, manifest):
    layers = manifest["layers"]
    matches = [
        index for index, layer in enumerate(layers)
        if layer["mediaType"] == STEP and layer["digest"] == source["ifcLayerDigest"]
    ]
    if "layerIndex" in source:
        index = source["layerIndex"]
        require(index in matches, "Selected layer index does not match the IFC digest and media type")
    else:
        require(len(matches) == 1, "Source IFC must resolve to one layer or supply a matching layer index")
        index = matches[0]
    return index, layers[index]


def layers_with_roles(manifest):
    layers = {}
    roles = {"result", "reference"}
    if manifest["artifactType"] == FIRE_TYPE:
        roles.update(("metadata", "editable-state"))
    for entry in manifest["layers"]:
        role = entry.get("annotations", {}).get(ROLE)
        require(isinstance(role, str) and bool(role.strip()), "Every result package layer needs a role")
        if role not in roles:
            continue
        require(role not in layers, f"Duplicate layer role {role!r}")
        layers[role] = entry
    return layers


def payload_layer(layers, role, media_type, blobs):
    entry = layers[role]
    require(entry["mediaType"] == media_type, f"Role {role!r} requires {media_type}")
    return json.loads(blobs[entry["digest"]])


def verify_source(result_location, manifest, source, layers, manifests):
    copy = layers.get("reference")
    if source["kind"] == "local":
        require("subject" not in manifest, "A local IFC has no manifest subject")
        require(copy is not None, "Local source requires an included reference layer")
        source_digest = source["ifcDigest"]
        source_identity = None
    else:
        source_location = location(source)
        require(source_location in manifests, f"Unresolvable issued IFC {source_location}")
        raw, issued = manifests[source_location]
        index, entry = select_ifc(source, issued)
        source_digest = entry["digest"]
        source_identity = (*source_location, index)
        if result_location[:2] == source_location[:2]:
            check_descriptor(manifest["subject"], raw, MANIFEST_TYPE)
        else:
            require("subject" not in manifest, "Cross-repository provenance belongs in the Source IFC Reference")
    if copy:
        require(copy["mediaType"] == STEP and copy["digest"] == source_digest,
                "Reference layer must contain the unchanged source IFC")
    return source_identity, source_digest


def verify_rotation(values):
    require(math.isclose(math.hypot(*values), 1, rel_tol=0, abs_tol=1e-6), "Expected a unit quaternion")


def when(value):
    return datetime.fromisoformat(value.replace("Z", "+00:00").replace("z", "+00:00"))


def verify_openings(payload):
    rows = payload["reservations"]
    require(len({row["id"] for row in rows}) == len(rows), "Reservation IDs must be unique")
    for row in rows:
        verify_rotation(row["geometry"]["rotation"])
        if "submittedAt" in row:
            require(when(row["author"]["at"]) <= when(row["submittedAt"]), "Submission precedes authorship")
        if "review" in row:
            review = row["review"]
            require(when(row["submittedAt"]) <= when(review["by"]["at"]), "Review precedes submission")
            if "proposedGeometry" in review:
                verify_rotation(review["proposedGeometry"]["rotation"])


def verify_fire(payload, layers, source_digest):
    result = layers["result"]
    require(result["mediaType"] == STEP and result["digest"] == payload["coordinationIfc"]["ifcLayerDigest"],
            "The coordination IFC reference must point to the result IFC layer")
    require(result["digest"] != source_digest, "The generated IFC must have a distinct digest")
    verify_rotation(payload["coordinationIfc"]["resultToSource"]["rotation"])
    ids = [item["resultGlobalId"] for item in payload["elements"]]
    require(len(set(ids)) == len(ids), "Fire result GlobalIds must be unique")


def verify_revisions(outputs):
    for artifact_type, revision in outputs.values():
        if "previous" not in revision:
            continue
        previous = location(revision["previous"])
        require(previous in outputs, f"Unresolvable previous output revision {previous}")
        previous_type, previous_revision = outputs[previous]
        require(previous_type == artifact_type and previous_revision["seriesId"] == revision["seriesId"],
                "Previous revision belongs to a different output series")
        require(previous_revision["number"] == revision["number"] - 1, "Invalid previous revision number")


def expect_failure(check):
    try:
        check()
    except (ValidationError, ValueError):
        return
    raise ValueError("Invalid example unexpectedly passed validation")


def verify_source_edge_cases(schemas, manifest, opening_source):
    schema = schemas["source-ifc-reference-v1"]
    local = {"version": 1, "kind": "local", "ifcDigest": opening_source["ifcLayerDigest"]}
    schema.validate(local)
    expect_failure(lambda: schema.validate({**local, "manifestDigest": opening_source["manifestDigest"]}))
    _, reference = select_ifc(opening_source, manifest)
    local_result = location(opening_source)
    verify_source(local_result, {}, local, {"reference": reference}, {})
    expect_failure(lambda: verify_source(local_result, {}, local, {}, {}))
    expect_failure(lambda: select_ifc({**opening_source, "layerIndex": 10}, manifest))
    without_index = {key: value for key, value in opening_source.items() if key != "layerIndex"}
    select_ifc(without_index, manifest)
    duplicate = {**manifest, "layers": manifest["layers"] * 2}
    expect_failure(lambda: select_ifc(without_index, duplicate))
    select_ifc({**opening_source, "layerIndex": 1}, duplicate)

    later_manifest = {**manifest, "annotations": {"org.opencontainers.image.title": "Architectural v13"}}
    later_bytes = json.dumps(later_manifest).encode()
    changed_issue = {**opening_source, "manifestDigest": digest(later_bytes)}
    _, layer = select_ifc(changed_issue, later_manifest)
    require(layer["digest"] == opening_source["ifcLayerDigest"] and location(changed_issue) != location(opening_source),
            "Equal IFC bytes must keep distinct source issue identities")


def main():
    schemas = validators()
    raw_blobs = [path.read_bytes() for path in sorted((FIXTURES / "blobs").iterdir())]
    blobs = {digest(raw): raw for raw in raw_blobs}
    manifests = load_manifests(blobs)
    outputs, sources = {}, {}
    opening_source = None
    for result_location, (_, manifest) in manifests.items():
        artifact_type = manifest["artifactType"]
        if artifact_type == ISSUED_TYPE:
            continue
        layers = layers_with_roles(manifest)
        if artifact_type == OPENING_TYPE:
            payload = payload_layer(layers, "result", OPENING_TYPE + "+json", blobs)
            schemas["opening-reservations-v1"].validate(payload)
            verify_openings(payload)
            opening_source = payload["source"]
        else:
            require(artifact_type == FIRE_TYPE, f"Unexpected artifact type {artifact_type!r}")
            payload = payload_layer(layers, "metadata", FIRE_TYPE + "+json", blobs)
            schemas["fire-design-v1"].validate(payload)
        identity, source_digest = verify_source(result_location, manifest, payload["source"], layers, manifests)
        if artifact_type == FIRE_TYPE:
            verify_fire(payload, layers, source_digest)
        sources[artifact_type] = identity
        outputs[result_location] = (artifact_type, payload["revision"])
    require(sources[OPENING_TYPE] is not None and sources[OPENING_TYPE] == sources[FIRE_TYPE],
            "Both result fixtures must resolve to the same issued IFC layer")
    verify_revisions(outputs)
    verify_source_edge_cases(schemas, manifests[location(opening_source)][1], opening_source)
    print(f"Validated {len(schemas)} JSON Schemas, {len(manifests)} OCI manifests, and {len(blobs)} blobs.")
    print("Both results resolve to the same immutable issue and IFC layer.")
    print("Checked subject and reference descriptors, local-only schema, ambiguous selection, and equal-bytes distinct issues.")


if __name__ == "__main__":
    try:
        main()
    except (KeyError, TypeError, ValueError, ValidationError) as error:
        print(f"Artifact catalog validation failed: {error}", file=sys.stderr)
        sys.exit(1)
