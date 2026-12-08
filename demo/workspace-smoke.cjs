'use strict';

const assert = require('node:assert/strict');
const { createHash, randomBytes, randomUUID } = require('node:crypto');
const { readFile } = require('node:fs/promises');
const { chromium } = require('playwright');

const files = 'http://localhost:5080';
const issuer = 'http://localhost:8080';
const registry = 'http://localhost:5001';
const editor = 'http://localhost:5173/';
const appDomain = new URL(editor).host;
const notes = 'application/vnd.subsoil.demo.notes.v1';
const password = 'Demo-pass-238!example';
const workPackage = 'application/vnd.subsoil.demo.work-package.v1';

async function verifyEmail(page, email) {
  for (let tries = 0; tries < 30; tries++) {
    const inbox = await (await fetch('http://localhost:8025/api/v1/messages')).json();
    const item = inbox.messages?.find(message => message.To.some(recipient => recipient.Address.toLowerCase() === email));
    if (item) {
      const message = await (await fetch('http://localhost:8025/api/v1/message/' + item.ID)).json();
      const link = message.Text.match(/https?:\/\/[^\s<]+\/oauth2\/verify\?[^\s<]+/);
      assert(link, 'Subsoil sent an email verification link');
      await page.goto(link[0]);
      await page.getByRole('button', { name: 'Confirm email' }).click();
      await page.getByRole('heading', { name: 'Email confirmed' }).waitFor();
      return;
    }
    await new Promise(resolve => setTimeout(resolve, 500));
  }
  assert.fail('No verification email arrived at ' + new URL(page.url()).pathname +
    ' (' + (await page.locator('h1').allTextContents()).join(' ') + ')');
}

function tokenResponse(page) {
  return page.waitForResponse(reply => reply.url() === issuer + '/oauth2/token' && reply.request().method() === 'POST');
}

async function checkTheme(page) {
  await page.waitForFunction(() =>
    getComputedStyle(document.documentElement).getPropertyValue('--subsoil-green').trim() === '#234f3c');
}

async function signUp(browser, label) {
  const context = await browser.newContext({ permissions: ['clipboard-read', 'clipboard-write'] });
  const page = await context.newPage();
  const name = label.toLowerCase() + '-' + randomUUID().slice(0, 8);
  const email = name + '@example.test';
  await page.goto(files + '/explore');
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
  await checkTheme(page);
  await page.getByRole('link', { name: 'Register' }).click();
  await checkTheme(page);
  const form = page.locator('#signup-form');
  await form.locator('#firstName').fill(label);
  await form.locator('#lastName').fill('Workspace');
  await form.locator('#email').fill(email);
  await form.locator('#username').fill(name);
  await form.locator('#password').fill(password);
  await form.locator('#password-confirm').fill(password);
  await form.locator('[type=submit]').click();
  await verifyEmail(page, email);
  await page.goto(files + '/explore');
  const observed = Promise.all([
    tokenResponse(page),
    page.waitForResponse(reply => reply.url() === files + '/workspace'),
  ]);
  observed.catch(() => {});
  await page.getByRole('button', { name: 'Sign in', exact: true }).click();
  const login = page.locator('#login-form');
  await login.locator('#username').fill(name);
  await login.locator('#password').fill(password);
  await login.locator('[type=submit]').click();
  const [reply, workspace] = await observed;
  assert.equal(reply.status(), 200, 'Workspace PKCE token');
  const granted = await reply.json();
  const token = granted.access_token;
  if (workspace.status() !== 200) {
    const claims = JSON.parse(Buffer.from(token.split('.')[1], 'base64url'));
    console.log('Workspace token details', {
      scope: claims.scope, responseScope: granted.scope, audience: claims.aud,
      hasWorkspace: claims.access?.some(entry => entry.name.startsWith('workspaces/'))
    });
  }
  assert.equal(workspace.status(), 200, await workspace.text());
  const settings = await workspace.json();
  await page.getByRole('link', { name: 'My workspace', exact: false }).waitFor();
  console.log(label + ' signed up, verified email and received a private workspace.');
  return { context, page, token, name, ...settings };
}

async function http(origin, path, token, method = 'GET', body, headers = {}) {
  return fetch(origin + path, {
    method, body, headers: { ...headers, Authorization: 'Bearer ' + token }, redirect: 'manual'
  });
}

async function register(account, appId) {
  const reply = await http(files, '/workspaces/' + account.id + '/apps', account.token, 'POST',
    JSON.stringify({ domain: appDomain, app_id: appId }),
    { 'Content-Type': 'application/json' });
  assert.equal(reply.status, 201, await reply.clone().text());
  return reply.json();
}

async function preflightForEditor() {
  return fetch(registry + '/v2/', {
    method: 'OPTIONS', headers: {
      Origin: new URL(editor).origin, 'Access-Control-Request-Method': 'GET',
      'Access-Control-Request-Headers': 'authorization',
    },
  });
}

async function open(app, workspace, type) {
  await workspace.page.getByRole('link', { name: 'My workspace', exact: false }).click();
  await workspace.page.getByRole('link', { name: 'notes-v1', exact: true }).click();
  const popup = workspace.context.waitForEvent('page');
  await workspace.page.getByRole('button', { name: type === 'edit' ? 'Edit with…' : 'Open with…' }).click();
  const page = await popup;
  await page.waitForURL(url => url.origin + url.pathname === app.launch_url);
  return page;
}

async function authorize(account, app, callback, scope, expectedStatus = 200) {
  const page = await account.context.newPage();
  try {
    const returned = page.waitForRequest(request => request.isNavigationRequest() && request.url().startsWith(callback + '?'));
    returned.catch(() => {});
    const verifier = randomBytes(32).toString('base64url');
    const state = randomUUID();
    const request = new URLSearchParams({
      client_id: app.client_id, redirect_uri: callback, scope, state,
      response_type: 'code', code_challenge_method: 'S256',
      code_challenge: createHash('sha256').update(verifier).digest('base64url'),
      resource: registry,
    });
    await page.goto(issuer + '/oauth2/authorize?' + request);
    const accept = page.locator('#consent-form button[value=allow]');
    if (await accept.isVisible()) await accept.click();
    const reply = new URL((await returned).url()).searchParams;
    if (expectedStatus === 400 && reply.has('error')) {
      assert.equal(reply.get('state'), state);
      return { error: reply.get('error') };
    }
    assert.equal(reply.get('error'), null, reply.get('error_description') || 'authorization succeeded');
    assert.equal(reply.get('state'), state);
    assert.equal(reply.get('iss'), issuer);
    assert(reply.get('code'), 'authorization code returned to the exact callback');
    const token = await fetch(issuer + '/oauth2/token', {
      method: 'POST', body: new URLSearchParams({
        grant_type: 'authorization_code', client_id: app.client_id, redirect_uri: callback,
        code: reply.get('code'), code_verifier: verifier, resource: registry,
      }),
    });
    assert.equal(token.status, expectedStatus, 'workspace app code exchange');
    return token.json();
  } finally {
    await page.close();
  }
}

async function checkVersionStatus(browser) {
  const project = '/projects/riverside/files';
  const approvalURL = files + project + '/approve';
  const repository = '/v2/project/model';
  const mediaType = 'application/vnd.oci.image.manifest.v1+json';
  const approvalType = 'application/vnd.subsoil.information-decision.v1';
  const contexts = await Promise.all([browser.newContext(), browser.newContext()]);
  try {
    const [writer, reader] = await Promise.all(contexts.map(context => context.newPage()));
    for (const [page, name] of [[writer, 'writer'], [reader, 'reader']]) {
      await page.goto(files + project);
      await page.getByRole('link', { name: 'Sign in', exact: true }).click();
      await page.locator('#username').fill(name);
      await page.locator('#password').fill(name + '-demo-password');
      await page.locator('#login-form button[type=submit]').click();
      await page.getByRole('heading', { name: 'Project files', exact: true }).waitFor();
    }
    const configuration = await (await fetch(files + '/connect/fire-expert/configuration')).json();
    const [callback] = configuration.redirect_uris;
    await contexts[0].route(url => url.origin + url.pathname === callback,
      route => route.fulfill({ body: 'Local OAuth callback test' }));
    const { access_token: token } = await authorize({ context: contexts[0] }, configuration, callback,
      'repository:project/model:pull repository:project/model:push');
    const source = await (await http(registry, repository + '/manifests/issued', token)).json();
    async function publish(artifactType) {
      const tag = 'approval-test-' + randomUUID();
      const raw = JSON.stringify({
        ...source, artifactType, annotations: { 'org.opencontainers.image.title': tag },
      });
      const result = await http(registry, repository + '/manifests/' + tag, token, 'PUT', raw,
        { 'Content-Type': mediaType });
      assert.equal(result.status, 201, await result.text());
      return { raw, digest: 'sha256:' + createHash('sha256').update(raw).digest('hex') };
    }
    const ineligible = await publish(notes);
    const version = digest => files + project + '?' + new URLSearchParams({ version: digest });
    await writer.goto(version(ineligible.digest));
    assert.equal(await writer.getByRole('region', { name: 'Version status' }).count(), 0);

    const issue = await publish(source.artifactType);
    await Promise.all([writer.goto(version(issue.digest)), reader.goto(version(issue.digest))]);
    const writerReview = writer.getByRole('region', { name: 'Version status' });
    const status = writerReview.locator('summary');
    const option = name => writerReview.getByRole('button', { name, exact: true });
    const labels = ['WIP', 'Shared', 'Published', 'Archived'];
    await status.filter({ hasText: /^WIP$/ }).waitFor();
    assert.equal(await option('Shared').isVisible(), false);
    const readerReview = reader.getByRole('region', { name: 'Version status' });
    await readerReview.getByText('WIP', { exact: true }).waitFor();
    assert.equal(await readerReview.locator('summary').count(), 0);
    const csrf = await reader.locator('form[action="/sign-out"] input[name="csrf"]').getAttribute('value');
    const denied = await reader.request.post(approvalURL, {
      form: { csrf, version: issue.digest, gate: 'sharing-review' },
    });
    assert.equal(denied.status(), 403);

    const reviewForm = {
      csrf: await writerReview.locator('input[name="csrf"]').getAttribute('value'),
      version: issue.digest, gate: 'sharing-review',
    };
    const tooEarly = await writer.request.post(approvalURL, {
      form: { ...reviewForm, gate: 'publishing-review' },
    });
    assert.equal(tooEarly.status(), 409);
    await status.click();
    assert.deepEqual(await writerReview.getByRole('button').allTextContents(), labels);
    assert.equal(await option('WIP').getAttribute('aria-current'), 'true');
    assert.equal(await option('Published').isDisabled(), true);
    await option('Shared').click();
    await status.filter({ hasText: /^Shared$/ }).waitFor();
    assert.equal(writer.url(), version(issue.digest));
    await reader.reload();
    await readerReview.getByText('Shared', { exact: true }).waitFor();
    await readerReview.getByText('By Writer Demo', { exact: false }).waitFor();
    const again = await writer.request.post(approvalURL, { form: reviewForm, maxRedirects: 0 });
    assert.equal(again.status(), 303);

    await status.click();
    assert.equal(await option('WIP').isDisabled(), true);
    await option('Published').click();
    await status.filter({ hasText: /^Published$/ }).waitFor();
    await status.click();
    await option('Archived').click();
    await writerReview.getByText('Archived', { exact: true }).waitFor();
    assert.equal(await status.count(), 0);
    await reader.reload();
    await readerReview.getByText('Archived', { exact: true }).waitFor();
    const indexResponse = await http(registry, repository + '/referrers/' + issue.digest +
      '?' + new URLSearchParams({ artifactType: approvalType }), token);
    assert.equal(indexResponse.status, 200);
    const index = await indexResponse.json();
    const gates = [];
    for (const descriptor of index.manifests) {
      const candidate = await http(registry, repository + '/manifests/' + descriptor.digest, token);
      const manifest = await candidate.json();
      assert.deepEqual(manifest.subject, { mediaType, digest: issue.digest, size: Buffer.byteLength(issue.raw) });
      assert.equal(manifest.artifactType, approvalType);
      const layer = manifest.layers[0];
      const record = await http(registry, repository + '/blobs/' + layer.digest, token);
      const bytes = Buffer.from(await record.arrayBuffer());
      assert.equal(bytes.length, layer.size);
      assert.equal('sha256:' + createHash('sha256').update(bytes).digest('hex'), layer.digest);
      const envelope = JSON.parse(bytes);
      const statement = JSON.parse(Buffer.from(envelope.payload, 'base64'));
      assert.deepEqual(statement.subject[0].digest, { sha256: issue.digest.slice(7) });
      assert.equal(statement.predicate.actor.role, 'review:riverside:sharing');
      assert.equal(statement.predicate.decision, 'approved');
      gates.push(statement.predicate.gate);
    }
    assert.deepEqual(gates.sort(), ['archive-review', 'publishing-review', 'sharing-review']);
    const another = await publish(source.artifactType);
    await reader.goto(version(another.digest));
    await readerReview.getByText('WIP', { exact: true }).waitFor();
    await writer.goto(version(another.digest));
    await status.filter({ hasText: /^WIP$/ }).click();
    await option('Archived').click();
    await writerReview.getByText('Archived', { exact: true }).waitFor();
    const archived = await writer.request.post(approvalURL, { form: { ...reviewForm, version: another.digest } });
    assert.equal(archived.status(), 409);
    console.log('Version status followed the configured review gates and signed decisions stayed linked to the exact issue.');
  } finally {
    await Promise.all(contexts.map(context => context.close()));
  }
}

async function checkProjectFiles(browser, account) {
  const context = await browser.newContext({
    permissions: ['clipboard-read', 'clipboard-write'],
    viewport: { width: 390, height: 844 },
  });
  try {
    const page = await context.newPage();
    const browserTokenRequests = [];
    page.on('request', request => {
      if (request.url() === issuer + '/oauth2/token') browserTokenRequests.push(request);
    });
    await page.goto(files + '/');
    await page.getByRole('link', { name: 'Sign in', exact: true }).click();
    await page.locator('#username').fill('reader');
    await page.locator('#password').fill('reader-demo-password');
    await page.locator('#login-form button[type=submit]').click();
    await page.getByRole('heading', { name: 'Project files' }).waitFor();
    assert.equal(browserTokenRequests.length, 0, 'Go exchanges the CDE authorization code');
    const session = (await context.cookies(files)).find(cookie => cookie.name === 'subsoil_cde');
    assert(session?.httpOnly, 'CDE session cookie is HTTP-only');
    assert.equal((await context.request.post(files + '/sign-out', { form: { csrf: 'invalid' } })).status(), 403);

    const [fragment] = await Promise.all([
      page.waitForResponse(response => response.url().includes('version=sha256')),
      page.getByRole('link', { name: 'Level 02 coordination', exact: true }).click(),
    ]);
    assert.equal(fragment.request().headers()['hx-request'], 'true');
    const panel = page.getByRole('region', { name: 'Level 02 coordination' });
    const header = panel.locator('.panel-header');
    await header.getByText('Released by Sam Lee').waitFor();
    assert.equal(await panel.locator('.release-file').count(), 5);
    assert(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
    await page.getByRole('link', { name: /Released by Priya Shah/ }).click();
    await header.getByText('Released by Priya Shah').waitFor();
    await page.goBack();
    await header.getByText('Released by Sam Lee').waitFor();
    await page.goForward();
    await header.getByText('Released by Priya Shah').waitFor();
    await page.reload();
    await header.getByText('Released by Priya Shah').waitFor();

    await page.getByRole('button', { name: 'Copy release link' }).click();
    await page.getByRole('status').getByText('Link copied').waitFor();
    const link = await page.evaluate(() => navigator.clipboard.readText());
    assert.match(new URL(link).searchParams.get('version'), /^sha256:[a-f0-9]{64}$/);
    const [download] = await Promise.all([
      page.waitForEvent('download'),
      page.getByRole('link', { name: 'Download level-02-plan.pdf' }).click(),
    ]);
    assert.equal(download.suggestedFilename(), 'level-02-plan.pdf');
    assert.deepEqual(await readFile(await download.path()), await readFile('demo/work-package/plan.pdf'));

    await page.getByRole('button', { name: 'Sign out' }).click();
    await page.getByRole('heading', { name: 'Sign in to Subsoil' }).waitFor();
    await page.goto(link);
    await page.getByRole('link', { name: 'Sign in', exact: true }).click();
    await header.getByText('Released by Priya Shah').waitFor();
    assert.equal(page.url(), link);
  } finally {
    await context.close();
  }

  const page = await account.context.newPage();
  try {
    await page.goto(files + '/');
    await page.getByRole('link', { name: 'Sign in', exact: true }).click();
    await page.getByRole('alert').getByText('Ask your project administrator for access.', { exact: false }).waitFor();
    await page.getByRole('link', { name: 'My workspace' }).click();
    await page.getByRole('link', { name: 'notes-v2', exact: true }).waitFor();
    console.log('The Go CDE restored an exact work-package release after sign-in, browsed its history with HTMX, and enforced project access.');
    await checkPackageApps(page, account);
  } finally {
    await page.close();
  }
}

async function checkAppCatalog(page) {
  const catalog = page.getByRole('region', { name: 'Available apps' });
  const ifcLite = catalog.getByRole('listitem').filter({ has: page.getByRole('heading', { name: 'IFC-Lite', exact: true }) });
  await ifcLite.waitFor();
  const unavailable = ifcLite.getByRole('button', { name: 'IFC-Lite unavailable' });
  if (await unavailable.isVisible()) {
    assert.equal(await unavailable.isDisabled(), true);
    assert.equal(await ifcLite.locator('img, .app-card-description').count(), 0);
  } else {
    await ifcLite.getByRole('button', { name: 'Add IFC-Lite', exact: true }).waitFor();
  }
  assert.equal(await catalog.getByRole('link', { name: 'Open Opening Maniac' }).getAttribute('href'), '/connect/opening-maniac');
  assert.equal(await catalog.getByRole('link', { name: 'Open Fire Expert' }).getAttribute('href'), '/connect/fire-expert');
  await catalog.getByText('Plan and coordinate openings for building services.', { exact: true }).waitFor();
  await catalog.getByText('Design and review fire protection in IFC models.', { exact: true }).waitFor();
}

async function checkPackageApps(page, account) {
  await page.getByRole('button', { name: 'Add sample work package' }).click();
  await page.getByRole('link', { name: 'Level 02 coordination', exact: true }).waitFor();
  await page.getByRole('link', { name: 'Workspace apps' }).click();
  await checkAppCatalog(page);
  await page.getByLabel('App domain').fill(appDomain);
  await page.getByRole('button', { name: 'Find apps' }).click();
  await page.getByRole('button', { name: 'Enable Package viewer' }).click();
  const configText = await page.locator('.app-registrations pre:visible').textContent();
  const config = JSON.parse(configText);
  assert.deepEqual(config.handles, [{ artifact_type: workPackage, intents: ['view'] }]);
  assert.deepEqual(config.file_handles, [{ media_type: 'application/pdf', intents: ['view'] }]);
  const pdfOnly = await register(account, 'pdf-reader');
  assert.equal(pdfOnly.handles, null);
  await page.getByRole('button', { name: 'Refresh apps from ' + appDomain }).first().click();
  await page.getByText('App list refreshed.', { exact: true }).waitFor();

  await page.getByRole('link', { name: 'My workspace' }).click();
  await page.getByRole('link', { name: 'Level 02 coordination', exact: true }).click();
  const panel = page.getByRole('region', { name: 'Level 02 coordination' });
  await panel.getByText('Open package with…', { exact: true }).click();
  const whole = panel.locator('.version-actions').getByRole('link', { name: 'Open with Package viewer' });
  assert.equal(await panel.locator('.version-actions').getByRole('link', { name: 'Open with PDF reader' }).count(), 0);
  const selectedRow = panel.locator('.release-file').filter({ hasText: 'coordination-checklist.pdf' });
  await selectedRow.getByText('Open with…', { exact: true }).click();
  await selectedRow.getByRole('link', { name: 'Open with PDF reader' }).waitFor();
  const file = selectedRow.getByRole('link', { name: 'Open with Package viewer' });

  async function inspectLaunch(link) {
    const response = await page.request.get(new URL(await link.getAttribute('href'), files).href, { maxRedirects: 0 });
    assert.equal(response.status(), 303);
    const address = new URL(response.headers().location);
    const fragment = new URLSearchParams(address.hash.slice(1)).get('handoff');
    return { address, payload: JSON.parse(Buffer.from(fragment, 'base64url')) };
  }

  const packageLaunch = await inspectLaunch(whole);
  const fileLaunch = await inspectLaunch(file);
  assert.equal(packageLaunch.address.search, '');
  assert.equal(fileLaunch.address.searchParams.get('layer'), '2');
  assert.deepEqual(fileLaunch.payload, packageLaunch.payload, 'both launches use the same oci-handoff/1 message');
  assert.deepEqual(Object.keys(fileLaunch.payload).sort(), ['intent', 'protocol', 'source']);
  assert.equal(fileLaunch.payload.protocol, 'oci-handoff/1');
  assert.equal(fileLaunch.payload.source.repository, account.repository);
  const wrongFile = new URL(await file.getAttribute('href'), files);
  wrongFile.searchParams.set('layer', '0');
  assert.equal((await page.request.get(wrongFile.href, { maxRedirects: 0 })).status(), 400);

  async function openViewer(link) {
    const [viewer] = await Promise.all([page.context().waitForEvent('page'), link.click()]);
    const pulls = [];
    viewer.on('request', request => {
      const url = new URL(request.url());
      if (url.origin === registry && url.pathname.startsWith('/v2/' + account.repository + '/')) {
        pulls.push(url.pathname);
      }
    });
    const connect = viewer.locator('#settings');
    await connect.waitFor();
    if ((await connect.getAttribute('open')) === null) {
      await connect.locator('summary').click();
    }
    await viewer.getByLabel('App configuration').fill(configText);
    await viewer.getByRole('button', { name: 'Connect', exact: true }).click();
    await viewer.getByRole('button', { name: 'Sign in to open' }).click();
    const consent = viewer.locator('#consent-form button[value=allow]');
    await Promise.race([
      consent.waitFor({ timeout: 6000 }).catch(() => {}),
      viewer.getByRole('heading', { name: 'Level 02 coordination' }).waitFor({ timeout: 6000 }).catch(() => {}),
    ]);
    if (await consent.isVisible()) await consent.click();
    await viewer.getByRole('heading', { name: 'Level 02 coordination' }).waitFor();
    return { viewer, pulls };
  }

  const wholeApp = await openViewer(whole);
  assert.equal(await wholeApp.viewer.locator('#package-files button').count(), 5);
  assert(wholeApp.pulls.some(path => path.endsWith('/manifests/' + packageLaunch.payload.source.digest)));
  await wholeApp.viewer.close();

  const fileApp = await openViewer(file);
  await fileApp.viewer.getByRole('heading', { name: 'coordination-checklist.pdf' }).waitFor();
  assert.equal(await fileApp.viewer.locator('#package-files button').count(), 2);
  const manifestResponse = await http(registry, '/v2/' + account.repository + '/manifests/' + fileLaunch.payload.source.digest, account.token);
  const manifest = await manifestResponse.json();
  assert.deepEqual(fileApp.pulls.filter(path => path.includes('/blobs/')), [
    '/v2/' + account.repository + '/blobs/' + manifest.layers[2].digest,
  ]);
  await fileApp.viewer.close();
  console.log('One app registered both capabilities, read the complete manifest, and fetched exactly the selected PDF in a file launch.');
}

async function main() {
  const browser = await chromium.launch({ headless: true });
  try {
    const alice = await signUp(browser, 'Alice');
    const bob = await signUp(browser, 'Bob');
    assert.notEqual(alice.repository, bob.repository);
    const metadata = await fetch(files + '/connect/fire-expert/configuration', {
      headers: { Origin: 'https://apps.subsoil.dev' },
    });
    assert.equal(metadata.headers.get('access-control-allow-origin'), 'https://apps.subsoil.dev');
    const firstParty = await metadata.json();
    const [firstPartyCallback] = firstParty.redirect_uris;
    await alice.context.route(url => url.origin + url.pathname === firstPartyCallback,
      route => route.fulfill({ body: 'Local OAuth callback test' }));
    for (const write of [false, true]) {
      const { read_scope, write_scope } = firstParty.workspace;
      const grant = await authorize(alice, firstParty, firstPartyCallback,
        write ? read_scope + ' ' + write_scope : read_scope);
      const claims = JSON.parse(Buffer.from(grant.access_token.split('.')[1], 'base64url'));
      assert.deepEqual(claims.access.map(entry => ({ ...entry, actions: [...entry.actions].sort() })), [{
        type: 'repository', name: alice.repository, actions: write ? ['pull', 'push'] : ['pull'],
      }]);
      assert(![claims.aud].flat().includes('subsoil-registrar'));
    }
    console.log('The first-party client received separate pull and push grants for the verified account’s workspace.');
    const account = await fetch(issuer + '/oauth2/account');
    assert.equal(account.status, 200);
    assert.match(await account.text(), /src="\/brand\/logo\.svg"/);
    const brand = await fetch(issuer + '/brand/logo.svg');
    assert.equal(brand.headers.get('content-type'), 'image/svg+xml');
    await alice.page.getByText('Workspace apps', { exact: true }).click();
    await checkAppCatalog(alice.page);
    const registration = alice.page.locator('#register-app');
    const publishCallback = editor + 'index.html';
    assert.equal((await preflightForEditor()).status, 403, 'an app origin needs an enabled registration');
    await registration.getByLabel('App domain').fill(appDomain);
    await registration.getByRole('button', { name: 'Find apps' }).click();
    await alice.page.getByRole('button', { name: 'Enable Text editor' }).waitFor();
    assert.equal((await preflightForEditor()).status, 403, 'discovery alone does not allow an origin');
    const registered = alice.page.waitForResponse(reply =>
      reply.url() === files + '/workspaces/' + alice.id + '/apps' && reply.request().method() === 'POST');
    await alice.page.getByRole('button', { name: 'Enable Text editor' }).click();
    const registeredReply = await registered;
    assert.equal(registeredReply.status(), 201, await registeredReply.text());
    const app = await registeredReply.json();
    assert.deepEqual(app.redirect_uris, [editor, publishCallback]);
    await alice.page.getByText('App enabled.', { exact: false }).waitFor();
    const copyable = JSON.parse(await alice.page.locator('#app-config-json').textContent());
    assert.deepEqual(copyable.redirect_uris, app.redirect_uris);
    const allowedOrigin = await preflightForEditor();
    assert.equal(allowedOrigin.status, 204);
    assert.equal(allowedOrigin.headers.get('access-control-allow-origin'), new URL(editor).origin);
    const viewer = await register(alice, 'preview');
    assert.notEqual(viewer.client_id, app.client_id);
    assert.equal(viewer.domain, app.domain);
    const query = tag => '/handoff/applications?' + new URLSearchParams({ repository: alice.repository, reference: tag });
    const matched = await (await http(files, query('notes-v1'), alice.token)).json();
    assert.equal(matched.applications.length, 2);
    assert.deepEqual(matched.applications.find(item => item.id === viewer.id).launches, { view: { intent: 'view' } });
    const restricted = await (await http(files, query('review-v1'), alice.token)).json();
    assert.deepEqual(restricted.applications.map(item => item.launches), [{ view: { intent: 'view' } }]);
    assert.deepEqual((await (await http(files, query('checklist-v1'), alice.token)).json()).applications, []);

    const page = await open(app, alice, 'edit');
    await page.locator('#connect textarea').fill(JSON.stringify({
      issuer, registry, repository: alice.repository, client_id: app.client_id,
      redirect_uri: editor, handles: app.handles
    }));
    await page.getByRole('button', { name: 'Connect', exact: true }).click();
    const access = tokenResponse(page);
    await page.getByRole('button', { name: 'Sign in to open' }).click();
    const consent = page.locator('#consent-form button[value=allow]');
    await consent.waitFor({ timeout: 5000 }).catch(() => {});
    if (await consent.isVisible()) await consent.click();
    const appToken = (await (await access).json()).access_token;
    await page.locator('#file').waitFor();
    await page.locator('#contents').fill('Revision published by the independent demo editor.');
    await page.locator('#publish input').fill('notes-v2');
    await page.getByRole('button', { name: 'Push to workspace' }).click();
    await page.getByText('Published notes-v2.', { exact: false }).waitFor();
    await alice.page.getByRole('link', { name: 'My workspace', exact: true }).click();
    await alice.page.getByRole('link', { name: 'notes-v2', exact: true }).waitFor();
    console.log('One domain registered two apps and enabled its registry origin. The editor opened and published directly to Zot.');

    const bobCatalog = await (await http(registry, '/v2/_catalog', bob.token)).json();
    assert.deepEqual(bobCatalog.repositories, [bob.repository]);
    const aliceBase = '/v2/' + alice.repository;
    const bobBase = '/v2/' + bob.repository;
    const denied = [401, 403, 404];
    const repositoryScope = 'repository:' + alice.repository;
    const read = await authorize(alice, app, publishCallback, repositoryScope + ':pull');
    assert.equal(read.scope, repositoryScope + ':pull');
    assert.equal((await http(registry, aliceBase + '/manifests/notes-v1', read.access_token)).status, 200);
    assert(denied.includes((await http(registry, aliceBase + '/blobs/uploads/', read.access_token, 'POST')).status));
    const write = await authorize(alice, app, publishCallback, repositoryScope + ':pull ' + repositoryScope + ':push');
    const scopes = write.scope.split(/\s+/);
    assert(scopes.every(scope => scope.startsWith(repositoryScope + ':')));
    assert.deepEqual(scopes.flatMap(scope => scope.slice(repositoryScope.length + 1).split(',')).sort(), ['pull', 'push']);
    const ownManifest = await (await http(registry, aliceBase + '/manifests/notes-v2', write.access_token)).text();
    const manifestHeaders = { 'Content-Type': 'application/vnd.oci.image.manifest.v1+json' };
    assert.equal((await http(registry, aliceBase + '/manifests/repository-scope', write.access_token, 'PUT', ownManifest, manifestHeaders)).status, 201);
    assert(denied.includes((await http(registry, bobBase + '/manifests/notes-v1', write.access_token)).status));
    assert(denied.includes((await http(registry, bobBase + '/manifests/foreign', write.access_token, 'PUT', ownManifest, manifestHeaders)).status));
    const wrongUser = await authorize(bob, app, publishCallback, repositoryScope + ':pull', 400);
    assert.equal(wrongUser.error, 'access_denied');
    assert(denied.includes((await http(registry, aliceBase + '/tags/list', bob.token)).status));
    assert(denied.includes((await http(registry, aliceBase + '/manifests/notes-v1', bob.token)).status));
    assert(denied.includes((await http(registry, aliceBase + '/blobs/uploads/', bob.token, 'POST')).status));
    assert(denied.includes((await http(registry, bobBase + '/manifests/notes-v1', appToken)).status));
    const secretVersion = await (await http(registry, aliceBase + '/manifests/notes-v2', alice.token)).json();
    const layer = secretVersion.layers[0].digest;
    assert(denied.includes((await http(registry, aliceBase + '/blobs/' + layer, bob.token)).status));
    const mount = new URLSearchParams({ from: alice.repository, mount: layer });
    const mountResponse = await http(registry, bobBase + '/blobs/uploads/?' + mount, bob.token, 'POST');
    assert.notEqual(mountResponse.status, 201, 'cross-workspace blob mount');
    assert(denied.includes((await http(registry, bobBase + '/blobs/' + layer, bob.token)).status));
    assert.equal((await http(files, '/workspaces/' + alice.id + '/apps', bob.token)).status, 403);
    assert.equal((await http(files, '/workspaces/' + alice.id + '/apps', appToken)).status, 403);
    const request = new URLSearchParams({ service: 'zot', scope: 'repository:' + alice.repository + ':pull,push repository:' + bob.repository + ':pull,push' });
    const native = await fetch(issuer + '/oauth2/registry?' + request, {
      headers: { Authorization: 'Basic ' + Buffer.from(bob.name + ':' + password).toString('base64') }
    });
    assert.equal(native.status, 200);
    const { token } = await native.json();
    assert(denied.includes((await http(registry, aliceBase + '/tags/list', token)).status));
    assert.equal((await http(registry, bobBase + '/tags/list', token)).status, 200);
    const bobManifest = await (await http(registry, bobBase + '/manifests/notes-v1', token)).text();
    assert.equal((await http(registry, bobBase + '/manifests/cli-v2', token, 'PUT', bobManifest,
      { 'Content-Type': 'application/vnd.oci.image.manifest.v1+json' })).status, 201);
    console.log('Workspace boundaries held at the registry for both browser and OCI-native tokens.');
    await checkProjectFiles(browser, alice);
    await checkVersionStatus(browser);
    const appsEndpoint = '/workspaces/' + alice.id + '/apps';
    const enabledApps = await (await http(files, appsEndpoint, alice.token)).json();
    for (const enabled of enabledApps) {
      assert.equal((await http(files, appsEndpoint + '/' + enabled.id, alice.token, 'DELETE')).status, 204);
    }
    assert.equal((await preflightForEditor()).status, 403, 'removing the final app removes direct browser access');
  } finally {
    await browser.close();
  }
}

main().catch(error => { console.error(error); process.exitCode = 1; });
