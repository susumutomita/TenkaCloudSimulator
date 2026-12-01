const projectID = /^[a-z][a-z0-9-]{4,28}[a-z0-9]$/;
const sinkID = /^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$/;
const record = value => value !== null && typeof value === 'object' && !Array.isArray(value);

export function projectLoggingSinkScope(project, api, collection) {
  const list = collection?.methods?.list, get = collection?.methods?.get;
  return typeof project === 'string' && projectID.test(project) &&
    api?.name === 'logging' && api.version === 'v2' && api.scope === 'project' &&
    api.endpoint === '/_simulator/providers/gcp/logging/' &&
    collection?.id === 'sinks' && collection.schema === 'LogSink' && collection.shortName === true &&
    !collection.parent && !collection.implicit &&
    list?.id === 'projects.sinks.list' && list.httpMethod === 'GET' &&
    list.path === 'v2/projects/{projectsId}/sinks' && list.items === 'sinks' &&
    get?.id === 'projects.sinks.get' && get.httpMethod === 'GET' &&
    get.path === 'v2/projects/{projectsId}/sinks/{sinksId}' ? 'projects/' + project : '';
}

export function loggingSinkName(value) { return typeof value === 'string' && sinkID.test(value); }

export function loggingSinkMatches(data, scope, name) {
  // The existing local GET and owner check bind the project. Local records
  // use a bare name; if a response also identifies a resource, it must agree.
  return !!scope && loggingSinkName(name) && record(data) && data.name === name &&
    (!Object.hasOwn(data,'resourceName') || data.resourceName === scope + '/sinks/' + name);
}

const optional = (value,name,type) => !Object.hasOwn(value,name) || typeof value[name] === type;

export function savedLoggingSink(data) {
  if (!record(data) || typeof data.destination !== 'string' || !optional(data,'description','string') ||
    !optional(data,'filter','string') || !optional(data,'disabled','boolean')) return null;
  const exclusions = Object.hasOwn(data,'exclusions') ? data.exclusions : [];
  if (!Array.isArray(exclusions) || exclusions.some(entry => !record(entry) || typeof entry.filter !== 'string' ||
    !optional(entry,'name','string') || !optional(entry,'description','string') || !optional(entry,'disabled','boolean'))) return null;
  return {
    destination:data.destination, description:data.description, filter:data.filter, disabled:data.disabled,
    exclusions:exclusions.map(({name,description,filter,disabled}) => ({name,description,filter,disabled})),
  };
}
