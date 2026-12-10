// Native AWS Audit Manager calls and the state of the assessment panel.
// Every value shown comes from a response of the simulator's own REST API.
export const auditManagerOperations = ['ListAssessments', 'GetAssessment', 'GetEvidenceFoldersByAssessment', 'GetEvidenceByEvidenceFolder',
  'BatchImportEvidenceToAssessmentControl', 'AssociateAssessmentReportEvidenceFolder', 'DisassociateAssessmentReportEvidenceFolder',
  'CreateAssessmentReport', 'ListAssessmentReports'];

// A longer chain of tokens than this is a broken server, not a long list.
const maxPages = 50;

export function auditManagerAvailable(service) {
  return service?.model === 'auditmanager' && auditManagerOperations.every(operation => service.operations?.includes(operation));
}

// An answer with an empty body (HTTP 200 with {} or nothing at all) is an empty object.
export async function auditCall(request, region, method, path, query, body, signal) {
  const search = new URLSearchParams(query || {}).toString();
  const response = await request(path + (search ? '?' + search : ''), {method, signal, redirect: 'error',
    headers: {'X-Simulator-Service': 'auditmanager', 'X-Simulator-Region': region, ...(body ? {'Content-Type': 'application/json'} : {})},
    ...(body ? {body: JSON.stringify(body)} : {})});
  const text = await response.text();
  let parsed = {};
  if (text.trim()) { try { parsed = JSON.parse(text); } catch { parsed = null; } }
  if (response.ok === false) throw Error(parsed && (parsed.message || parsed.Message) || 'Audit Manager returned HTTP ' + response.status + '.');
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) throw Error('Invalid Audit Manager response.');
  return parsed;
}

// Follows nextToken until the list ends, keeping the order of the API.
export async function auditPages(request, region, path, member, row, signal) {
  const rows = [], tokens = new Set();
  let token = '';
  for (let page = 0; ; page++) {
    if (page === maxPages) throw Error('Audit Manager returned more pages than the console reads.');
    const output = await auditCall(request, region, 'GET', path, token ? {nextToken: token} : null, null, signal);
    if (!Array.isArray(output[member])) throw Error('Invalid Audit Manager list.');
    for (const item of output[member]) rows.push(row(item));
    token = output.nextToken;
    if (token === undefined || token === null) return rows;
    if (typeof token !== 'string' || !token || tokens.has(token) || !output[member].length) throw Error('Invalid Audit Manager page token.');
    tokens.add(token);
  }
}

const text = value => typeof value === 'string' ? value : '';
const count = value => Number.isInteger(value) && value >= 0 ? value : 0;
// rest-json timestamps are epoch seconds.
export const auditTime = value => typeof value === 'number' && Number.isFinite(value) ? new Date(Math.round(value * 1000)).toISOString() : '';

export function assessmentRow(item) {
  if (!item || typeof item.id !== 'string' || !item.id) throw Error('Invalid Audit Manager assessment.');
  return {id: item.id, name: text(item.name), status: text(item.status), created: auditTime(item.creationTime)};
}

// The controls of an assessment, one row per control set and control.
export function controlRows(assessment) {
  const rows = [];
  for (const set of assessment?.framework?.controlSets || [])
    for (const control of set.controls || [])
      rows.push({key: set.id + '\u0000' + control.id, controlSetId: text(set.id), controlId: text(control.id), name: text(control.name), status: text(control.status),
        evidence: count(control.evidenceCount), selected: count(control.assessmentReportEvidenceCount)});
  return rows;
}

export function folderRow(item) {
  if (!item || typeof item.id !== 'string' || !item.id) throw Error('Invalid Audit Manager evidence folder.');
  return {id: item.id, name: text(item.name), controlSetId: text(item.controlSetId), controlName: text(item.controlName), total: count(item.totalEvidence), selected: count(item.assessmentReportSelectionCount)};
}

export function evidenceRow(item) {
  if (!item || typeof item.id !== 'string' || !item.id) throw Error('Invalid Audit Manager evidence.');
  return {id: item.id, time: auditTime(item.time), source: text(item.dataSource), content: (item.resourcesIncluded || []).map(resource => text(resource?.value)).join('\n'),
    selected: item.assessmentReportSelection === 'Yes'};
}

export function reportRow(item) {
  if (!item || typeof item.id !== 'string' || !item.id) throw Error('Invalid Audit Manager assessment report.');
  return {id: item.id, name: text(item.name), assessmentName: text(item.assessmentName), status: text(item.status), author: text(item.author), created: auditTime(item.creationTime)};
}

const reportName = /^[a-zA-Z0-9-_.]{1,300}$/;
export function reportInput(name, description) {
  if (!reportName.test(String(name ?? ''))) return {error: 'report-name'};
  const body = {name: String(name)};
  if (String(description ?? '').trim()) body.description = String(description);
  return {body};
}

export function evidenceInput(value) {
  const response = String(value ?? '');
  if (!response.trim() || response.length > 1000) return {error: 'evidence-text'};
  return {body: {manualEvidence: [{textResponse: response}]}};
}

const empty = () => ({rows: [], error: '', loading: false});
const segment = value => encodeURIComponent(value);

// createAudit keeps the panel's state. Each section (assessments, the selected
// assessment, the opened folder, reports) has its own request and its own
// error, so a later request or a success message never hides an earlier
// failure. Selecting another assessment or folder aborts the load in flight
// and clears what was shown for the previous one; an answer for a previous
// selection is dropped. A write names the assessment whose detail is shown.
// A notice is {type, code, detail} for the panel to word, or {type, message}
// with the service's own error message.
export function createAudit(request, region, publish = () => {}) {
  const state = {assessments: empty(), reports: empty(), selected: '', detail: {id: '', assessment: null, controls: [], folders: [], error: '', loading: false},
    folder: {id: '', controlSetId: '', ...empty()}, notice: null, busy: false};
  const active = {};
  let closed = false;
  const emit = () => { if (!closed) publish({...state}); };
  // begin aborts the section's request in flight and returns the new one's signal and a check that it is still current.
  const begin = name => {
    active[name]?.abort();
    const controller = active[name] = new AbortController();
    return {signal: controller.signal, current: () => !closed && active[name] === controller};
  };
  async function list(name, path, member, row) {
    const {signal, current} = begin(name);
    state[name] = {...state[name], loading: true, error: ''};
    emit();
    try {
      const rows = await auditPages(request, region, path, member, row, signal);
      if (current()) state[name] = {rows, error: '', loading: false};
    } catch (error) {
      if (current()) state[name] = {rows: [], error: error.message, loading: false};
    }
    emit();
  }
  const loadAssessments = () => list('assessments', '/assessments', 'assessmentMetadata', assessmentRow);
  const loadReports = () => list('reports', '/assessmentReports', 'assessmentReports', reportRow);
  function clearFolder() {
    active.folder?.abort();
    active.folder = null;
    state.folder = {id: '', controlSetId: '', ...empty()};
  }
  async function loadDetail(id) {
    const {signal, current} = begin('detail');
    try {
      const [assessment, folders] = await Promise.all([auditCall(request, region, 'GET', '/assessments/' + segment(id), null, null, signal),
        auditPages(request, region, '/assessments/' + segment(id) + '/evidenceFolders', 'evidenceFolders', folderRow, signal)]);
      if (current()) state.detail = {id, assessment: assessment.assessment || null, controls: controlRows(assessment.assessment), folders, error: '', loading: false};
    } catch (error) {
      if (current()) state.detail = {id, assessment: null, controls: [], folders: [], error: error.message, loading: false};
    }
    emit();
  }
  async function select(id) {
    state.selected = id;
    clearFolder();
    state.detail = {id, assessment: null, controls: [], folders: [], error: '', loading: !!id};
    if (!id) { active.detail?.abort(); active.detail = null; emit(); return; }
    emit();
    await loadDetail(id);
  }
  async function loadFolder(id, controlSetId) {
    const {signal, current} = begin('folder');
    try {
      const rows = await auditPages(request, region, '/assessments/' + segment(state.detail.id) + '/controlSets/' + segment(controlSetId) + '/evidenceFolders/' + segment(id) + '/evidence', 'evidence', evidenceRow, signal);
      if (current()) state.folder = {id, controlSetId, rows, error: '', loading: false};
    } catch (error) {
      if (current()) state.folder = {id, controlSetId, rows: [], error: error.message, loading: false};
    }
    emit();
  }
  async function openFolder(id) {
    const row = state.detail.folders.find(candidate => candidate.id === id);
    if (!row) { clearFolder(); emit(); return; }
    state.folder = {id, controlSetId: row.controlSetId, rows: [], error: '', loading: true};
    emit();
    await loadFolder(id, row.controlSetId);
  }
  // write runs one change for the assessment whose detail is loaded and shown,
  // then reads that assessment again unless another one was selected meanwhile.
  async function write(parsed, send, done, alsoReports) {
    const id = state.detail.id;
    if (state.busy || !id || id !== state.selected || state.detail.loading || !state.detail.assessment) return false;
    if (parsed.error) { state.notice = {type: 'error', code: parsed.error}; emit(); return false; }
    state.busy = true; state.notice = null;
    emit();
    try {
      const result = await send(id, parsed.body);
      state.notice = {type: 'success', ...done(result)};
    } catch (error) {
      state.notice = {type: 'error', message: error.message};
    }
    state.busy = false;
    emit();
    const reloads = [];
    if (state.selected === id) {
      const folder = state.folder;
      reloads.push(loadDetail(id).then(() => (state.selected === id && folder.id && state.folder.id === folder.id) ? loadFolder(folder.id, folder.controlSetId) : null));
    }
    if (alsoReports) reloads.push(loadReports());
    await Promise.all(reloads);
    return state.notice.type === 'success';
  }
  const importText = (controlSetId, controlId, value) => write(evidenceInput(value),
    (id, body) => auditCall(request, region, 'POST', '/assessments/' + segment(id) + '/controlSets/' + segment(controlSetId) + '/controls/' + segment(controlId) + '/evidence', null, body),
    () => ({code: 'evidence-added'}));
  const setFolderSelection = (folderId, on) => write({body: {evidenceFolderId: folderId}},
    (id, body) => auditCall(request, region, 'PUT', '/assessments/' + segment(id) + (on ? '/associateToAssessmentReport' : '/disassociateFromAssessmentReport'), null, body),
    () => ({code: on ? 'folder-added' : 'folder-removed'}));
  const generate = (name, description) => write(reportInput(name, description),
    (id, body) => auditCall(request, region, 'POST', '/assessments/' + segment(id) + '/reports', null, body),
    result => ({code: 'report', detail: text(result.assessmentReport?.name) + ': ' + text(result.assessmentReport?.status)}), true);
  function close() {
    closed = true;
    for (const controller of Object.values(active)) controller?.abort();
  }
  return {state, loadAssessments, loadReports, select, openFolder, importText, setFolderSelection, generate, close};
}
