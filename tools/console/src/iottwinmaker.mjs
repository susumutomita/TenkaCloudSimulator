// Pure helpers for the AWS IoT TwinMaker panel. The panel calls the same rest-json API as SDKs and Scalar.

export const pageSize = 25;

/** Parse a response body; a 204 or other empty body is an empty object, never an error. */
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  const value = JSON.parse(text);
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('Unexpected IoT TwinMaker response.');
  return value;
}

/** Error text of a failure; the service sends message or Message. */
export function errorText(status, body) {
  return body.message || body.Message || 'HTTP ' + status;
}

/** One rest-json request routed to IoT TwinMaker in a Region; a body is sent as JSON. */
export function serviceRequest(path, region, method = 'GET', body) {
  const headers = {'X-Simulator-Service': 'iottwinmaker', 'X-Simulator-Region': region};
  const options = {method, headers};
  if (body !== undefined) {
    headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(body);
  }
  return {path, options};
}

const segment = value => encodeURIComponent(value);

export function entitiesPath(workspace) {
  return '/workspaces/' + segment(workspace) + '/entities-list';
}

export function entityPath(workspace, entity) {
  return '/workspaces/' + segment(workspace) + '/entities/' + segment(entity);
}

export function componentTypesPath(workspace) {
  return '/workspaces/' + segment(workspace) + '/component-types-list';
}

/** The body of a list page: the first page carries no token. */
export function pageBody(size, token) {
  return token ? {maxResults: size, nextToken: token} : {maxResults: size};
}

/**
 * Read every page of a nextToken-paged list. The first request carries no token; each returned token
 * is sent with the next request. Stops after maxPages and reports that more results exist.
 */
export async function collectPages(fetchPage, maxPages = 20) {
  const pages = [];
  let token;
  do {
    const page = await fetchPage(token);
    pages.push(page);
    token = page.nextToken || undefined;
  } while (token && pages.length < maxPages);
  return {pages, truncated: Boolean(token)};
}

/**
 * Page tokens of a paged table: index 0 is the tokenless first page, and the token a page returns is
 * stored at the next page's index. A page without a token drops every later index.
 */
export function storePageToken(tokens, index, nextToken) {
  const out = tokens.slice(0, index + 1);
  if (out.length === 0) out.push(undefined);
  if (nextToken) out[index + 1] = nextToken;
  return out;
}

/** Readable text of a DataValue. */
export function valueText(value) {
  if (!value || typeof value !== 'object') return '';
  if ('stringValue' in value) return value.stringValue;
  for (const key of ['integerValue', 'longValue', 'doubleValue']) if (key in value) return String(value[key]);
  if ('booleanValue' in value) return value.booleanValue ? 'true' : 'false';
  if ('listValue' in value) return '[' + (value.listValue || []).map(valueText).join(', ') + ']';
  if ('mapValue' in value) {
    return '{' + Object.keys(value.mapValue || {}).sort().map(key => key + ': ' + valueText(value.mapValue[key])).join(', ') + '}';
  }
  if ('relationshipValue' in value) {
    const target = value.relationshipValue || {};
    return '→ ' + (target.targetEntityId || '') + (target.targetComponentName ? '/' + target.targetComponentName : '');
  }
  if ('expression' in value) return value.expression;
  return '';
}

/** Readable text of a DataType, including its nested type. */
export function typeText(dataType) {
  if (!dataType) return '';
  return dataType.type + (dataType.nestedType ? '<' + typeText(dataType.nestedType) + '>' : '');
}

/**
 * Property rows of one GetEntity component: the stored value, or else the definition's default marked
 * as such, in name order.
 */
export function propertyRows(component) {
  const properties = component && component.properties ? component.properties : {};
  return Object.keys(properties).sort().map(name => {
    const property = properties[name] || {};
    const definition = property.definition || {};
    const stored = property.value !== undefined;
    return {name, type: typeText(definition.dataType), required: Boolean(definition.isRequiredInEntity), inherited: Boolean(definition.isInherited),
      value: stored ? valueText(property.value) : valueText(definition.defaultValue), fromDefault: !stored && definition.defaultValue !== undefined};
  });
}

/** Component rows of one GetEntity response in name order. */
export function componentRows(entity) {
  const components = entity && entity.components ? entity.components : {};
  return Object.keys(components).sort().map(name => ({name, componentTypeId: components[name].componentTypeId || '', description: components[name].description || ''}));
}

/**
 * One in-flight load per section. start() aborts the previous load and returns its own signal and a
 * live() check, so a response for an earlier selection is never applied after a later one began.
 */
export function latestOnly() {
  let sequence = 0;
  let controller = null;
  return {
    start() {
      if (controller) controller.abort();
      const own = new AbortController();
      controller = own;
      const id = ++sequence;
      return {signal: own.signal, live: () => id === sequence};
    },
    stop() {
      if (controller) controller.abort();
      controller = null;
      sequence++;
    }
  };
}
