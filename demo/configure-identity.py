"""Set up workspace clients in a new or existing Keycloak realm."""

import base64
import json
import os
from pathlib import Path
import secrets
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request


KEYCLOAK = "http://keycloak:8080"
REALM = "/admin/realms/subsoil"
REGISTRAR = "subsoil-registrar"
APPROVAL_CLIENT = "subsoil-approval"
DEMO_REVIEW_ROLE = "review:riverside:sharing"
BRANDING = {
    "displayName": "Subsoil", "displayNameHtml": "Subsoil",
    "loginTheme": "subsoil", "accountTheme": "subsoil",
}


def request(path, method="GET", data=None, token=None, form=False):
    headers = {"X-Forwarded-Proto": "https"}
    if token:
        headers["Authorization"] = "Bearer " + token
    body = None
    if data is not None:
        headers["Content-Type"] = (
            "application/x-www-form-urlencoded" if form else "application/json"
        )
        body = (urllib.parse.urlencode(data) if form else json.dumps(data)).encode()
    req = urllib.request.Request(KEYCLOAK + path, body, headers, method=method)
    with urllib.request.urlopen(req, timeout=10) as response:
        body = response.read()
        return json.loads(body) if body else None


def admin_login():
    for attempt in range(120):
        try:
            return request(
                "/realms/master/protocol/openid-connect/token", "POST",
                {
                    "grant_type": "password",
                    "client_id": "admin-cli",
                    "username": "admin",
                    "password": os.environ["KC_ADMIN_PASSWORD"],
                }, form=True,
            )["access_token"]
        except (OSError, urllib.error.HTTPError):
            if attempt == 119:
                raise
            time.sleep(1)


def write_identity(filename, data):
    directory = Path("/identity")
    with tempfile.NamedTemporaryFile(mode="w", dir=directory, delete=False) as temporary:
        json.dump(data, temporary)
    path = Path(temporary.name)
    path.chmod(0o400)
    os.chown(path, 65532, 65532)
    path.replace(directory / filename)


def configure_approval(admin, client, ensure_subject, settings, local_demo):
    policies = settings.get("approval_policies") or []
    registered = client(APPROVAL_CLIENT)
    if not policies:
        if registered and registered["enabled"]:
            admin("/clients/" + registered["id"], "PUT", {"enabled": False})
        return []

    reviewer_roles = sorted({
        role for policy in policies for gate in policy["gates"] for role in gate["reviewer_roles"]
    })
    push_scopes = sorted({"repository:" + policy["repository"] + ":push" for policy in policies})
    roles = {role["name"]: role for role in admin("/roles")}
    for name in reviewer_roles + push_scopes:
        if name not in roles:
            admin("/roles", "POST", {"name": name})
            roles[name] = admin("/roles/" + urllib.parse.quote(name, safe=""))
    if local_demo and DEMO_REVIEW_ROLE in reviewer_roles:
        writer, = admin("/users?username=writer&exact=true")
        admin("/users/" + writer["id"] + "/role-mappings/realm", "POST", [roles[DEMO_REVIEW_ROLE]])

    registration = {
        "clientId": APPROVAL_CLIENT, "protocol": "openid-connect",
        "enabled": True, "publicClient": False, "standardFlowEnabled": False,
        "directAccessGrantsEnabled": False, "implicitFlowEnabled": False,
        "serviceAccountsEnabled": True, "fullScopeAllowed": False,
        "redirectUris": [], "webOrigins": [],
        "defaultClientScopes": [], "optionalClientScopes": push_scopes,
    }
    if not registered:
        admin("/clients", "POST", registration)
        registered = client(APPROVAL_CLIENT)
    path = "/clients/" + registered["id"]
    admin(path, "PUT", registration)
    scopes = {scope["name"]: scope["id"] for scope in admin("/client-scopes")}
    for name in push_scopes:
        if name not in scopes:
            admin("/client-scopes", "POST", {
                "name": name, "protocol": "openid-connect", "attributes": {"include.in.token.scope": "true"},
            })
            scopes = {scope["name"]: scope["id"] for scope in admin("/client-scopes")}
        admin(path + "/optional-client-scopes/" + scopes[name], "PUT")

    account = admin(path + "/service-account-user")
    for role_path in (path + "/scope-mappings/realm", "/users/" + account["id"] + "/role-mappings/realm"):
        stale = [role for role in admin(role_path)
                 if role["name"].startswith("repository:") and role["name"] not in push_scopes]
        if stale:
            admin(role_path, "DELETE", stale)
        admin(role_path, "POST", [roles[name] for name in push_scopes])

    mapper_path = path + "/protocol-mappers/models"
    mappers = admin(mapper_path)
    registry_mapper = next((item for item in mappers
                            if item["protocolMapper"] == "subsoil-demo-registry-token"), None)
    mapping = {
        "name": "Approval publication permissions", "protocol": "openid-connect",
        "protocolMapper": "subsoil-demo-registry-token",
        "config": {"registry": settings["registry"], "service": "zot"},
    }
    if registry_mapper:
        admin(mapper_path + "/" + registry_mapper["id"], "PUT", {**mapping, "id": registry_mapper["id"]})
    else:
        admin(mapper_path, "POST", mapping)
    ensure_subject(mapper_path, mappers)

    previous = Path("/identity/approval.json")
    seed = (json.loads(previous.read_text())["signing_seed"] if previous.exists()
            else base64.b64encode(secrets.token_bytes(32)).decode("ascii"))
    secret = admin(path + "/client-secret")["value"]
    write_identity("approval.json", {
        "client_id": APPROVAL_CLIENT, "client_secret": secret, "subject": account["id"], "signing_seed": seed,
    })
    return reviewer_roles


def configure():
    token = admin_login()

    def admin(path="", method="GET", data=None):
        return request(REALM + path, method, data, token)

    def client(name):
        found = admin("/clients?" + urllib.parse.urlencode({"clientId": name}))
        return next((item for item in found if item["clientId"] == name), None)

    def ensure_subject(path, mappers):
        if not any(item["protocolMapper"] == "oidc-sub-mapper" for item in mappers):
            admin(path, "POST", {
                "name": "Account subject", "protocol": "openid-connect",
                "protocolMapper": "oidc-sub-mapper",
                "config": {"access.token.claim": "true", "introspection.token.claim": "true"},
            })

    local_demo = os.getenv("LOCAL_DEMO") == "true"
    settings_file = Path("/demo/subsoil.json" if local_demo else "/settings/subsoil.json")
    settings = json.loads(settings_file.read_text())
    smtp = None
    if local_demo:
        smtp = {"host": "mailpit", "port": "1025", "from": "demo@subsoil.test"}
    else:
        file = Path("/settings/smtp.json")
        if file.is_file():
            smtp = json.loads(file.read_text())
            if not isinstance(smtp, dict) or not smtp.get("host") or not smtp.get("from"):
                raise ValueError("smtp.json must set host and from")

    realm = BRANDING.copy()
    attributes = admin().get("attributes") or {}
    mapper_setting = "allowedProtocolMapperTypesForClientAdministrators"
    allowed_mappers = set(filter(None, (attributes.get(mapper_setting) or "").split(",")))
    allowed_mappers.update(("oidc-sub-mapper", "subsoil-demo-registry-token"))
    attributes[mapper_setting] = ",".join(sorted(allowed_mappers))
    realm["attributes"] = attributes
    if smtp:
        # Existing fixture accounts are managed by the demo and keep their login.
        for name in ("reader", "writer"):
            users = admin("/users?" + urllib.parse.urlencode({"username": name, "exact": "true"}))
            if users and users[0].get("email") in (None, name + "@example.test"):
                admin("/users/" + users[0]["id"], "PUT", {
                    "email": name + "@fixtures.subsoil.invalid",
                    "emailVerified": True,
                })
        realm.update(registrationAllowed=True, verifyEmail=True, smtpServer=smtp)
    admin("", "PUT", realm)

    registrar = client(REGISTRAR)
    if not registrar:
        admin("/clients", "POST", {
            "clientId": REGISTRAR,
            "protocol": "openid-connect",
            "enabled": True,
            "publicClient": False,
            "standardFlowEnabled": False,
            "directAccessGrantsEnabled": False,
            "serviceAccountsEnabled": True,
            "fullScopeAllowed": False,
            "defaultClientScopes": [],
            "optionalClientScopes": [],
        })
        registrar = client(REGISTRAR)
    registrar_path = "/clients/" + registrar["id"]
    management_path = "/clients/" + client("realm-management")["id"]
    account = admin(registrar_path + "/service-account-user")
    roles = "/users/" + account["id"] + "/role-mappings" + management_path
    admin(roles, "POST", [admin(management_path + "/roles/manage-clients")])
    # Limit the service-account token to the realm-management client role it needs.
    admin(registrar_path + "/scope-mappings" + management_path, "POST", [
        admin(management_path + "/roles/manage-clients"),
    ])
    scopes = {scope["name"]: scope for scope in admin("/client-scopes")}
    admin(registrar_path + "/default-client-scopes/" + scopes["kc-admin-api"]["id"], "PUT")
    mapper_path = registrar_path + "/protocol-mappers/models"
    mappers = admin(mapper_path)
    ensure_subject(mapper_path, mappers)
    if not any(mapper["name"] == "registrar client roles" for mapper in mappers):
        admin(mapper_path, "POST", {
            "name": "registrar client roles", "protocol": "openid-connect",
            "protocolMapper": "oidc-usermodel-client-role-mapper",
            "config": {
                "usermodel.clientRoleMapping.clientId": "realm-management",
                "claim.name": "resource_access.realm-management.roles",
                "multivalued": "true", "access.token.claim": "true", "jsonType.label": "String",
            },
        })

    browser_path = "/clients/" + client("subsoil-browser")["id"]
    browser = admin(browser_path)
    callbacks = browser["redirectUris"]
    if local_demo:
        callback = "http://localhost:5080/sign-in/callback"
        if callback not in callbacks:
            callbacks = [*callbacks, callback]
    else:
        callbacks = [settings["cde"]["origin"] + "/sign-in/callback"]
    if browser["redirectUris"] != callbacks:
        browser["redirectUris"] = callbacks
        admin(browser_path, "PUT", browser)

    for name, label in (
        ("workspace:read", "Read files in your demo workspace"),
        ("workspace:write", "Publish versions in your demo workspace"),
    ):
        if name not in scopes:
            admin("/client-scopes", "POST", {
                "name": name, "protocol": "openid-connect",
                "attributes": {
                    "include.in.token.scope": "true",
                    "display.on.consent.screen": "true",
                    "consent.screen.text": label,
                },
            })
            scopes = {scope["name"]: scope for scope in admin("/client-scopes")}
        admin(browser_path + "/optional-client-scopes/" + scopes[name]["id"], "PUT")

    reviewer_roles = configure_approval(admin, client, ensure_subject, settings, local_demo)
    mapper_path = browser_path + "/protocol-mappers/models"
    mappers = admin(mapper_path)
    mapper = next(item for item in mappers if item["protocolMapper"] == "subsoil-demo-registry-token")
    mapper["config"]["workspaceBrowser"] = "true"
    mapper["config"]["reviewRoles"] = ",".join(reviewer_roles)
    admin(mapper_path + "/" + mapper["id"], "PUT", mapper)
    ensure_subject(mapper_path, mappers)

    # Registrations created before domain discovery can be re-added by domain.
    first = 0
    while True:
        batch = admin("/clients?" + urllib.parse.urlencode({
            "clientId": "subsoil-ws-", "search": "true", "first": first, "max": 100,
        }))
        for entry in batch:
            attributes = entry.get("attributes") or {}
            if (entry["clientId"].startswith("subsoil-ws-") and entry["enabled"]
                    and attributes.get("subsoil.workspace") and attributes.get("subsoil.app")
                    and not attributes.get("subsoil.origin")):
                admin("/clients/" + entry["id"], "PUT", {"enabled": False})
        if len(batch) < 100:
            break
        first += len(batch)

    built_in = settings.get("built_in_apps")
    if built_in:
        manifest = Path("/demo/apps/.well-known/appspecific/dev.subsoil.handoff.json" if local_demo else "/settings/app-discovery.json")
        published = {entry["id"]: entry for entry in json.loads(manifest.read_text())["apps"]}
    for oauth in built_in["apps"] if built_in else []:
        app = published.get(oauth["id"])
        if app is None:
            withdrawn = client(oauth["client_id"])
            if withdrawn and withdrawn["enabled"]:
                admin("/clients/" + withdrawn["id"], "PUT", {"enabled": False})
            continue
        app_scopes = (
            "repository:project/model:pull", "repository:project/model:push",
            "workspace:read", "workspace:write",
        )
        app_url = urllib.parse.urlsplit(oauth["redirect_uri"])
        registration = {
            "clientId": oauth["client_id"], "name": app["name"], "protocol": "openid-connect",
            "enabled": True, "publicClient": True, "standardFlowEnabled": True,
            "directAccessGrantsEnabled": False, "implicitFlowEnabled": False,
            "serviceAccountsEnabled": False, "fullScopeAllowed": False,
            "redirectUris": [oauth["redirect_uri"]],
            "webOrigins": [f"{app_url.scheme}://{app_url.netloc}"],
            "attributes": {"pkce.code.challenge.method": "S256"},
            "defaultClientScopes": [], "optionalClientScopes": list(app_scopes),
        }
        app_client = client(oauth["client_id"])
        if not app_client:
            admin("/clients", "POST", registration)
            app_client = client(oauth["client_id"])
        app_path = "/clients/" + app_client["id"]
        admin(app_path, "PUT", registration)
        # Keep the app's token free of catalog and registrar grants.
        for kind, allowed in (("default", ()), ("optional", app_scopes)):
            mapping_path = app_path + f"/{kind}-client-scopes"
            assigned = {scope["name"]: scope["id"] for scope in admin(mapping_path)}
            for name, identifier in assigned.items():
                if name not in allowed:
                    admin(mapping_path + "/" + identifier, "DELETE")
            for name in allowed:
                if name not in assigned:
                    admin(mapping_path + "/" + scopes[name]["id"], "PUT")
        app_mapper_path = app_path + "/protocol-mappers/models"
        app_mappers = admin(app_mapper_path)
        registry_mapper = next((item for item in app_mappers
                                if item["protocolMapper"] == "subsoil-demo-registry-token"), None)
        app_mapping = {
            "name": "Registry permissions", "protocol": "openid-connect",
            "protocolMapper": "subsoil-demo-registry-token",
            "config": {"registry": settings["registry"], "service": "zot", "workspaceForAccount": "true"},
        }
        if registry_mapper:
            admin(app_mapper_path + "/" + registry_mapper["id"], "PUT", {**app_mapping, "id": registry_mapper["id"]})
        else:
            admin(app_mapper_path, "POST", app_mapping)
        ensure_subject(app_mapper_path, app_mappers)
        admin(browser_path + "/optional-client-scopes/" + scopes["repository:project/model:push"]["id"], "PUT")

    secret = admin(registrar_path + "/client-secret")["value"]
    write_identity("registrar.json", {
        "client_id": REGISTRAR, "client_secret": secret,
        "issuer": KEYCLOAK + "/realms/subsoil",
    })
    print("Configured workspace identity and app registration.", flush=True)


if __name__ == "__main__":
    configure()
