const endpoint = '/_simulator/providers/gcp/firebasestorage/v1beta';
const storage = '/_simulator/providers/gcp/storage/v1/b';
const methods = ['projects.buckets.addFirebase', 'projects.buckets.list', 'projects.buckets.removeFirebase'];

export function firebaseStorageScope(value) {
  return value?.console === true && /^[a-z][a-z0-9-]{4,28}[a-z0-9]$/.test(value.project ?? '') &&
    /^[1-9]\d{0,19}$/.test(value.projectNumber ?? '') && value.endpoint === endpoint &&
    value.reference === '/_simulator/docs/gcp-firebase-storage.html' &&
    Array.isArray(value.methods) && methods.every(method => value.methods.includes(method)) ? value : null;
}

// The shared request function throws for a refused call. One page holds every
// bucket, because the local Cloud Storage keeps at most 100.
export async function readBuckets(request, scope, signal) {
  const read = async path => (await request(path, {redirect: 'error', signal})).json();
  const links = await read(`${endpoint}/projects/${scope.project}/buckets?pageSize=100`);
  const buckets = await read(`${storage}?${new URLSearchParams({project: scope.project, maxResults: '1000'})}`);
  const parent = `projects/${scope.projectNumber}/buckets/`;
  if (!Array.isArray(links.buckets) || !links.buckets.every(link => link.name?.startsWith(parent)) || !Array.isArray(buckets.items)) {
    throw Error('Unexpected bucket list.');
  }
  const linked = new Set(links.buckets.map(link => link.name.slice(parent.length)));
  return buckets.items.map(bucket => ({name: bucket.name, location: bucket.location, linked: linked.has(bucket.name)}));
}

export function changeLink(request, scope, bucket, linked, signal) {
  return request(`${endpoint}/projects/${scope.project}/buckets/${bucket}:${linked ? 'addFirebase' : 'removeFirebase'}`,
    {method: 'POST', redirect: 'error', signal, headers: {'Content-Type': 'application/json'}, body: '{}'});
}
