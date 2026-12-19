// Pure helpers of the HealthOmics reference genome panel.

export const SERVICE = 'omics';

// Success bodies may be empty.
export function parseBody(text) {
  return text ? JSON.parse(text) : {};
}

export function errorText(status, body) {
  return body?.message || 'HTTP ' + status;
}

// The console's shared request function throws Error("<status>: <message>")
// for a refused call; failureAnswer turns that back into a status and body.
export function failureAnswer(error) {
  const match = /^(\d{3}): ([\s\S]*)$/.exec(error?.message || '');
  if (!match) throw error;
  return {status: Number(match[1]), ok: false, body: {message: match[2]}};
}

const id = value => encodeURIComponent(value);

export const paths = {
  stores: token => '/referencestores' + (token ? '?nextToken=' + id(token) : ''),
  references: (store, token) => '/referencestore/' + id(store) + '/references' + (token ? '?nextToken=' + id(token) : ''),
  jobs: (store, token) => '/referencestore/' + id(store) + '/importjobs' + (token ? '?nextToken=' + id(token) : ''),
  job: (store, job) => '/referencestore/' + id(store) + '/importjob/' + id(job),
  start: store => '/referencestore/' + id(store) + '/importjob',
  metadata: (store, ref) => '/referencestore/' + id(store) + '/reference/' + id(ref) + '/metadata',
  index: (store, ref) => '/referencestore/' + id(store) + '/reference/' + id(ref) + '?partNumber=1&file=INDEX',
  reference: (store, ref) => '/referencestore/' + id(store) + '/reference/' + id(ref),
};

// collectPages follows nextToken until the last page; fetchPage(token)
// resolves to one List body. The first page is requested without a token and
// a repeated token stops with an error.
export async function collectPages(fetchPage, member) {
  const items = [];
  const seen = new Set();
  let token;
  for (;;) {
    const body = await fetchPage(token);
    items.push(...(body[member] || []));
    token = body.nextToken;
    if (!token) return items;
    if (seen.has(token)) throw Error('The service repeated a page token.');
    seen.add(token);
  }
}

// listAll POSTs an empty filter to a list path for every page.
export function listAll(request, region, signal, path, member) {
  return collectPages(async token => {
    let response;
    try {
      response = await request(path(token), {method: 'POST', signal, body: '{}',
        headers: {'Content-Type': 'application/json', 'X-Simulator-Service': SERVICE, 'X-Simulator-Region': region}});
    } catch (error) {
      if (error?.name === 'AbortError') throw error;
      const answer = failureAnswer(error);
      throw Error(errorText(answer.status, answer.body));
    }
    return parseBody(await response.text());
  }, member);
}

// startBody is the StartReferenceImportJob body of the form; the import role
// and every field are sent exactly as typed.
export function startBody(form) {
  const source = {sourceFile: form.sourceFile.trim(), name: form.name.trim()};
  if (form.description.trim()) source.description = form.description.trim();
  return {roleArn: form.roleArn.trim(), sources: [source]};
}

export function canStart(form) {
  return /^s3:\/\/[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]\/.+/.test(form.sourceFile.trim()) && form.name.trim().length >= 3 && /^arn:/.test(form.roleArn.trim());
}

// Per store: the references, the jobs and the selected reference's detail.
// Each section keeps its own error, and an answer for a store or reference
// that is no longer selected is ignored.
export function selectStore(store) {
  return {store: store || '', references: [], referencesError: null, jobs: [], jobsError: null, reference: '', detail: null, detailError: null};
}

export function listsResult(state, store, references, jobs) {
  if (state.store !== store) return state;
  return {...state, references: references.items, referencesError: references.error, jobs: jobs.items, jobsError: jobs.error};
}

export function selectReference(state, reference) {
  return {...state, reference: reference || '', detail: null, detailError: null};
}

export function detailResult(state, store, reference, detail, error) {
  if (state.store !== store || state.reference !== reference) return state;
  return {...state, detail: error ? null : detail, detailError: error || null};
}

// regionSession keeps one list load per panel. Beginning a load aborts the
// previous one, and only the latest load may update the panel.
export function regionSession() {
  let current = null;
  return {
    begin(key) {
      current?.controller.abort();
      current = {key, controller: new AbortController()};
      return current;
    },
    isCurrent(session) {
      return current === session && !session.controller.signal.aborted;
    },
    end() {
      current?.controller.abort();
      current = null;
    },
  };
}

export function sourceRows(job) {
  return (job?.sources || []).map((s, i) => ({key: i + ':' + s.sourceFile, file: s.sourceFile, name: s.name, status: s.status, message: s.statusMessage || '', referenceId: s.referenceId || ''}));
}
