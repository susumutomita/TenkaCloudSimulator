// AppRun (shared) uses a fixed, zone-independent control API. The host request
// supplies the authenticated identity. The public Basic value only selects Sakura.
const endpoint = '/_simulator/providers/sakura/cloud/api/apprun/1.0/apprun/api/';
const marker = 'Basic ' + btoa('TCSIMSAKURA:dummy-local-only');
const numeric = ['timeout_seconds', 'port', 'min_scale', 'max_scale', 'scale_target_concurrency'];

export function sakuraAppRunEndpoint(capabilities) {
  const scope = capabilities?.sakuraAppRun;
  return Array.isArray(capabilities?.providers) && capabilities.providers.includes('sakura') &&
    scope?.console === true && scope.service === 'AppRun (shared) configuration' &&
    scope.endpoint === endpoint ? endpoint : null;
}

function check(ok) {
  if (!ok) throw new Error('Invalid AppRun configuration');
}

const validID = id => typeof id === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(id);
function applicationPath(id) {
  check(validID(id));
  return 'applications/' + id;
}

const text = value => typeof value === 'string' && value.length > 0;
const timestamp = value => text(value) && /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{6}Z$/.test(value) && Number.isFinite(Date.parse(value));

function summary(row, version = false) {
  check(validID(row?.id) && text(row.name) && row.status === 'UnHealthy' && (version || row.public_url === '') &&
    timestamp(row.created_at));
  const {id, name, status, created_at} = row;
  return {id, name, status, created_at};
}

// A single default page contains all five applications or all five versions.
function rows(page, versions = false) {
  const {data, meta} = page ?? {};
  check(Array.isArray(data) && data.length <= 5 && meta?.page_num === 1 &&
    meta.object_total === data.length && (!versions || data.length > 0));
  const items = data.map(row => summary(row, versions));
  check(new Set(items.map(row => row.id)).size === items.length);
  return items;
}

function settings(source) {
  return Object.fromEntries(numeric.map(key => {
    check(Number.isSafeInteger(source[key]));
    return [key, source[key]];
  }));
}

// Project only visible fields, never the environment, registry account or probe.
function project(row) {
  const app = summary(row);
  check(Array.isArray(row.components) && row.components.length === 1);
  const component = row.components[0];
  const image = component?.deploy_source?.container_registry?.image;
  check([image, component?.name, component?.max_cpu, component?.max_memory].every(text));
  return {...app, ...settings(row), component: component.name, image,
    max_cpu: component.max_cpu, max_memory: component.max_memory};
}

function shares(data, versions) {
  check(Array.isArray(data) && data.length >= 1 && data.length <= 4);
  const result = data.map(target => {
    const {version_name, is_latest_version, percent} = target ?? {};
    check(versions.some(v => v.name === version_name) && typeof is_latest_version === 'boolean' &&
      Number.isInteger(percent) && percent >= 0 && percent <= 100);
    return {version_name, is_latest_version, percent};
  });
  check(new Set(result.map(row => row.is_latest_version ? null : row.version_name)).size === result.length);
  check(result.reduce((sum, row) => sum + row.percent, 0) === 100);
  return result;
}

export function appRunClient(request, signal) {
  async function call(path, method = 'GET', body) {
    const options = {method, signal, redirect: 'error', headers: {Authorization: marker}};
    if (body !== undefined) {
      options.headers['Content-Type'] = 'application/json';
      options.body = JSON.stringify(body);
    }
    const response = await request(endpoint + path, options);
    check(response?.status === (method === 'POST' ? 201 : method === 'DELETE' ? 204 : 200));
    if (response.status !== 204) return response.json();
  }
  return {
    async list() {
      let user;
      try { user = await call('user'); }
      catch (error) {
        if (error?.status === 404) return null;
        throw error;
      }
      check(user?.limit?.application_count === 5);
      return {limit: user.limit.application_count, apps: rows(await call('applications'))};
    },
    async register() {
      const user = await call('user', 'POST');
      check(user?.limit?.application_count === 5);
    },
    async detail(id) {
      const path = applicationPath(id);
      const app = project(await call(path));
      check(app.id === id);
      const versions = rows(await call(path + '/versions'), true);
      const traffic = shares((await call(path + '/traffics'))?.data, versions);
      return {app, versions, traffic};
    },
    async create(draft) {
      const {name, component, image, max_cpu, max_memory} = draft;
      check([name, component, image, max_cpu, max_memory].every(text));
      const app = project(await call('applications', 'POST', {
        name, ...settings(draft), components: [{name: component, max_cpu, max_memory,
          deploy_source: {container_registry: {image}}}]
      }));
      check(app.name === name);
      return app.id;
    },
    async update(id, changes) {
      // Replacing components would drop settings the console cannot edit.
      const fields = Object.entries(changes);
      check(fields.length > 0 && fields.every(([key, value]) => numeric.includes(key) && Number.isSafeInteger(value)));
      const saved = await call(applicationPath(id), 'PATCH', Object.fromEntries(fields));
      check(saved?.id === id && saved.status === 'UnHealthy' && saved.public_url === '' && timestamp(saved.updated_at) &&
        fields.every(([key, value]) => saved[key] === value));
    },
    async remove(id) {
      await call(applicationPath(id), 'DELETE');
    }
  };
}
