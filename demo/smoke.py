"""End-to-end contract checks against the Compose Keycloak, gateway, Zot and Subsoil services."""
import base64, hashlib, html, http.cookiejar, json, os, secrets, urllib.error, urllib.parse, urllib.request
REGISTRY=os.getenv('REGISTRY_URL','http://localhost:5001')
SUBSOIL=os.getenv('SUBSOIL_URL','http://localhost:5080')
ISSUER=os.getenv('ISSUER_URL','http://localhost:8080/realms/subsoil')
PUBLIC_ISSUER=os.getenv('ISSUER_PUBLIC',ISSUER)
APP_ORIGIN='https://apps.subsoil.dev'
class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self,*args): return None

def response(url,method='GET',data=None,token=None,content_type=None,opener=None,headers=None):
    headers=dict(headers or {})
    if token: headers['Authorization']='Bearer '+token
    if content_type: headers['Content-Type']=content_type
    req=urllib.request.Request(url,data=data,headers=headers,method=method)
    try: return (opener or urllib.request.build_opener()).open(req,timeout=15)
    except urllib.error.HTTPError as error: return error

def oauth(username,scope,client='subsoil-browser',callback='http://localhost:5080/explore'):
    verifier=secrets.token_urlsafe(32);state=secrets.token_urlsafe(32)
    challenge=base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip('=')
    query=urllib.parse.urlencode({'client_id':client,'redirect_uri':callback,'response_type':'code','scope':scope,'resource':'http://localhost:5001','state':state,'code_challenge_method':'S256','code_challenge':challenge})
    class DemoCookiePolicy(http.cookiejar.DefaultCookiePolicy):
        def return_ok_secure(self,cookie,request):
            # Browser localhost development treats this HTTP origin as a secure context.
            if urllib.parse.urlsplit(request.full_url).netloc==urllib.parse.urlsplit(ISSUER).netloc: return True
            return super().return_ok_secure(cookie,request)
    jar=http.cookiejar.CookieJar(policy=DemoCookiePolicy());opener=urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar),NoRedirect())
    page=response(ISSUER+'/protocol/openid-connect/auth?'+query,opener=opener)
    assert page.status==200, ('login',page.status,page.read().decode()[:200])
    from html.parser import HTMLParser
    class Form(HTMLParser):
        action=None
        def handle_starttag(self,tag,attrs):
            attrs=dict(attrs)
            if tag=='form' and attrs.get('id')=='kc-form-login': self.action=attrs.get('action')
    form=Form();form.feed(page.read().decode());assert form.action,'Keycloak login form'
    fields=urllib.parse.urlencode({'username':username,'password':username+'-demo-password','credentialId':''}).encode()
    action=html.unescape(form.action).replace(PUBLIC_ISSUER,ISSUER,1)
    logged=response(action,'POST',fields,content_type='application/x-www-form-urlencoded',opener=opener)
    assert logged.status in (302,303),('login result',logged.status,logged.read().decode()[:500])
    location=logged.headers['Location'];params=urllib.parse.parse_qs(urllib.parse.urlsplit(location).query)
    assert params.get('state')==[state] and params.get('iss')==[PUBLIC_ISSUER],params
    assert 'code' in params, params
    fields=urllib.parse.urlencode({'grant_type':'authorization_code','client_id':client,'redirect_uri':callback,'code':params['code'][0],'code_verifier':verifier,'resource':'http://localhost:5001'}).encode()
    reply=response(ISSUER+'/protocol/openid-connect/token','POST',fields,content_type='application/x-www-form-urlencoded')
    assert reply.status==200,('token',reply.status,reply.read().decode())
    token=json.load(reply)
    replay=response(ISSUER+'/protocol/openid-connect/token','POST',fields,content_type='application/x-www-form-urlencoded')
    assert replay.status==400,'authorization codes are single-use'
    return token

def claims(token): return json.loads(base64.urlsafe_b64decode(token.split('.')[1]+'==='))
def sha(data): return 'sha256:'+hashlib.sha256(data).hexdigest()
def preflight(path, method, requested_headers, origin=APP_ORIGIN):
    result = response(REGISTRY + path, "OPTIONS", headers={
        "Origin": origin, "Access-Control-Request-Method": method,
        "Access-Control-Request-Headers": requested_headers,
    })
    if origin != APP_ORIGIN:
        assert not result.headers.get("Access-Control-Allow-Origin")
        return
    assert result.status in (200, 204), (path, method, result.status)
    assert result.headers.get("Access-Control-Allow-Origin") == origin
    assert method in result.headers["Access-Control-Allow-Methods"].upper().split(",")
    allowed = {key.strip().lower() for key in result.headers["Access-Control-Allow-Headers"].split(",")}
    assert set(requested_headers.split(",")) <= allowed


def upload_location(reply):
    assert reply.status == 202, (reply.status, reply.read().decode())
    assert reply.headers.get("Access-Control-Allow-Origin") == APP_ORIGIN
    assert "location" in reply.headers["Access-Control-Expose-Headers"].lower()
    parsed = urllib.parse.urlsplit(urllib.parse.urljoin(REGISTRY, reply.headers["Location"]))
    return parsed


def upload(data, token):
    origin = {"Origin": APP_ORIGIN}
    uploads = "/v2/project/model/blobs/uploads/"
    preflight(uploads, "POST", "authorization")
    started = upload_location(response(REGISTRY + uploads, "POST", b"", token, headers=origin))
    preflight(started.path, "PATCH", "authorization,content-type,content-range")
    patch_url = REGISTRY + started.path + ("?" + started.query if started.query else "")
    patched = upload_location(response(patch_url, "PATCH", data, token, "application/octet-stream",
                                       headers={**origin, "Content-Range": f"0-{len(data)-1}"}))
    preflight(patched.path, "PUT", "authorization,content-type")
    query = urllib.parse.parse_qsl(patched.query) + [("digest", sha(data))]
    saved = response(REGISTRY + patched.path + "?" + urllib.parse.urlencode(query),
                     "PUT", b"", token, "application/octet-stream", headers=origin)
    assert saved.status == 201, ("complete upload", saved.status, saved.read().decode())
    assert saved.headers.get("Access-Control-Allow-Origin") == APP_ORIGIN

def main():
    report=[]
    reader=oauth('reader','repository:project/model:pull repository:project/model:push')
    assert reader['scope']=='repository:project/model:pull',reader['scope']
    report.append('PKCE login with reader downscoped to pull')
    writer=oauth('writer','registry:catalog:read repository:project/model:pull repository:project/model:push','subsoil-browser','http://localhost:5080/explore')
    token=writer['access_token'];identity=claims(token)
    assert identity['iss']==PUBLIC_ISSUER and 'zot' in identity['aud']
    response_manifest=response(REGISTRY+'/v2/project/model/manifests/issued',token=reader['access_token'])
    assert response_manifest.status==200
    raw=response_manifest.read();manifest=json.loads(raw);original=sha(raw)
    layer=manifest['layers'][0]
    pulled=response(REGISTRY+'/v2/project/model/blobs/'+layer['digest'],token=reader['access_token']).read()
    assert sha(pulled)==layer['digest'] and len(pulled)==layer['size']
    report.append('reader pulled digest-verified IFC bytes directly from Zot')
    denied=response(REGISTRY+'/v2/project/model/blobs/uploads/','POST',b'',reader['access_token'])
    assert denied.status in (401,403),denied.status
    assert response(REGISTRY+'/v2/reviews/model/tags/list',token=reader['access_token']).status in (401,403)
    report.append('Zot denied reader uploads and another repository')
    basic=base64.b64encode(b'reader:reader-demo-password').decode()
    endpoint=ISSUER+'/protocol/docker-v2/auth?'+urllib.parse.urlencode({'service':'zot','scope':'repository:project/model:pull,push'})
    with urllib.request.urlopen(urllib.request.Request(endpoint,headers={'Authorization':'Basic '+basic}),timeout=15) as native:
        native=json.load(native)['token']
    assert claims(native)['access'][0]['actions']==['pull']
    assert response(REGISTRY+'/v2/project/model/manifests/issued',token=native).status==200
    report.append('native Distribution clients also use Keycloak with reader-only repository permissions')
    catalog = response(SUBSOIL + '/files/_catalog', token=token)
    assert 'project/model' in json.load(catalog)['repositories']
    browsed = response(SUBSOIL + '/files/project/model/manifests/issued', token=reader['access_token'])
    assert browsed.headers['Docker-Content-Digest'] == original and browsed.read() == raw
    files = response(SUBSOIL + '/files/project/model/blobs/' + layer['digest'], token=reader['access_token'])
    assert files.read() == pulled
    apps = response(SUBSOIL + '/handoff/applications?repository=project/model&reference=issued', token=token)
    assert json.load(apps) == {'protocol': 'oci-handoff/1', 'digest': original, 'applications': []}
    apps = response(SUBSOIL + '/handoff/applications?repository=project/model&reference=issued&layer=0', token=token)
    assert {app["id"] for app in json.load(apps)["applications"]} == {"opening-maniac", "fire-expert"}
    report.append('Subsoil found both first-party apps for the selected IFC layer')
    callback = APP_ORIGIN + "/fire-expert/registry-callback.html"
    scope = "repository:project/model:pull repository:project/model:push"
    read_app = oauth("reader", scope, "subsoil-fire-expert", callback)
    write_app = oauth("writer", scope, "subsoil-fire-expert", callback)
    assert read_app["scope"] == "repository:project/model:pull"
    write_grants = claims(write_app["access_token"])["access"]
    assert [dict(grant, actions=sorted(grant["actions"])) for grant in write_grants] == [
        {"type": "repository", "name": "project/model", "actions": ["pull", "push"]},
    ]
    denied_upload = response(REGISTRY + "/v2/project/model/blobs/uploads/", "POST", b"",
                             read_app["access_token"], headers={"Origin": APP_ORIGIN})
    assert denied_upload.status in (401, 403), denied_upload.status
    workspace_request = oauth("writer", "workspace:read workspace:write", "subsoil-fire-expert", callback)
    assert claims(workspace_request["access_token"])["access"] == []
    report.append("The first-party OAuth client issued separate repository grants for reader and writer")
    edited=pulled.replace(b'Wall A',b'Edited wall');assert edited!=pulled
    config=b'{}'
    for data in [config,edited]:upload(data,write_app["access_token"])
    updated={'schemaVersion':2,'mediaType':'application/vnd.oci.image.manifest.v1+json','artifactType':'application/vnd.subsoil.file.v1','config':{'mediaType':'application/vnd.oci.empty.v1+json','digest':sha(config),'size':2},'layers':[{'mediaType':'application/x-step','digest':sha(edited),'size':len(edited),'annotations':{'org.opencontainers.image.title':'edited.ifc'}}]}
    raw=json.dumps(updated,separators=(',',':')).encode();tag='smoke-'+secrets.token_hex(4)
    manifest_path = "/v2/project/model/manifests/" + tag
    preflight(manifest_path, "PUT", "authorization,content-type")
    preflight(manifest_path, "PUT", "authorization,content-type", "https://other.example.org")
    saved=response(REGISTRY+manifest_path,'PUT',raw,write_app["access_token"],updated['mediaType'],
                   headers={"Origin": APP_ORIGIN});assert saved.status==201,(saved.status,saved.read())
    assert saved.headers.get("Access-Control-Allow-Origin") == APP_ORIGIN
    assert "docker-content-digest" in saved.headers["Access-Control-Expose-Headers"].lower()
    assert saved.headers['Docker-Content-Digest']==sha(raw)
    candidate = dict(updated, artifactType="application/vnd.subsoil.information-decision.v1")
    approval = json.dumps(candidate, separators=(",", ":")).encode()
    for reference, attempted in (
        ("approval-by-contributor", approval),
        (sha(approval), approval),
        ("subsoil-approval-protected-tag", raw),
    ):
        rejected = response(
            REGISTRY + "/v2/project/model/manifests/" + reference, "PUT", attempted, write_app["access_token"],
            updated["mediaType"], headers={
                "Origin": APP_ORIGIN, "X-Subsoil-Verified-Client": "subsoil-approval",
                "X-Subsoil-Verified-Subject": claims(write_app["access_token"])["sub"],
            },
        )
        assert rejected.status == 403 and b"only be published by the Subsoil review service" in rejected.read()
        assert rejected.headers.get("Access-Control-Allow-Origin") == APP_ORIGIN
    report.append("Envoy blocked contributor approval uploads by tag and digest and protected the approval tag namespace")
    reopened=response(REGISTRY+'/v2/project/model/manifests/'+sha(raw),token=reader['access_token']);assert reopened.read()==raw
    assert response(REGISTRY+'/v2/project/model/blobs/'+sha(edited),token=reader['access_token']).read()==edited
    versions=response(SUBSOIL+'/files/project/model/tags/list',token=token);assert tag in json.load(versions)['tags']
    report.append('The app origin passed upload and manifest preflights, published to Zot, and reopened by digest')
    unknown=response(ISSUER+'/protocol/openid-connect/token','POST',urllib.parse.urlencode({'grant_type':'client_credentials','client_id':'wrong-audience','client_secret':'wrong-audience-demo-secret'}).encode(),content_type='application/x-www-form-urlencoded')
    unknown=json.load(unknown)['access_token'];assert 'zot' not in claims(unknown).get('aud',[])
    assert response(REGISTRY+'/v2/project/model/manifests/issued',token=unknown).status in (401,403)
    report.append('gateway rejected a genuine Keycloak token with the wrong audience')
    assert response(SUBSOIL+'/v2/project/model/manifests/issued','PUT',b'{}',token,'application/json').status==404
    report.append('Subsoil exposes no OCI storage endpoint')
    print(json.dumps({'passed':report,'version':tag,'digest':sha(raw)},indent=2))
if __name__=='__main__':main()
