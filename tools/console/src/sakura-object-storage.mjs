// The management API always uses is1a, including for Tokyo. The host request
// authenticates the caller. The public Basic marker only selects Sakura.
const endpoint = '/_simulator/providers/sakura/cloud/zone/is1a/api/objectstorage/1.0/';
const marker = 'Basic ' + btoa('TCSIMSAKURA:dummy-local-only');
const regions = new Map([['isk01', 'jp-north-1'], ['tky01', 'jp-east-1']]);

export function sakuraObjectStorageEndpoint(capabilities) {
  const scope = capabilities?.sakuraObjectStorage;
  return Array.isArray(capabilities?.providers) && capabilities.providers.includes('sakura') &&
    scope?.console === true && scope.service === 'Object Storage' && scope.endpoint === endpoint ? endpoint : null;
}

function check(ok) {
  if (!ok) throw new Error('Invalid Object Storage configuration');
}

const text = value => typeof value === 'string' && value.length > 0;
const resourceID = value => text(value) && /^[1-9]\d{11}$/.test(value);
const positive = value => Number.isSafeInteger(value) && value > 0;

function sitePath(id) {
  check(regions.has(id));
  return id + '/v2/';
}

function bucketName(name) {
  check(text(name) && /^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$/.test(name));
  return name;
}

function permissionPath(siteID, id) {
  check(positive(id));
  return sitePath(siteID) + 'permissions/' + id;
}

function rows(data, key, project) {
  check(Array.isArray(data));
  const items = Array.from(data, project);
  check(new Set(items.map(item => item[key])).size === items.length);
  return items;
}

function account(data) {
  const {resource_id, created_at} = data ?? {};
  check(resourceID(resource_id) && text(created_at) && /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{6}Z$/.test(created_at) &&
    Number.isFinite(Date.parse(created_at)));
  return {resource_id, created_at};
}

// Accept only the editable fields on input. Project those same fields from
// responses without copying server timestamps or unrelated metadata.
function only(data, keys) {
  return Object.keys(data).length === keys.length && keys.every(key => Object.hasOwn(data, key));
}

function fields(data, input = false) {
  const {display_name, bucket_controls} = data ?? {};
  check(text(display_name) && !/[\r\n\uD800-\uDFFF]/u.test(display_name) && [...display_name].length <= 255);
  check(!input || only(data, ['display_name', 'bucket_controls']));
  check(Array.isArray(bucket_controls) && bucket_controls.length <= 20);
  const controls = rows(bucket_controls, 'bucket_name', item => {
    const {bucket_name, can_read, can_write} = item ?? {};
    check(typeof can_read === 'boolean' && typeof can_write === 'boolean');
    check(!input || only(item, ['bucket_name', 'can_read', 'can_write']));
    return {bucket_name: bucketName(bucket_name), can_read, can_write};
  });
  return {display_name, bucket_controls: controls};
}

function permission(data) {
  check(positive(data?.id));
  return {id: data.id, ...fields(data)};
}

export function objectStorageClient(request, signal) {
  async function call(path, method = 'GET', body, status = 200) {
    const options = {method, signal, redirect: 'error', headers: {Authorization: marker}};
    if (body !== undefined) {
      options.headers['Content-Type'] = 'application/json';
      options.body = JSON.stringify(body);
    }
    const response = await request(endpoint + path, options);
    check(response?.status === status);
    if (status !== 204) return (await response.json())?.data;
  }

  async function savePermission(path, input, id) {
    const body = fields(input, true);
    const saved = permission(await call(path, id ? 'PUT' : 'POST', body, id ? 200 : 201));
    check((!id || saved.id === id) && saved.display_name === body.display_name &&
      saved.bucket_controls.length === body.bucket_controls.length);
    // The service returns controls in bucket order, regardless of input order.
    for (const control of body.bucket_controls) {
      const row = saved.bucket_controls.find(item => item.bucket_name === control.bucket_name);
      check(row?.can_read === control.can_read && row.can_write === control.can_write);
    }
  }

  return {
    async sites() {
      const sites = rows(await call('fed/v1/clusters'), 'id', row => {
        const {id, region, display_name_ja, display_name_en_us} = row ?? {};
        check(regions.has(id) && region === regions.get(id) && text(display_name_ja) && text(display_name_en_us));
        return {id, region, display_name_ja, display_name_en_us};
      });
      check(sites.length > 0);
      return sites;
    },
    async overview(siteID) {
      const base = sitePath(siteID);
      let current = null;
      try { current = account(await call(base + 'account')); }
      catch (error) {
        if (error?.status !== 404) throw error;
      }
      const {num_buckets, num_permissions} = await call(base + 'quota') ?? {};
      check(positive(num_buckets) && positive(num_permissions));
      const quota = {num_buckets, num_permissions};
      if (!current) return {account: null, buckets: [], permissions: [], quota};
      const buckets = rows(await call(base + 'buckets'), 'name', row => {
        check(resourceID(row?.resource_id));
        return {name: bucketName(row.name), resource_id: row.resource_id};
      });
      const permissions = rows(await call(base + 'permissions'), 'id', permission);
      check(buckets.length <= num_buckets && permissions.length <= num_permissions);
      const names = new Set(buckets.map(bucket => bucket.name));
      check(permissions.every(p => p.bucket_controls.every(c => names.has(c.bucket_name))));
      return {account: current, buckets, permissions, quota};
    },
    async usage(siteID, name) {
      const data = await call(sitePath(siteID) + 'buckets/' + bucketName(name) + '/usage');
      const {num_objects_per_bucket, amount_gib_per_bucket} = data ?? {};
      check(Number.isSafeInteger(num_objects_per_bucket) && num_objects_per_bucket >= 0 &&
        Number.isFinite(amount_gib_per_bucket) && amount_gib_per_bucket >= 0);
      return {num_objects_per_bucket, amount_gib_per_bucket};
    },
    async createAccount(siteID) {
      account(await call(sitePath(siteID) + 'account', 'POST', undefined, 201));
    },
    async deleteAccount(siteID) {
      await call(sitePath(siteID) + 'account', 'DELETE', undefined, 204);
    },
    async createBucket(siteID, name) {
      check(regions.has(siteID));
      const saved = await call('fed/v1/buckets/' + bucketName(name), 'PUT', {cluster_id: siteID}, 201);
      check(saved?.cluster_id === siteID && saved.name === name);
    },
    async deleteBucket(siteID, name) {
      check(regions.has(siteID));
      await call('fed/v1/buckets/' + bucketName(name), 'DELETE', {cluster_id: siteID}, 204);
    },
    async createPermission(siteID, input) {
      await savePermission(sitePath(siteID) + 'permissions', input);
    },
    async updatePermission(siteID, id, input) {
      await savePermission(permissionPath(siteID, id), input, id);
    },
    async deletePermission(siteID, id) {
      await call(permissionPath(siteID, id), 'DELETE', undefined, 204);
    }
  };
}
