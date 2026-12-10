import assert from 'node:assert/strict';
import {test} from 'node:test';
import {assessmentRow, auditCall, auditManagerAvailable, auditManagerOperations, auditPages, auditTime, controlRows, createAudit, evidenceInput,
  evidenceRow, folderRow, reportInput, reportRow} from '../src/auditmanager.mjs';

const region = 'us-east-1';
const A = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa', B = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb', F = 'ffffffff-ffff-4fff-8fff-ffffffffffff', G = '99999999-9999-4999-8999-999999999999';
const answer = value => ({ok: (value.status || 200) < 400, status: value.status || 200, text: async () => value.text ?? (value.body === undefined ? '' : JSON.stringify(value.body))});

// queue answers requests in order.
function queue(...answers) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, ...options});
    const next = answers.shift();
    if (!next) throw Error('unexpected request ' + path);
    return answer(next);
  };
  return {request, calls};
}

// routed answers by path; a route may be a function, or a deferred answer released by the test.
function routed(routes) {
  const calls = [];
  const request = (path, options) => {
    calls.push({path, ...options});
    const route = routes[options.method + ' ' + path];
    if (route === undefined) return Promise.reject(Error('unexpected request ' + options.method + ' ' + path));
    return Promise.resolve(typeof route === 'function' ? route(options) : route).then(answer);
  };
  return {request, calls};
}
function deferred() {
  let release;
  const promise = new Promise(resolve => { release = resolve; });
  return {promise, release};
}
const assessment = (id, name, status = 'ACTIVE') => ({assessment: {metadata: {id, name, status}, framework: {controlSets: [{id: 'Access', controls: [
  {id: 'c1', name: 'MFA of ' + name, status: 'UNDER_REVIEW', evidenceCount: 2, assessmentReportEvidenceCount: 1}]}]}}});
const folders = (...ids) => ({evidenceFolders: ids.map(id => ({id, name: '2026-11-06', controlSetId: 'Access', controlName: 'MFA', totalEvidence: 2, assessmentReportSelectionCount: 1}))});
const settle = () => new Promise(resolve => setTimeout(resolve, 0));

test('the panel needs every operation it calls bound on the Audit Manager model', () => {
  const service = {model: 'auditmanager', operations: [...auditManagerOperations, 'GetControl']};
  assert.equal(auditManagerAvailable(service), true);
  for (const operation of auditManagerOperations)
    assert.equal(auditManagerAvailable({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(auditManagerAvailable({...service, model: 'wellarchitected'}), false);
  assert.equal(auditManagerAvailable(undefined), false);
});

test('a list follows every nextToken, keeps the API order and names the service and Region', async () => {
  const {request, calls} = queue({body: {assessmentMetadata: [{id: A, name: 'one', status: 'ACTIVE', creationTime: Date.UTC(2026, 10, 6, 12, 0, 0, 123) / 1000}], nextToken: 'one'}},
    {body: {assessmentMetadata: [{id: B, name: 'two', status: 'INACTIVE'}], nextToken: 'two'}}, {body: {assessmentMetadata: []}});
  const rows = await auditPages(request, region, '/assessments', 'assessmentMetadata', assessmentRow);
  assert.deepEqual(rows.map(row => row.name + ' ' + row.status), ['one ACTIVE', 'two INACTIVE']);
  assert.equal(rows[0].created, '2026-11-06T12:00:00.123Z');
  assert.deepEqual(calls.map(call => call.path), ['/assessments', '/assessments?nextToken=one', '/assessments?nextToken=two']);
  assert.equal(calls[0].headers['X-Simulator-Service'], 'auditmanager');
  assert.equal(calls[0].headers['X-Simulator-Region'], region);
  assert.equal(calls[0].method, 'GET');
});

test('a repeated token, a token with an empty page, a non-list body and a bad row are refused', async () => {
  const page = token => ({body: {assessmentReports: [{id: A, name: 'r'}], nextToken: token}});
  await assert.rejects(auditPages(queue(page('x'), page('x')).request, region, '/assessmentReports', 'assessmentReports', reportRow), /page token/);
  await assert.rejects(auditPages(queue({body: {assessmentReports: [], nextToken: 'x'}}).request, region, '/assessmentReports', 'assessmentReports', reportRow), /page token/);
  await assert.rejects(auditPages(queue({body: {assessmentReports: 'nope'}}).request, region, '/assessmentReports', 'assessmentReports', reportRow), /Invalid Audit Manager list/);
  await assert.rejects(auditPages(queue({body: {assessmentReports: [{name: 'no id'}]}}).request, region, '/assessmentReports', 'assessmentReports', reportRow), /Invalid Audit Manager assessment report/);
  for (const row of [assessmentRow, folderRow, evidenceRow, reportRow]) assert.throws(() => row({id: ''}), /Invalid Audit Manager/);
  const endless = Array.from({length: 51}, (_, i) => ({body: {assessmentReports: [{id: A}], nextToken: 't' + i}}));
  await assert.rejects(auditPages(queue(...endless).request, region, '/assessmentReports', 'assessmentReports', reportRow), /more pages/);
});

test('an empty 200 body is a success and an error shows the service message', async () => {
  const {request, calls} = queue({body: {}}, {status: 200, text: ''}, {status: 204}, {status: 404, body: {message: 'The assessment x does not exist in this Region.'}},
    {status: 500, text: 'plain'}, {text: '[]'}, {text: 'not json'});
  assert.deepEqual(await auditCall(request, region, 'PUT', '/assessments/x/associateToAssessmentReport', null, {evidenceFolderId: F}), {});
  assert.deepEqual(await auditCall(request, region, 'DELETE', '/assessments/x'), {});
  assert.deepEqual(await auditCall(request, region, 'DELETE', '/assessments/x'), {});
  await assert.rejects(auditCall(request, region, 'GET', '/assessments/x'), /does not exist in this Region/);
  await assert.rejects(auditCall(request, region, 'GET', '/assessments/x'), /HTTP 500/);
  await assert.rejects(auditCall(request, region, 'GET', '/assessments/x'), /Invalid Audit Manager response/);
  await assert.rejects(auditCall(request, region, 'GET', '/assessments/x'), /Invalid Audit Manager response/);
  assert.equal(calls[0].body, JSON.stringify({evidenceFolderId: F}));
  assert.equal(calls[0].headers['Content-Type'], 'application/json');
  assert.equal(calls[1].body, undefined);
});

test('rows show exactly what the API returned', () => {
  assert.equal(auditTime(Date.UTC(2026, 10, 6, 12, 0, 0, 123) / 1000), '2026-11-06T12:00:00.123Z');
  assert.equal(auditTime('2026-11-06'), '');
  assert.deepEqual(controlRows(assessment(A, 'Q4').assessment), [{key: 'Access\u0000c1', controlSetId: 'Access', controlId: 'c1', name: 'MFA of Q4', status: 'UNDER_REVIEW', evidence: 2, selected: 1}]);
  assert.deepEqual(controlRows(undefined), []);
  assert.deepEqual(folderRow(folders(F).evidenceFolders[0]), {id: F, name: '2026-11-06', controlSetId: 'Access', controlName: 'MFA', total: 2, selected: 1});
  assert.deepEqual(evidenceRow({id: G, time: 1, dataSource: 'Manual', assessmentReportSelection: 'Yes', resourcesIncluded: [{value: 'text'}]}),
    {id: G, time: '1970-01-01T00:00:01.000Z', source: 'Manual', content: 'text', selected: true});
  assert.equal(evidenceRow({id: G, assessmentReportSelection: 'No'}).selected, false);
  assert.deepEqual(reportRow({id: G, name: 'r', assessmentName: 'Q4', status: 'FAILED', author: 'me', creationTime: 2}),
    {id: G, name: 'r', assessmentName: 'Q4', status: 'FAILED', author: 'me', created: '1970-01-01T00:00:02.000Z'});
});

test('report and evidence inputs follow the model before any request is sent', () => {
  assert.deepEqual(reportInput('q4-report_1.final', ' '), {body: {name: 'q4-report_1.final'}});
  assert.deepEqual(reportInput('r', 'for the auditor'), {body: {name: 'r', description: 'for the auditor'}});
  for (const name of ['', 'has space', 'a/b', 'x'.repeat(301), undefined]) assert.deepEqual(reportInput(name), {error: 'report-name'});
  assert.deepEqual(evidenceInput('MFA is on'), {body: {manualEvidence: [{textResponse: 'MFA is on'}]}});
  for (const value of ['', '   ', 'x'.repeat(1001), undefined]) assert.deepEqual(evidenceInput(value), {error: 'evidence-text'});
  assert.equal(evidenceInput('x'.repeat(1000)).body.manualEvidence[0].textResponse.length, 1000);
});

test('each section keeps its own error: a failed report list stays while assessments load and a write succeeds', async () => {
  const {request} = routed({'GET /assessments': {body: {assessmentMetadata: [{id: A, name: 'Q4', status: 'ACTIVE'}]}},
    'GET /assessmentReports': {status: 403, body: {message: 'IAM evaluation: explicit-deny'}},
    ['GET /assessments/' + A]: {body: assessment(A, 'Q4')}, ['GET /assessments/' + A + '/evidenceFolders']: {body: folders(F)},
    ['PUT /assessments/' + A + '/associateToAssessmentReport']: {body: {}}});
  const audit = createAudit(request, region);
  await Promise.all([audit.loadAssessments(), audit.loadReports()]);
  assert.equal(audit.state.assessments.rows.length, 1);
  assert.equal(audit.state.assessments.error, '');
  assert.equal(audit.state.reports.error, 'IAM evaluation: explicit-deny');
  await audit.select(A);
  assert.equal(await audit.setFolderSelection(F, true), true);
  assert.deepEqual(audit.state.notice, {type: 'success', code: 'folder-added'});
  // The success of the write and the reload of the assessment did not clear the report list's failure.
  assert.equal(audit.state.reports.error, 'IAM evaluation: explicit-deny');
  assert.equal(audit.state.detail.error, '');
});

test('selecting another assessment aborts the load in flight, clears the previous detail and drops its late answer', async () => {
  const slow = deferred(), slowFolders = deferred();
  const {request, calls} = routed({['GET /assessments/' + A]: () => slow.promise, ['GET /assessments/' + A + '/evidenceFolders']: () => slowFolders.promise,
    ['GET /assessments/' + B]: {body: assessment(B, 'other')}, ['GET /assessments/' + B + '/evidenceFolders']: {body: folders(G)}});
  const seen = [];
  const audit = createAudit(request, region, state => seen.push(state.detail.id + ':' + state.detail.controls.length));
  const first = audit.select(A);
  assert.equal(audit.state.detail.loading, true);
  const signal = calls[0].signal;
  await audit.select(B);
  assert.equal(signal.aborted, true);
  assert.equal(audit.state.detail.id, B);
  assert.equal(audit.state.detail.controls[0].name, 'MFA of other');
  // The first assessment answers last.
  slow.release({body: assessment(A, 'first')});
  slowFolders.release({body: folders(F)});
  await first;
  await settle();
  assert.equal(audit.state.selected, B);
  assert.equal(audit.state.detail.id, B);
  assert.equal(audit.state.detail.controls[0].name, 'MFA of other');
  assert.deepEqual(audit.state.detail.folders.map(row => row.id), [G]);
  // The view never showed the previous assessment's controls under the new selection.
  assert.equal(seen.includes(B + ':0'), true);
  assert.equal(seen.some(entry => entry.startsWith(A) && entry !== A + ':0'), false);
});

test('opening another folder, or another assessment, drops the evidence of the previous folder', async () => {
  const slow = deferred();
  const evidence = (id, value) => ({body: {evidence: [{id, dataSource: 'Manual', resourcesIncluded: [{value}], assessmentReportSelection: 'No'}]}});
  const {request, calls} = routed({['GET /assessments/' + A]: {body: assessment(A, 'Q4')}, ['GET /assessments/' + A + '/evidenceFolders']: {body: folders(F, G)},
    ['GET /assessments/' + A + '/controlSets/Access/evidenceFolders/' + F + '/evidence']: () => slow.promise,
    ['GET /assessments/' + A + '/controlSets/Access/evidenceFolders/' + G + '/evidence']: evidence('e2', 'second folder'),
    ['GET /assessments/' + B]: {body: assessment(B, 'other')}, ['GET /assessments/' + B + '/evidenceFolders']: {body: folders()}});
  const audit = createAudit(request, region);
  await audit.select(A);
  const first = audit.openFolder(F);
  assert.deepEqual([audit.state.folder.id, audit.state.folder.loading, audit.state.folder.rows.length], [F, true, 0]);
  const signal = calls.at(-1).signal;
  await audit.openFolder(G);
  assert.equal(signal.aborted, true);
  slow.release(evidence('e1', 'first folder'));
  await first;
  await settle();
  assert.deepEqual([audit.state.folder.id, audit.state.folder.rows[0].content], [G, 'second folder']);
  // A folder that is not in the loaded detail is never requested.
  const before = calls.length;
  await audit.openFolder('not-listed');
  assert.deepEqual([audit.state.folder.id, calls.length], ['', before]);
  // Another assessment clears the folder that was open.
  await audit.openFolder(G);
  await audit.select(B);
  assert.deepEqual([audit.state.folder.id, audit.state.folder.rows.length, audit.state.detail.folders.length], ['', 0, 0]);
});

test('a write names the assessment whose detail is shown and is refused while another selection is loading', async () => {
  const slow = deferred();
  const {request, calls} = routed({['GET /assessments/' + A]: {body: assessment(A, 'Q4')}, ['GET /assessments/' + A + '/evidenceFolders']: {body: folders(F)},
    ['GET /assessments/' + B]: () => slow.promise, ['GET /assessments/' + B + '/evidenceFolders']: {body: folders()},
    ['POST /assessments/' + A + '/controlSets/Set%20%2F%201/controls/c1/evidence']: {body: {errors: []}},
    ['POST /assessments/' + B + '/reports']: {body: {assessmentReport: {id: G, name: 'r', status: 'COMPLETE'}}}, 'GET /assessmentReports': {body: {assessmentReports: [{id: G, name: 'r', status: 'COMPLETE'}]}}});
  const audit = createAudit(request, region);
  // Nothing is selected: no request.
  assert.equal(await audit.generate('r', ''), false);
  assert.equal(calls.length, 0);
  await audit.select(A);
  assert.equal(await audit.importText('Set / 1', 'c1', ''), false);
  assert.deepEqual(audit.state.notice, {type: 'error', code: 'evidence-text'});
  assert.equal(await audit.importText('Set / 1', 'c1', 'MFA is on'), true);
  const sent = calls.find(call => call.method === 'POST');
  assert.equal(sent.path, '/assessments/' + A + '/controlSets/Set%20%2F%201/controls/c1/evidence');
  assert.equal(sent.body, JSON.stringify({manualEvidence: [{textResponse: 'MFA is on'}]}));
  // B is selected but its detail has not arrived: a report is not generated for A or for B.
  const loading = audit.select(B);
  const before = calls.length;
  assert.equal(await audit.generate('r', ''), false);
  assert.equal(calls.length, before);
  slow.release({body: assessment(B, 'other')});
  await loading;
  assert.equal(await audit.generate('r', ''), true);
  assert.equal(calls.find(call => call.method === 'POST' && call.path.endsWith('/reports')).path, '/assessments/' + B + '/reports');
  assert.deepEqual(audit.state.notice, {type: 'success', code: 'report', detail: 'r: COMPLETE'});
  assert.equal(audit.state.reports.rows[0].status, 'COMPLETE');
});

test('a write that finishes after the selection changed does not replace the new selection, and a failed write is reported', async () => {
  const slow = deferred();
  const {request, calls} = routed({['GET /assessments/' + A]: {body: assessment(A, 'Q4')}, ['GET /assessments/' + A + '/evidenceFolders']: {body: folders(F)},
    ['GET /assessments/' + B]: {body: assessment(B, 'other')}, ['GET /assessments/' + B + '/evidenceFolders']: {body: folders()},
    ['PUT /assessments/' + A + '/disassociateFromAssessmentReport']: () => slow.promise,
    ['PUT /assessments/' + B + '/associateToAssessmentReport']: {status: 404, body: {message: 'The evidenceFolder does not exist in this Region.'}}});
  const audit = createAudit(request, region);
  await audit.select(A);
  const write = audit.setFolderSelection(F, false);
  assert.equal(audit.state.busy, true);
  // A second write while one is running is not sent.
  assert.equal(await audit.setFolderSelection(F, true), false);
  await audit.select(B);
  slow.release({body: {}});
  assert.equal(await write, true);
  assert.equal(calls.filter(call => call.path === '/assessments/' + A).length, 1);
  assert.deepEqual([audit.state.detail.id, audit.state.detail.controls[0].name, audit.state.busy], [B, 'MFA of other', false]);
  assert.deepEqual(audit.state.notice, {type: 'success', code: 'folder-removed'});
  assert.equal(await audit.setFolderSelection(F, true), false);
  assert.deepEqual(audit.state.notice, {type: 'error', message: 'The evidenceFolder does not exist in this Region.'});
});

test('a failed detail load shows its error for that assessment only, and closing aborts what is in flight', async () => {
  const slow = deferred();
  const {request, calls} = routed({['GET /assessments/' + A]: {status: 404, body: {message: 'The assessment does not exist in this Region.'}}, ['GET /assessments/' + A + '/evidenceFolders']: {body: folders()},
    ['GET /assessments/' + B]: {body: assessment(B, 'other')}, ['GET /assessments/' + B + '/evidenceFolders']: {body: folders()}, 'GET /assessments': () => slow.promise});
  let published = 0;
  const audit = createAudit(request, region, () => published++);
  await audit.select(A);
  assert.deepEqual([audit.state.detail.error, audit.state.detail.assessment], ['The assessment does not exist in this Region.', null]);
  assert.equal(await audit.generate('r', ''), false);
  await audit.select(B);
  assert.equal(audit.state.detail.error, '');
  await audit.select('');
  assert.deepEqual([audit.state.selected, audit.state.detail.id, audit.state.detail.loading], ['', '', false]);
  const pending = audit.loadAssessments();
  const count = published;
  audit.close();
  assert.equal(calls.at(-1).signal.aborted, true);
  slow.release({body: {assessmentMetadata: [{id: A}]}});
  await pending;
  assert.deepEqual([audit.state.assessments.rows.length, published], [0, count]);
});
