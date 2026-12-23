const endpoint = '/_simulator/providers/gcp/cloudprofiler/v2';
const reference = '/_simulator/docs/gcp-profiler.html';
const projectID = /^[a-z][a-z0-9-]{4,28}[a-z0-9]$/;

// Discovery is presentation only. The native service independently checks its owner.
export function profilerScope(scope) {
  return scope?.console === true && projectID.test(scope.project ?? '') && scope.endpoint === endpoint
    && scope.reference === reference && Array.isArray(scope.methods) && scope.methods.includes('list') ? scope : null;
}

const text = value => typeof value === 'string' && value !== '';

// One row for the table. The size is that of the stored gzip bytes.
function row(item, prefix) {
  const bytes = item?.profileBytes, labels = item?.deployment?.labels ?? {};
  if (!text(item?.name) || !item.name.startsWith(prefix) || !text(item.profileType) || !text(item.deployment?.target)
      || !text(item.startTime) || !text(bytes) || typeof labels !== 'object') throw Error('Invalid saved profile.');
  return {name: item.name, id: item.name.slice(prefix.length), type: item.profileType, target: item.deployment.target,
    labels, startTime: item.startTime, size: bytes.length / 4 * 3 - (bytes.match(/=*$/)[0].length)};
}

export function cloudProfiler(request, capability) {
  const scope = profilerScope(capability);
  if (!scope) throw Error('Cloud Profiler is unavailable for this identity.');
  const parent = 'projects/' + scope.project + '/profiles';
  return {
    async list(pageToken, signal) {
      const query = new URLSearchParams({pageSize: '25'});
      if (pageToken) query.set('pageToken', pageToken);
      const response = await request(endpoint + '/' + parent + '?' + query, {method: 'GET', redirect: 'error', signal});
      const data = await response.json();
      signal?.throwIfAborted();
      if (!Array.isArray(data?.profiles) || typeof (data.nextPageToken ?? '') !== 'string') throw Error('Invalid profile list response.');
      return {profiles: data.profiles.map(item => row(item, parent + '/')), nextPageToken: data.nextPageToken ?? ''};
    },
  };
}
