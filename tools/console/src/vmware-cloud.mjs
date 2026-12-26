// The screen of VMware Cloud on AWS is made from the description that the
// provider publishes with the capabilities. Nothing here grants authority.
const endpoint = '/_simulator/providers/vmware-cloud';

export function vmwareCloudScope(capabilities) {
  const scope = capabilities?.vmwareCloud;
  return !capabilities?.consoleScope && scope?.console === true && scope.endpoint === endpoint
    && typeof scope.organization === 'string' && /^[0-9a-f-]{36}$/.test(scope.organization)
    && Array.isArray(scope.resources) && scope.resources.length > 0 && Array.isArray(scope.bounds) ? scope : null;
}

// fill replaces each name in braces with its encoded value.
export function fill(template, values) {
  return template.replace(/\{([^}]+)\}/g, (_, name) => encodeURIComponent(values[name] ?? ''));
}

// rowsOf takes the rows of a list out of an answer. A star stands for every
// member of an object.
export function rowsOf(answer, items) {
  if (!items) return Array.isArray(answer) ? answer : [];
  return items.split('.').reduce((nodes, name) => nodes.flatMap(node =>
    name === '*' ? Object.values(node ?? {}) : node?.[name] ?? []), [answer]);
}

export function cell(row, field) {
  const value = field.split('.').reduce((node, name) => node?.[name], row);
  return value === undefined || value === null || value === '' ? '—' : String(value);
}

// formFields lists the inputs of a body. A member of an object keeps the way to it.
export function formFields(fields, parents = []) {
  return fields.flatMap(field => {
    const path = [...parents, field];
    return field.type === 'object' ? formFields(field.fields, path)
      : [{...field, path, key: path.map(step => step.name).join('.'), required: path.every(step => step.required)}];
  });
}

// formBody makes the request from the inputs. An empty input leaves its member
// out, and a list of objects gets the one entry that the form can fill.
export function formBody(fields, form) {
  const body = {};
  for (const field of formFields(fields)) {
    const raw = form[field.key];
    if (raw === undefined || raw === '' || raw === false) continue;
    let node = body;
    for (const step of field.path.slice(0, -1)) {
      node = step.list ? (node[step.name] ??= [{}])[0] : node[step.name] ??= {};
    }
    node[field.name] = field.list ? raw.split(',').map(item => item.trim()).filter(Boolean)
      : field.type === 'integer' ? Number(raw) : raw;
  }
  return body;
}
