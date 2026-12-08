# An open common data environment over OCI

A project team should be able to keep its files and versions under its own
control, then choose an independent tool for each task. An architect could
open an issued IFC model from their organization's CDE in a viewer. A
validator could read that exact model and publish a report to a repository
the team has chosen. Each organization can operate its own registry or use
a hosting provider.

The proposal combines standard file delivery and authorization with a browser
handoff. A **handoff** tells an app which published file version to open and
whether the user chose **Open with…** or **Edit with…**. The app uses a
configured **connection** to the registry and its sign-in service. It can use
the same flow with several CDEs when it has a connection and permission for
each. Each app needs to understand the files it handles.

## Who does what

```mermaid
flowchart LR
    Person["Project team"] --> CDE["CDE"]
    CDE -->|Browse versions| Registry["OCI registry"]
    CDE -->|Open with| App["Independent app"]
    App <-->|Pull and push| Registry
    CDE -->|Sign in| Auth["Authorization service"]
    App -->|Request access| Auth
    Auth -.->|Issues trusted tokens| Registry
```

| Component | Responsibility |
| --- | --- |
| CDE | Organizes project files and versions and offers compatible apps for the selected version. |
| Registry | Stores manifests, blobs, and tags. Enforces repository access on every request. |
| Authorization service | Authenticates people and issues scoped tokens according to the owner's policy. |
| Application | Interprets the file, performs the work, and publishes the result to the user's chosen destination. |

A **release** is the exact collection of files described by one OCI manifest.
A single file can have releases, and a work package can release several
files together. The manifest **digest** identifies the exact release even if
a tag moves. A **folder** corresponds to an OCI repository, the address and
access boundary for a collection of versions. An **artifact type** identifies
the package format. The layer **media type** identifies the format of an
individual file.

## Open with and publish

```mermaid
sequenceDiagram
    actor User
    participant CDE as Source CDE
    participant Source as Source registry
    participant App
    participant Auth as Authorization service
    participant Destination as Destination registry
    User->>CDE: Select a version and choose Open with
    CDE->>Source: Read the selected manifest and resolve its digest
    CDE->>App: Open the launch URL with an oci-handoff/1 fragment
    App->>Auth: Sign in and request scoped registry access
    Auth-->>App: Issue a token for the allowed repository actions
    App->>Source: Pull the manifest by digest and fetch its file
    User->>App: Choose a destination and publish a new version
    App->>Destination: Upload missing blobs and publish the manifest
    Destination-->>App: Confirm publication and return the manifest digest
```

The **source** is the registry, repository, and digest of the selected
version. The **destination** is the registry and repository the user chooses
for publication. It can be the source repository, another repository, or a
registry operated by another organization. The app obtains permission for
the destination and the registry checks read and publish access separately.
The published version appears in the CDE that lists the destination folder.

## What implementations agree on

### Package format

Use an OCI image manifest with a top-level `artifactType` identifying the
package format. Document the files, formats, and relationships each type
expects so different apps can interpret it. For a single-file package, put
the file in one layer with its own media type and use the OCI empty config.
For a work package, put each file in its own layer. For example, Riverside's
coordination package includes an IFC, two PDFs, notes, and an image. Each
layer carries its file name and role. A new drawing changes the release
manifest and can reuse the other files' blobs.
Apps download the manifest and file blobs by digest and verify the received
bytes against the manifest digest and the blob descriptors. Live queries and
approved changes to a source system use the APIs supported by that system.
[OCI Image manifest](https://github.com/opencontainers/image-spec/blob/v1.1.1/manifest.md)
· [OCI Distribution](https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md)

The [artifact catalog v1 draft](ARTIFACT_CATALOG.md) defines two shared result
packages for an exact issued IFC.

### App registration

A workspace owner enters an app publisher’s domain and enables individual apps
from its discovery document at `https://<domain>/.well-known/appspecific/dev.subsoil.handoff.json`.
The domain and each app’s stable `id` identify the registration. The document
lists the app name, `oci-handoff/1` protocol, and exact launch and OAuth callback
paths on that origin. Subsoil verifies the document over HTTPS at registration
and when the workspace owner refreshes the domain. The local Compose demo
serves its own discovery document at `localhost:5173`.

An app’s `handles` match the package’s exact OCI manifest `artifactType`.
Its `file_handles` match the exact layer `mediaType` when the user selects a
file. Each entry specifies one or both of the `view` and `edit` intents.
Subsoil uses the last verified entries to list compatible actions. On a
successful refresh it updates the enabled apps and disables any the publisher
has withdrawn. Newly published apps appear when the user finds apps again.

Subsoil registers an OAuth client with exact callback URLs for each enabled
workspace app. The registry allows browser calls from enabled, verified
origins and the operator’s configured `registry_browser_origins`. It checks
the app’s token for repository and action permissions on every protected
request.

### Browser handoff

Append `#handoff=<encoded>` to the registered launch URL. The value is
unpadded base64url of the UTF-8 `oci-handoff/1` JSON message below. Pin the
source to the digest resolved for the selected version so a tag change
between app selection and launch leaves the input stable.

```json
{
  "protocol": "oci-handoff/1",
  "source": {
    "registry": "https://registry.example.org",
    "repository": "project/model",
    "digest": "sha256:32982f1d25a7c6d12f627c1fbc5d3d09df56514c3a24de7647bcc6808d6be214"
  },
  "intent": "edit"
}
```

The registry value is an origin without a trailing slash. The repository is
the OCI repository name. This protocol version uses a `sha256:` manifest
digest. `view` and `edit` describe the user's requested action. The registry
determines which operations their token permits. An optional `destination`
can suggest an object with `registry` and `repository`. The app checks it
against a configured connection and asks the user before publishing there.

The app treats the fragment as untrusted input. It validates the protocol,
source, and intent against a configured connection before making requests,
then clears the fragment. The CDE keeps its own credentials. The app obtains
access independently.

For an app registered to open an individual file, Subsoil adds `?layer=N`
to the launch URL before the handoff fragment. `N` is the zero-based position
in the pinned manifest's `layers` array. An app preserves that selection
through sign-in, fetches the manifest, and checks that the selected layer
exists and matches its declared file type and intent before fetching it by
digest. The `oci-handoff/1` fragment has the same fields for package and file
launches. The app can read the rest of the manifest for context and requests
registry access at repository scope.

### Starting from a first-party app

Opening Maniac and Fire Expert can send a person to
`/connect/opening-maniac` or `/connect/fire-expert` on their configured Subsoil
origin. Subsoil resumes that picker after sign-in or account verification.
The picker lists projects available to the account and the files or existing
app work it can open. A known project can be preselected with
`?project=riverside` or `?project=workspace`. In an empty workspace, the
person can add a sample IFC.

The same apps are available from a compatible file's **Edit with** action.
Subsoil uses the registered launch URL and the existing digest-pinned
handoff and layer index. It includes a `destination` object with `registry`
and `repository` when the account has write access to that repository.
When a user opens a previously published app package, its repository is
the candidate destination. The app confirms publication with the user
and obtains its own write grant.

Apps fetch their public OAuth metadata from
`GET /connect/{appID}/configuration` on the Subsoil origin configured in
the app. This endpoint takes no parameters, uses no session cookie,
and allows the configured app origin over CORS. A Fire Expert response
can look like this.

```json
{
  "registry": "https://registry.example.org",
  "issuer": "https://auth.example.org",
  "client_id": "subsoil-fire-expert",
  "redirect_uris": ["https://apps.subsoil.dev/fire-expert/registry-callback.html"],
  "project_repository": "project/model",
  "workspace": {
    "read_scope": "workspace:read",
    "write_scope": "workspace:write"
  }
}
```

The configured issuer grants the app a registry token through OAuth Code
with PKCE. Check the exact registered callback and the registry in the
handoff against the configuration. Request the repository's pull scope to
open a file and include push when the user chooses to publish. For a private
workspace, use the corresponding scopes in `workspace` and verify that
the returned repository grant matches the selected workspace. The project
scopes for Riverside are `repository:project/model:pull` and
`repository:project/model:push`, and grants depend on the account's project
roles. The registry checks the token on each request.

After publication, an app can link back to
`/connect/{appID}/published?repository=<repository>&digest=<manifest digest>`.
Subsoil checks that the account can read the exact version and opens it in
the project or workspace. The browser handoff and return link contain
version and destination references only.

### Access and publication

A browser app configures the issuer, public client ID, and callback for
each connection. It uses OpenID Connect discovery and OAuth Authorization
Code with PKCE S256, binds the handoff to OAuth `state`, and verifies the
issuer and state on return. It requests access for the registry origin as
the OAuth resource. Repository scopes grant `pull`, `push`, or both. The
digest selects content, and the grant applies at repository scope. The
registry or its trusted gateway validates the token's signature, issuer,
audience, and expiry before enforcing repository permissions. Native
clients can follow the registry's Distribution Bearer challenge. Browser
connections need the app's origin allowed at the token endpoint and registry,
including access to upload headers such as `Location`.
[OpenID Connect discovery](https://openid.net/specs/openid-connect-discovery-1_0.html)
· [RFC 7636](https://www.rfc-editor.org/rfc/rfc7636.html)
· [RFC 9207](https://www.rfc-editor.org/rfc/rfc9207.html)
· [RFC 8707](https://www.rfc-editor.org/rfc/rfc8707.html)
· [OAuth security BCP](https://www.rfc-editor.org/rfc/rfc9700.html)
· [Distribution token authentication](https://distribution.github.io/distribution/spec/auth/token/)

For a new version, upload missing blobs and put the output manifest under
a new tag. A successful manifest PUT completes publication. Use the output
digest to identify the exact version. For a report about an input version,
record the source registry, repository, and digest in the report's package.
When the input is available in the destination repository, an OCI `subject`
can also make the relationship discoverable through the Referrers API.

Keep credentials scoped to their registry. When the app writes to another
registry, it authorizes that connection separately. If access is denied,
tell the user which permission is needed. If a publication request times
out, check the destination tag and digest before retrying. A registry with
immutable version names needs to enforce that policy at the destination.

### Approving an issued version

A project can define approval gates for selected artifact types. The CDE
checks the reviewer's configured role and read access to the exact issue. It
then signs the decision with its Ed25519 key and publishes it through a
dedicated OAuth client. The signed record and OCI subject both
identify the issue by its manifest digest. The CDE verifies the record when
displaying the gate's status. Eligible versions start in WIP. Signed gate
records move them to Shared, Published or Archived. Each status applies to
one immutable issue. Repository grants continue to govern who can access
the files. [Information decisions](ARTIFACT_CATALOG.md#information-decisions)

Envoy verifies the registry JWT and passes the verified client and account
identity and the full body of each manifest `PUT` to Subsoil's private
authorization listener. Subsoil reserves the Information Decision artifact
type and its approval tags for the review service. Zot enforces the
repository grant. The authorization listener stays on the private network,
and the Compose stacks give Envoy a private network connection to Zot.
Envoy denies manifest writes if the authorization listener is unavailable.

## The Subsoil example

The Subsoil binary serves the CDE and its Fosite-based OAuth issuer. Zot
stores the files and enforces repository grants. Caddy terminates HTTPS and
routes requests to Subsoil or the registry gateway. Envoy validates tokens
and handles browser CORS in front of Zot.
The demo provisions a private repository per verified account, binds registered apps
to that workspace, and accepts browser apps on `http://localhost:5173`.
Start by [connecting an app](DEVELOPMENT.md) and publishing a new version in
that workspace. To check a connection to another registry, open a version
from one CDE and publish to a second CDE. Verify that the second CDE shows
the new digest and that publishing requires write access there.

An organization can also [run Subsoil locally](../README.md#try-it) or use
its own OCI registry, identity provider, and repository policy. Configure
the app with the registry origin, issuer, registered client and callback,
and the repository it can access. The same handoff identifies the source
version regardless of which organization operates the store.
