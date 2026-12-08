'use strict';

window.SubsoilWorkspace = (() => {
  const element = id => document.getElementById(id);
  const panel = element('workspace-apps');
  const form = element('register-app');
  const message = element('app-status');
  const availableApps = element('available-workspace-apps');
  const appListings = element('workspace-app-listings');
  let disconnect;

  async function connect(credential) {
    disconnect?.();
    const controller = new AbortController();
    disconnect = () => {
      controller.abort();
      panel.hidden = true;
      element('app-config').hidden = true;
      element('app-config-json').textContent = '';
      element('registered-apps').replaceChildren();
      element('discovered-apps').replaceChildren();
      availableApps.hidden = true;
      appListings.replaceChildren();
    };
    async function call(method, path, data) {
      const response = await fetch(path, {
        method, credentials: 'omit', cache: 'no-store', redirect: 'error', signal: controller.signal,
        headers: { Authorization: 'Bearer ' + await credential(), 'Content-Type': 'application/json' },
        body: data && JSON.stringify(data)
      });
      if (response.status === 204) return;
      const result = await response.json();
      if (!response.ok) throw Error(result.message || 'Couldn’t manage your workspace apps. Try again.');
      return result;
    }
    const workspace = await call('POST', '/workspace');
    if (!workspace || controller.signal.aborted) return;
    const endpoint = '/workspaces/' + encodeURIComponent(workspace.id) + '/apps';
    const showConfig = app => {
      const json = JSON.stringify({ ...app, redirect_uri: app.redirect_uris[0] }, null, 2);
      element('app-config-json').textContent = json;
      element('app-config').hidden = false;
      element('app-config').open = true;
      return json;
    };
    async function act(action) {
      message.textContent = '';
      try { await action(); } catch (error) {
        if (!controller.signal.aborted) message.textContent = error.message;
      }
    }
    function button(label, action) {
      const button = document.createElement('button');
      button.textContent = label;
      button.onclick = () => act(action);
      return button;
    }
    async function enableApp(domain, appID) {
      const app = await call('POST', endpoint, { domain, app_id: appID });
      await list();
      showConfig(app);
      message.textContent = 'App enabled. Copy its configuration into your app.';
      window.dispatchEvent(new Event('subsoil-apps-changed'));
    }
    function catalogCard(listing, enabled) {
      const item = document.createElement('li');
      item.className = 'app-card';
      const heading = document.createElement('div');
      heading.className = 'app-card-heading';
      if (listing.available && listing.icon) {
        const image = document.createElement('img');
        image.className = 'app-card-icon';
        image.src = listing.icon;
        image.alt = '';
        image.width = image.height = 56;
        heading.append(image);
      }
      const title = document.createElement('div');
      const name = document.createElement('h3');
      name.textContent = listing.name;
      const publisher = document.createElement('p');
      publisher.textContent = listing.publisher;
      title.append(name, publisher);
      heading.append(title);
      item.append(heading);
      if (listing.available && listing.description) {
        const description = document.createElement('p');
        description.className = 'app-card-description';
        description.textContent = listing.description;
        item.append(description);
      }
      let action;
      if (!listing.available) {
        action = document.createElement('button');
        action.disabled = true;
        action.textContent = 'Unavailable';
        action.className = 'app-card-action app-card-unavailable';
      } else if (listing.open_url || enabled) {
        action = document.createElement('a');
        action.href = listing.open_url || '#registered-apps';
        action.textContent = listing.open_url ? 'Open' : 'Manage';
        action.className = 'app-card-action';
      } else {
        action = button('Add', () => enableApp(listing.domain, listing.app_id));
        action.className = 'app-card-action app-card-add';
      }
      action.setAttribute('aria-label', listing.available ? action.textContent + ' ' + listing.name : listing.name + ' unavailable');
      item.append(action);
      return item;
    }
    async function list() {
      const registrations = await call('GET', endpoint);
      const listings = workspace.available_apps ?? [];
      availableApps.hidden = listings.length === 0;
      appListings.replaceChildren(...listings.map(listing => {
        const enabled = registrations.some(app => app.enabled && app.domain === listing.domain && app.app_id === listing.app_id);
        return catalogCard(listing, enabled);
      }));
      element('registered-apps').replaceChildren(...registrations.map(app => {
        const item = document.createElement('li'), name = document.createElement('strong');
        const unavailable = !app.enabled || listings.some(listing =>
          !listing.available && listing.domain === app.domain && listing.app_id === app.app_id);
        name.textContent = app.name + ' · ' + app.domain + (unavailable ? ' · Unavailable' : '');
        item.append(name);
        if (app.enabled) {
          item.append(button('Copy app config', async () => {
            await navigator.clipboard.writeText(showConfig(app));
            message.textContent = 'App configuration copied.';
          }), button('Refresh domain', async () => {
            await call('POST', endpoint + '/refresh', { domain: app.domain });
            element('app-config').hidden = true;
            await list();
            message.textContent = 'App list refreshed.';
            window.dispatchEvent(new Event('subsoil-apps-changed'));
          }));
        }
        item.append(button('Remove', async () => {
          await call('DELETE', endpoint + '/' + encodeURIComponent(app.id));
          element('app-config').hidden = true;
          await list();
          message.textContent = 'App removed.';
          window.dispatchEvent(new Event('subsoil-apps-changed'));
        }));
        return item;
      }));
    }
    form.onsubmit = event => {
      event.preventDefault();
      act(async () => {
        const domain = new FormData(form).get('domain');
        const choices = element('discovered-apps');
        choices.replaceChildren();
        const apps = await call('POST', endpoint + '/discover', { domain });
        if (!apps.length) message.textContent = 'This domain has published an empty app list.';
        choices.replaceChildren(...apps.map(choice => {
          const item = document.createElement('li');
          if (choice.description) {
            const description = document.createElement('p');
            description.textContent = choice.description;
            item.append(description);
          }
          item.append(button('Enable ' + choice.name, async () => {
            await enableApp(domain, choice.id);
            item.remove();
          }));
          return item;
        }));
      });
    };
    if (workspace.developer_domain && !form.elements.domain.value) form.elements.domain.value = workspace.developer_domain;
    await list();
    panel.hidden = false;
    return workspace.repository;
  }
  return { connect, disconnect: () => disconnect?.() };
})();
