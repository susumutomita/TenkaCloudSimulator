// Which native requests of the catalog view change state. The view holds the
// service picker while such a request is in flight, whichever panel sent it.
const readOperation = /^(?:Batch)?(?:Get|List|Describe|Search|Lookup|Query|Scan|Select|Head|Filter|Preview|Validate|Estimate)(?![a-z])/;
const readPath = /^(?:batch-?)?(?:get|list(?!ener)|describe|search|verify)/i;
// A last part that begins so may still be a name that the user chose, as in
// /target-policies/{policyName}. It is an operation only where nothing but an
// optional version precedes it, after one of these parts, or in these services.
const readAfter = new Set(['actionTargets', 'agentspaces', 'associations', 'cardvalidationdata', 'custom-data-identifiers', 'filters', 'findings', 'goals', 'graphs', 'identities', 'insights',
  'listings', 'logsources', 'mac', 'member', 'members', 'recommendations', 'standards',
  'tasks']);
const readUnder = new Set(['datastore', 'geofencing', 'jobs', 'tracking']);
// Lists of Control Catalog, Ground Station, AWS IoT, VPC Lattice and AWS DevOps Agent.
const readWhole = /^(?:common-controls|domains|objectives|contacts|audit\/findings|targetgroups\/[^/]+\/listtargets|journal\/agent-space\/[^/]+\/(?:executions|journalRecords))$/;

function operationName({headers = {}, body}) {
  const target = Object.entries(headers).find(([name]) => name.toLowerCase() === 'x-amz-target')?.[1];
  if (target) return String(target).split('.').at(-1);
  if (typeof body !== 'string' && !(body instanceof URLSearchParams)) return '';
  return new URLSearchParams(body).get('Action') ?? '';
}

// A REST request names no operation. Only a POST can be a read, and then the
// last part of its path says so, as in /list-flows. Cloud Directory and Nova
// Act never write with POST. An unclear request counts as a write: it holds the
// picker for the time of one request.
export function changesState(path, options = {}) {
  const method = (options.method ?? 'GET').toUpperCase();
  if (method === 'GET' || method === 'HEAD') return false;
  const operation = operationName(options);
  if (operation) return !readOperation.test(operation);
  if (method !== 'POST') return true;
  // The media address of Kinesis Video is absolute.
  const parts = new URL(path, 'http://127.0.0.1').pathname.split('/').filter(Boolean);
  if (parts[0] === 'amazonclouddirectory' || parts[0] === 'workflow-definitions') return false;
  if (readWhole.test(parts.join('/'))) return false;
  // InvokeRestApi of Amazon MWAA names the method that Airflow gets in its body.
  if (parts[0] === 'restapi' && parts.length === 2) return JSON.parse(options.body ?? '{}').Method !== 'GET';
  const before = parts.at(-2);
  return !readPath.test(parts.at(-1) ?? '') ||
    !(before === undefined || /^v\d+$/.test(before) || readAfter.has(before) || readUnder.has(parts[0]));
}
