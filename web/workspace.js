'use strict';

window.SubsoilWorkspace = (() => {
  const element = id => document.getElementById(id);
  const panel = element('workspace-apps');
  const form = element('register-app');
  const message = element('app-status');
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
    async function list() {
      const registrations = await call('GET', endpoint);
      element('registered-apps').replaceChildren(...registrations.map(app => {
        const item = document.createElement('li'), name = document.createElement('strong');
        name.textContent = app.name + ' · ' + app.domain + (app.enabled ? '' : ' · Disabled');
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
          item.append(button('Enable ' + choice.name, async () => {
            const app = await call('POST', endpoint, { domain, app_id: choice.id });
            await list();
            item.remove();
            showConfig(app);
            message.textContent = 'App enabled. Copy its configuration into your app.';
            window.dispatchEvent(new Event('subsoil-apps-changed'));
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
