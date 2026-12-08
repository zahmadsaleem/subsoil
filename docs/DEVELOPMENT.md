# Connect an app

Use the starter editor to open a file from Subsoil and publish a new
version directly to Zot. The [architecture](ARCHITECTURE.md) describes
the handoff and standards for independent implementations.

## Try the starter editor

Docker Compose starts the [starter editor](../examples/editor/) at
`localhost:5173` alongside Subsoil.

1. Sign in to the [local CDE](http://localhost:5080/) with a verified account.
   Open **My workspace**, set it up if prompted, and select **Workspace apps**.
2. Find apps at `localhost:5173`, enable **Text editor**, and copy its app
   configuration. In **My workspace**, open `notes-v1` and choose **Edit with
   Text editor**. Paste the configuration into the editor and sign in.
3. Edit the text, publish `notes-v2`, and refresh Subsoil to see the new version.

## Connect your own app

In **Workspace apps**, choose **Open** on a built-in app to pick a file, or
choose **Add** on IFC-Lite to enable it for your workspace. The catalog shows
an app as **Unavailable** until Subsoil verifies it in its domain's discovery
document. IFC-Lite's listing is checked at startup and every 15 minutes.

To make your own app discoverable, serve a JSON document at
`https://<your-domain>/.well-known/appspecific/dev.subsoil.handoff.json`. Give
each app a stable lowercase ID, a display name, and exact launch and callback
paths on that domain. An app can include a plain-text `description` on one line
of up to 160 characters and an `icon_path` pointing to an image on its own
domain. The catalog uses the verified values when provided. Declare package
types, file types, or both. This example opens a whole work package or starts
at a selected PDF.

```json
{
  "version": 1,
  "apps": [
    {
      "id": "drawing-viewer",
      "name": "Drawing viewer",
      "description": "Open drawings and browse work packages.",
      "icon_path": "/drawing-viewer/icon.svg",
      "protocol": "oci-handoff/1",
      "launch_path": "/open",
      "callback_paths": ["/oauth/callback"],
      "handles": [
        {"artifact_type": "application/vnd.subsoil.demo.work-package.v1", "intents": ["view"]}
      ],
      "file_handles": [
        {"media_type": "application/pdf", "intents": ["view"]}
      ]
    }
  ]
}
```

In **Workspace apps**, enter the domain, select **Find apps**, then enable the
app you want. Select **Refresh domain** to pick up publisher changes for apps
you already enabled. For the workspace API, post `{"domain":"apps.example.org"}`
to `/workspaces/{workspace}/apps/discover`, then post the domain and selected
`app_id` to `/workspaces/{workspace}/apps`. Post the domain to
`/workspaces/{workspace}/apps/refresh` to refresh the enabled apps.

Use the issuer, registry origin, public client ID, and repository from **App
configuration**. Request `repository:<repository>:pull` to open files and
add `repository:<repository>:push` to publish. Send each action as a separate
OAuth scope and set `resource` to the registry origin. The starter editor
uses the equivalent `openid workspace:read` and `workspace:write` scopes.
Subsoil grants access only to the registered workspace.

### Open a work package

In **My workspace**, select **Add sample work package**. Enable **Package
viewer** from `localhost:5173` and copy its configuration. Open **Level 02
coordination** and choose **Open package with…** to browse the release, or
choose **Open with…** next to the drawing or checklist to start with that PDF.
Paste the app configuration and sign in to fetch the pinned manifest and
files directly from Zot.

### Publish the built-in app list

The built-in apps use the [same discovery document](../demo/apps/.well-known/appspecific/dev.subsoil.handoff.json).
Serve that document at `https://apps.subsoil.dev/.well-known/appspecific/dev.subsoil.handoff.json`
before deploying the hosted stack. The deployment verifies the published list
and passes it to the Subsoil binary, which also registers the OAuth clients. The `built_in_apps` configuration
pins the domain, approved app IDs, and OAuth callbacks. Additional trusted
browser origins can be set in `registry_browser_origins`.

## Try version status

In the local Compose demo, sign in as `writer` with `writer-demo-password`.
Open an IFC issue or the Riverside work package. In **Version status**,
open the **WIP** dropdown and choose **Shared**. A reviewer can move a
Shared version to **Published** or archive a version from any active
state. **Archived** is final and the files remain available under their
repository permissions. Readers see the status, reviewer and decision
time for the version they opened.

Set eligible package types and reviewer roles in the repository's
`approval_policies` entry. The
[demo settings](../demo/subsoil.json) show the fields. Set
`eligible_artifact_types` to the exact OCI artifact types and give each
gate an ID, purpose, title and reviewer roles. The `sharing`, `publishing`
and `archiving` purposes control the corresponding status changes. Use
one gate per status and assign its reviewer roles independently. The
demo settings give the writer the Riverside reviewer role. To assign project
permissions or reviewer roles, set `identity_roles` in the Subsoil configuration.
Use a verified email address as the key and list its repository scopes and
reviewer roles as values.

The `identity-state` volume holds accounts, app registrations, OAuth state,
and signing keys. Keep it with the Zot volume across restarts so workspaces
and signed approvals remain available. Hosted signup uses the configured SMTP
relay. Set `SUBSOIL_SMTP_HOST`, `SUBSOIL_SMTP_PORT`, and `SUBSOIL_SMTP_FROM` in
the hosted Compose environment, plus `SUBSOIL_SMTP_USER` and
`SUBSOIL_SMTP_PASSWORD` if the relay requires authentication.

## Prompt for a coding agent

```text
Build a browser app that opens and publishes files in a Subsoil workspace.
Publish its discovery document at /.well-known/appspecific/dev.subsoil.handoff.json
on its domain. Use the contract and starter editor at
https://github.com/zahmadsaleem/subsoil/blob/main/docs/ARCHITECTURE.md
and https://github.com/zahmadsaleem/subsoil/tree/main/examples/editor.
Use my workspace app configuration from the guide at
https://github.com/zahmadsaleem/subsoil/blob/main/docs/DEVELOPMENT.md.
Match OCI artifactType, open by digest, and publish a new tag directly to Zot.
Show the revision in Subsoil.
```
