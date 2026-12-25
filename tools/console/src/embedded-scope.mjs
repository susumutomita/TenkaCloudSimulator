// Embed only views whose service operations go through the supplied transport.
// Do not mount standalone login, handoff, or terminal clients in an embed.
const services = ['s3', 'iam', 'lambda', 'logs', 'cloudtrail'];
const routes = new Set(['home', ...services]);

export function embeddedConsoleRoute(id) {
  return routes.has(id) ? id : 'home';
}

export function embeddedConsoleCapabilities(capabilities) {
  if (typeof capabilities?.principal !== 'string' || !capabilities.principal.trim()) {
    throw new TypeError('An explicit authenticated console principal is required');
  }
  const scope = capabilities.consoleScope;
  return {
    principal: capabilities?.principal,
    persistence: capabilities?.persistence,
    // Native handoffs require an origin-bound client and do not have an
    // embedded equivalent. Never reinterpret a handoff as an ordinary session.
    ...(scope ? {consoleScope: scope} : {}),
    services: scope ? {} : Object.fromEntries(
      services.filter(key => Object.hasOwn(capabilities?.services ?? {}, key))
        .map(key => [key, capabilities.services[key]]),
    ),
  };
}
