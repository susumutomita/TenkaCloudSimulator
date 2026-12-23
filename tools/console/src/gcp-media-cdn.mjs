const endpoint = '/_simulator/providers/gcp/networkservices/v1', edge = '/_simulator/providers/gcp/edgecache/';
const identifier = /^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$/;

// Discovery is presentation only. The service checks its owner on every request.
export function mediaCDNScope(value) {
  return value?.console === true && value.endpoint === endpoint && value.delivery === edge + '{service}/{host}/{path}'
    && value.reference === '/_simulator/docs/gcp-media-cdn.html' && typeof value.project === 'string' && identifier.test(value.project) ? value : null;
}

export const shortName = name => name.split('/').at(-1);
export const cacheModes = ['FORCE_CACHE_ALL', 'CACHE_ALL_STATIC', 'USE_ORIGIN_HEADERS', 'BYPASS_CACHE'];

const matchText = rule => [rule.prefixMatch ? rule.prefixMatch + '*' : rule.fullPathMatch || rule.pathTemplateMatch,
  ...(rule.headerMatches || []).map(match => match.headerName), ...(rule.queryParameterMatches || []).map(match => '?' + match.name)].join(' + ');

// The routes of a service in the order in which a request meets them.
export function routesOf(service) {
  const {hostRules, pathMatchers} = service.routing;
  return pathMatchers.flatMap(matcher => {
    const hosts = hostRules.filter(rule => rule.pathMatcher === matcher.name).flatMap(rule => rule.hosts).join(', ');
    return [...matcher.routeRules].sort((a, b) => Number(a.priority) - Number(b.priority)).map(rule => {
      const policy = rule.routeAction?.cdnPolicy, redirect = rule.urlRedirect;
      return {id: matcher.name + '/' + rule.priority, hosts, priority: rule.priority, match: rule.matchRules.map(matchText).join(' | '),
        target: redirect ? '→ ' + [redirect.hostRedirect, redirect.pathRedirect || redirect.prefixRedirect].filter(Boolean).join('') : shortName(rule.origin),
        mode: redirect ? '—' : policy?.cacheMode || 'CACHE_ALL_STATIC', keyset: policy?.signedRequestKeyset ? shortName(policy.signedRequestKeyset) : '—'};
    });
  });
}

export function mediaCDN(request, invoke, scope) {
  const parent = endpoint + '/projects/' + scope.project + '/locations/global/';
  const at = (collection, name) => parent + collection + '/' + encodeURIComponent(name);
  async function call(path, signal, method = 'GET', body) {
    const response = await request(path, {method, signal, redirect: 'error',
      ...(body && {headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)})});
    return response.json();
  }
  // One page holds every resource that a project can have.
  const items = async (collection, signal) => (await call(parent + collection, signal))[collection];
  const create = (collection, parameter, name, body, signal) => call(parent + collection + '?' + new URLSearchParams({[parameter]: name}), signal, 'POST', body);
  return {
    async list(signal) {
      return {services: await items('edgeCacheServices', signal), origins: await items('edgeCacheOrigins', signal), keysets: await items('edgeCacheKeysets', signal)};
    },
    get: (name, signal) => call(at('edgeCacheServices', name), signal),
    createService: ({name, host, origin, mode}, signal) => create('edgeCacheServices', 'edgeCacheServiceId', name, {routing: {
      hostRules: [{hosts: [host], pathMatcher: 'routes'}],
      pathMatchers: [{name: 'routes', routeRules: [{priority: '1', matchRules: [{prefixMatch: '/'}], origin, routeAction: {cdnPolicy: {cacheMode: mode}}}]}]}}, signal),
    createOrigin: ({name, address}, signal) => create('edgeCacheOrigins', 'edgeCacheOriginId', name, {originAddress: address}, signal),
    createKeyset: ({name, key}, signal) => create('edgeCacheKeysets', 'edgeCacheKeysetId', name, {publicKeys: [{id: 'key-1', value: key}]}, signal),
    remove: (collection, name, signal) => call(at(collection, name), signal, 'DELETE'),
    invalidate: (name, {host, path}, signal) => call(at('edgeCacheServices', name) + ':invalidateCache', signal, 'POST', {host, path}),
    // A redirect leads to the local path of its target, so the browser can follow it.
    async send(name, {host, path}, signal) {
      const response = await invoke(edge + name + '/' + host + '/' + path.replace(/^\//, ''), {signal, cache: 'no-store'});
      const header = key => response.headers.get('X-Simulator-Media-CDN-' + key) || '—', body = await response.blob();
      return {status: response.status, cache: header('Cache'), route: header('Route'), origin: header('Origin'), reason: header('Reason'), control: header('Cache-Control'),
        type: response.headers.get('Content-Type') || '—', size: body.size, address: response.url.slice(response.url.indexOf(edge) + edge.length + name.length + 1)};
    },
  };
}
