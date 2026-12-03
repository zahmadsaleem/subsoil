# /// script
# requires-python = ">=3.11"
# dependencies = ["jsonschema[format-nongpl]>=4.22,<5", "cryptography>=43"]
# ///
"""Validate the checked-in v1 catalog examples against their offline fixture store."""

import argparse
import base64
import hashlib
import json
import math
import sys
from datetime import datetime
from pathlib import Path

from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey, Ed25519PublicKey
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
APPROVAL_TYPE = "application/vnd.subsoil.information-decision.v1"
DECISION_PREDICATE = "https://subsoil.dev/predicates/information-decision/v1"
DSSE_TYPE = "application/vnd.in-toto.information-decision+dsse"
STATEMENT_TYPE = "https://in-toto.io/Statement/v1"
STATEMENT_MEDIA = "application/vnd.in-toto+json"
ROLE = "dev.subsoil.role"
ARCHITECTURE_REPOSITORY = "riverside/architecture"
APPROVAL_MANIFESTS = FIXTURES / "manifests" / ARCHITECTURE_REPOSITORY
APPROVAL_STATEMENT = FIXTURES / "attestations/architectural-v12-sharing.statement.json"
APPROVAL_ENVELOPE = FIXTURES / "blobs/architectural-v12-sharing.dsse.json"
APPROVAL_SETTINGS = FIXTURES / "settings/riverside.approval-policies.example.json"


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


def manifest_url(registry, repository, fingerprint):
    return f"{registry}/v2/{repository}/manifests/{fingerprint}"


def encode_json(value):
    return (json.dumps(value, indent=2) + "\n").encode("utf-8")


def encode_base64(raw):
    return base64.b64encode(raw).decode("ascii")


def decode_base64(value):
    raw = value.encode("ascii")
    return base64.b64decode(raw + b"=" * (-len(raw) % 4), altchars=b"-_", validate=True)


def pae(payload_type, payload):
    media = payload_type.encode("utf-8")
    return b" ".join((b"DSSEv1", str(len(media)).encode(), media, str(len(payload)).encode(), payload))


def write_approval_fixture():
    # This published seed is intentionally reproducible and is only for tests.
    seed = hashlib.sha256(b"Subsoil catalog test-only information decision signer v1").digest()
    key = Ed25519PrivateKey.from_private_bytes(seed)
    issue = (APPROVAL_MANIFESTS / "architectural-v12.json").read_bytes()
    subject = descriptor(issue, MANIFEST_TYPE)
    statement = {
        "_type": STATEMENT_TYPE,
        "subject": [{
            "name": manifest_url(ORIGIN, ARCHITECTURE_REPOSITORY, subject["digest"]),
            "digest": {"sha256": subject["digest"].removeprefix("sha256:")},
        }],
        "predicateType": DECISION_PREDICATE,
        "predicate": {
            "project": "riverside",
            "registry": ORIGIN,
            "repository": ARCHITECTURE_REPOSITORY,
            "gate": "sharing-review",
            "purpose": "sharing",
            "decision": "approved",
            "actor": {
                "issuer": "https://auth.example.org/realms/riverside",
                "subject": "f7925817-5190-43aa-8082-63994ba13092",
                "role": "information-manager",
                "displayName": "Morgan Lee",
            },
            "decidedAt": "2026-12-03T13:45:00Z",
            "policy": {"id": "riverside-information-sharing", "version": "1"},
        },
    }
    payload = encode_json(statement)
    envelope = encode_json({
        "payloadType": STATEMENT_MEDIA,
        "payload": encode_base64(payload),
        "signatures": [{
            "keyid": "subsoil-catalog-test-ed25519",
            "sig": encode_base64(key.sign(pae(STATEMENT_MEDIA, payload))),
        }],
    })
    manifest = {
        "schemaVersion": 2,
        "mediaType": MANIFEST_TYPE,
        "artifactType": APPROVAL_TYPE,
        "config": descriptor(b"{}", EMPTY_TYPE),
        "subject": subject,
        "layers": [{
            **descriptor(envelope, DSSE_TYPE),
            "annotations": {ROLE: "attestation", "org.opencontainers.image.title": APPROVAL_ENVELOPE.name},
        }],
        "annotations": {"org.opencontainers.image.title": "Architectural v12 · Approved for sharing"},
    }
    APPROVAL_STATEMENT.write_bytes(payload)
    APPROVAL_ENVELOPE.write_bytes(envelope)
    (APPROVAL_MANIFESTS / "architectural-v12-approved-for-sharing.json").write_bytes(encode_json(manifest))


def verify_envelope(envelope, trusted_signers):
    payload_type = envelope["payloadType"]
    require(payload_type == STATEMENT_MEDIA, "Unexpected DSSE payload type")
    payload = decode_base64(envelope["payload"])
    signed = pae(payload_type, payload)
    signatures = [decode_base64(entry["sig"]) for entry in envelope["signatures"]]
    verified = set()
    for signer in trusted_signers:
        require(signer["algorithm"] == "ed25519", "Unsupported signer algorithm")
        key = Ed25519PublicKey.from_public_bytes(decode_base64(signer["public_key"]))
        for signature in signatures:
            try:
                key.verify(signature, signed)
            except InvalidSignature:
                continue
            verified.add(signer["id"])
            break
    require(verified, "DSSE signature did not verify with a trusted key")
    return payload, verified


def verify_statement_subject(statement, registry, repository, fingerprint):
    require(statement["_type"] == STATEMENT_TYPE, "Expected in-toto Statement v1")
    expected = {
        "name": manifest_url(registry, repository, fingerprint),
        "digest": {"sha256": fingerprint.removeprefix("sha256:")},
    }
    require(statement["subject"] == [expected], "Signed subject differs from the OCI subject")


def verify_approval_policy(statement, policy, verified):
    predicate = statement["predicate"]
    require(statement["predicateType"] in policy["predicate_types"], "Approval predicate type is not trusted")
    for field in ("project", "registry", "repository"):
        require(predicate[field] == policy[field], f"Approval does not match the policy's {field}")
    require(predicate["policy"] == {"id": policy["id"], "version": policy["version"]},
            "Approval does not match the policy version")
    gates = [entry for entry in policy["gates"] if entry["id"] == predicate["gate"]]
    require(len(gates) == 1, "Approval gate is not configured")
    gate = gates[0]
    actor = predicate["actor"]
    require(predicate["purpose"] == gate["purpose"] and predicate["decision"] in gate["decisions"],
            "Approval purpose or decision is not allowed for the gate")
    require(actor["issuer"] in gate["actor_issuers"] and actor["role"] in gate["reviewer_roles"],
            "Reviewer identity provider or role is not authorized for the gate")
    require(verified.intersection(gate["signer_ids"]), "Verified signer is not authorized for the gate")


def verify_approval(schemas, result_location, manifest, source_identity, manifests, blobs):
    source_location = source_identity[:3]
    require(result_location[:2] == source_location[:2], "Approval must be in the source repository")
    source_bytes, source_manifest = manifests[source_location]
    require(source_manifest["artifactType"] == ISSUED_TYPE, "Approval fixture must refer to an issued file")
    check_descriptor(manifest["subject"], source_bytes, MANIFEST_TYPE)
    require(len(manifest["layers"]) == 1, "Approval must carry one DSSE layer")
    layer = manifest["layers"][0]
    require(layer["annotations"][ROLE] == "attestation", "Expected the attestation layer role")
    raw = blobs[layer["digest"]]
    check_descriptor(layer, raw, DSSE_TYPE)
    policies = json.loads(APPROVAL_SETTINGS.read_bytes())["approval_policies"]
    matching_policies = [
        entry for entry in policies
        if (entry["project"], entry["registry"], entry["repository"]) == ("riverside", *source_location[:2])
    ]
    require(len(matching_policies) == 1, "Expected one Riverside policy for the source repository")
    policy = matching_policies[0]
    envelope = json.loads(raw)
    payload, signer_ids = verify_envelope(envelope, policy["trusted_signers"])
    statement = json.loads(payload)
    require(statement["predicateType"] == DECISION_PREDICATE, "Unexpected Information Decision predicate type")
    schemas["information-decision-v1"].validate(statement["predicate"])
    verify_statement_subject(statement, *source_location)
    verify_approval_policy(statement, policy, signer_ids)
    require(payload == APPROVAL_STATEMENT.read_bytes(), "Readable Statement differs from the signed bytes")
    require(statement["predicate"]["decision"] == "approved", "Expected an approved sharing decision")

    tampered = {**envelope, "payload": encode_base64(payload + b" ")}
    expect_failure(lambda: verify_envelope(tampered, policy["trusted_signers"]))
    wrong_subject = {**manifest["subject"], "digest": digest(b"another issue")}
    expect_failure(lambda: check_descriptor(wrong_subject, source_bytes, MANIFEST_TYPE))
    expect_failure(lambda: verify_statement_subject(statement, *source_location[:2], digest(b"another issue")))
    altered_gate = {**policy["gates"][0], "reviewer_roles": ["another-role"]}
    expect_failure(lambda: verify_approval_policy(statement, {**policy, "gates": [altered_gate]}, signer_ids))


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
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--write-approval-fixture", action="store_true", help="regenerate the test-only approval fixture")
    if parser.parse_args().write_approval_fixture:
        write_approval_fixture()
    schemas = validators()
    raw_blobs = [path.read_bytes() for path in sorted((FIXTURES / "blobs").iterdir())]
    blobs = {digest(raw): raw for raw in raw_blobs}
    manifests = load_manifests(blobs)
    outputs, sources = {}, {}
    opening_source = None
    approvals = []
    for result_location, (_, manifest) in manifests.items():
        artifact_type = manifest["artifactType"]
        if artifact_type == ISSUED_TYPE:
            continue
        if artifact_type == APPROVAL_TYPE:
            approvals.append((result_location, manifest))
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
    require(len(approvals) == 1, "Expected one approval fixture")
    approval_location, approval_manifest = approvals[0]
    verify_approval(schemas, approval_location, approval_manifest, sources[OPENING_TYPE], manifests, blobs)
    print(f"Validated {len(schemas)} JSON Schemas, {len(manifests)} OCI manifests, and {len(blobs)} blobs.")
    print("Both results resolve to the same immutable issue and IFC layer.")
    print("Checked subject and reference descriptors, local-only schema, ambiguous selection, and equal-bytes distinct issues.")
    print("Verified the approval signature, both subject references, and example policy. Rejected tampering, a different subject, and an unauthorized role.")


if __name__ == "__main__":
    try:
        main()
    except (KeyError, TypeError, ValueError, ValidationError) as error:
        print(f"Artifact catalog validation failed: {error}", file=sys.stderr)
        sys.exit(1)
