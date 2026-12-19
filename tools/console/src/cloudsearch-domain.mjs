// Presentation helpers for the CloudSearch index panel. The service answers
// the Query protocol with XML; these functions only read what it returned.
const entities = {'&lt;': '<', '&gt;': '>', '&amp;': '&', '&quot;': '"', '&apos;': "'"};
const decode = text => text.replace(/&(?:lt|gt|amp|quot|apos);/g, match => entities[match]);

// parseXml reads the small, declaration-led documents of the Query protocol
// into {name, text, children}. It rejects anything that is not one element.
export function parseXml(source) {
  const text = String(source ?? '').replace(/^\s*<\?xml[^>]*\?>/, '').trim();
  const tokens = text.match(/<[^>]+>|[^<]+/g) ?? [];
  const stack = [{name: '', text: '', children: []}];
  for (const token of tokens) {
    if (token.startsWith('</')) {
      if (stack.length < 2) throw Error('Unbalanced XML');
      stack.pop();
    } else if (token.startsWith('<')) {
      const name = /^<([A-Za-z_][\w.-]*)/.exec(token)?.[1];
      if (!name) throw Error('Unexpected XML');
      const node = {name, text: '', children: []};
      stack.at(-1).children.push(node);
      if (!token.endsWith('/>')) stack.push(node);
    } else {
      stack.at(-1).text += decode(token);
    }
  }
  if (stack.length !== 1 || stack[0].children.length !== 1) throw Error('Expected one XML root');
  return stack[0].children[0];
}

const child = (node, name) => node?.children.find(item => item.name === name);
const value = (node, ...path) => path.reduce((current, name) => child(current, name), node)?.text.trim();
const members = node => (node?.children ?? []).filter(item => item.name === 'member');

// failureMessage turns an XML error document or an empty body into text.
export function failureMessage(status, source) {
  try {
    const root = parseXml(source);
    const message = value(root, 'Error', 'Message');
    if (message) return value(root, 'Error', 'Code') + ': ' + message;
  } catch { /* fall through to the status */ }
  return 'HTTP ' + status;
}

export function actionBody(action, params = {}) {
  const form = new URLSearchParams({Action: action, Version: '2013-01-01'});
  for (const [key, item] of Object.entries(params)) form.append(key, item);
  return form.toString();
}

export function indexFieldRows(source) {
  const list = child(child(parseXml(source), 'DescribeIndexFieldsResult'), 'IndexFields');
  return members(list).map(item => ({
    name: value(item, 'Options', 'IndexFieldName'),
    type: value(item, 'Options', 'IndexFieldType'),
    returnEnabled: value(item, 'Options', 'TextOptions', 'ReturnEnabled') !== 'false',
    state: value(item, 'Status', 'State'),
    pendingDeletion: value(item, 'Status', 'PendingDeletion') === 'true',
    version: Number(value(item, 'Status', 'UpdateVersion')),
  }));
}

export function domainSummary(source, name) {
  const list = child(child(parseXml(source), 'DescribeDomainsResult'), 'DomainStatusList');
  const status = members(list).find(item => value(item, 'DomainName') === name);
  if (!status) return null;
  return {
    requiresIndexDocuments: value(status, 'RequiresIndexDocuments') === 'true',
    docEndpoint: value(status, 'DocService', 'Endpoint') ?? null,
    searchEndpoint: value(status, 'SearchService', 'Endpoint') ?? null,
  };
}

export function indexedFieldNames(source) {
  return members(child(child(parseXml(source), 'IndexDocumentsResult'), 'FieldNames')).map(item => item.text.trim());
}

export const validDomainName = name => /^[a-z][a-z0-9-]{2,27}$/.test(name);
export const validFieldName = name => /^[a-z][a-z0-9_]{2,63}$/.test(name) && name !== 'score';
