import assert from 'node:assert/strict';
import {test} from 'node:test';
import {certificateDetail, certificateRows, iotAll, iotCall, iotPageLimit, iotRequest, latestSelection, policyRows, statusActions, thingRows} from '../src/iot-certificates.mjs';

const id = 'a'.repeat(64);
const arn = 'arn:aws:iot:us-east-1:000000000000:cert/' + id;

function answering(...outputs) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    const output = outputs.shift();
    if (output instanceof Error) throw output;
    return {text: async () => output === undefined ? '' : JSON.stringify(output)};
  };
  return {request, calls};
}

test('requests use the official methods, paths, query members and principal header', () => {
  assert.deepEqual(iotRequest('ListCertificates', 'us-east-1', {marker: 'm1'}).path, '/certificates?marker=m1');
  assert.equal(iotRequest('ListCertificates', 'us-east-1', {}).path, '/certificates');
  const created = iotRequest('CreateKeysAndCertificate', 'ap-northeast-1', {setAsActive: false});
  assert.equal(created.method, 'POST');
  assert.equal(created.path, '/keys-and-certificate?setAsActive=false');
  assert.equal(created.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(created.headers['X-Simulator-Service'], 'iot');
  const update = iotRequest('UpdateCertificate', 'us-east-1', {certificateId: id, newStatus: 'REVOKED'});
  assert.equal(update.method, 'PUT');
  assert.equal(update.path, '/certificates/' + id + '?newStatus=REVOKED');
  assert.equal(iotRequest('DeleteCertificate', 'us-east-1', {certificateId: id}).method, 'DELETE');
  const attach = iotRequest('AttachPolicy', 'us-east-1', {policyName: 'p 1', target: arn});
  assert.equal(attach.method, 'PUT');
  assert.equal(attach.path, '/target-policies/p%201');
  assert.deepEqual(JSON.parse(attach.body), {target: arn});
  assert.equal(iotRequest('DetachPolicy', 'us-east-1', {policyName: 'p', target: arn}).method, 'POST');
  assert.equal(iotRequest('ListAttachedPolicies', 'us-east-1', {target: arn}).path, '/attached-policies/' + encodeURIComponent(arn));
  const things = iotRequest('ListPrincipalThings', 'us-east-1', {principal: arn, nextToken: 't'});
  assert.equal(things.path, '/principals/things?nextToken=t');
  assert.equal(things.headers['x-amzn-principal'], arn);
  assert.throws(() => iotRequest('Publish', 'us-east-1', {}), /Unsupported/);
});

test('an empty response body, as UpdateCertificate and DeleteCertificate may send, reads as {}', async () => {
  const {request} = answering(undefined);
  assert.deepEqual(await iotCall(request, 'us-east-1', 'UpdateCertificate', {certificateId: id, newStatus: 'INACTIVE'}), {});
});

test('iotAll sends no token first, then each returned token on the next page', async () => {
  const {request, calls} = answering(
    {certificates: [{certificateId: id}], nextMarker: 'm1'},
    {certificates: [{certificateId: 'b'}], nextMarker: 'm2'},
    {certificates: [{certificateId: 'c'}]});
  const found = await iotAll(request, 'us-east-1', 'ListCertificates', 'certificates', 'marker', 'nextMarker', {}, undefined);
  assert.equal(found.items.length, 3);
  assert.equal(found.truncated, false);
  assert.equal(calls[0].path, '/certificates');
  assert.equal(calls[1].path, '/certificates?marker=m1');
  assert.equal(calls[2].path, '/certificates?marker=m2');
});

test('iotAll follows nextToken in the principal header list and reports truncation', async () => {
  const pages = Array.from({length: iotPageLimit}, () => ({things: ['t'], nextToken: 'more'}));
  const {request, calls} = answering(...pages);
  const found = await iotAll(request, 'us-east-1', 'ListPrincipalThings', 'things', 'nextToken', 'nextToken', {principal: arn}, undefined);
  assert.equal(found.truncated, true);
  assert.equal(calls.length, iotPageLimit);
  assert.equal(calls[1].path, '/principals/things?nextToken=more');
  await assert.rejects(iotAll(answering({}).request, 'us-east-1', 'ListCertificates', 'certificates', 'marker', 'nextMarker', {}, undefined), /Invalid/);
});

test('rows and details accept only well-formed certificates and convert epoch seconds', () => {
  const [row] = certificateRows([{certificateId: id, certificateArn: arn, status: 'ACTIVE', certificateMode: 'SNI_ONLY', creationDate: Date.UTC(2026, 10, 6, 12) / 1000}]);
  assert.equal(row.created, '2026-11-06T12:00:00.000Z');
  assert.equal(row.mode, 'SNI_ONLY');
  assert.throws(() => certificateRows([{certificateId: 'short', certificateArn: arn, status: 'ACTIVE'}]), /Invalid/);
  const detail = certificateDetail({certificateDescription: {certificateId: id, certificateArn: arn, status: 'INACTIVE',
    validity: {notBefore: Date.UTC(2026, 0, 1) / 1000, notAfter: Date.UTC(2049, 11, 31, 23, 59, 59) / 1000}}});
  assert.equal(detail.notAfter, '2049-12-31T23:59:59.000Z');
  assert.equal(detail.modified, '-');
  assert.throws(() => certificateDetail({}), /Invalid/);
  assert.deepEqual(policyRows([{policyName: 'p', policyArn: 'arn:aws:iot:us-east-1:000000000000:policy/p'}]).map(p => p.name), ['p']);
  assert.throws(() => policyRows([{policyName: 'p'}]), /Invalid/);
  assert.deepEqual(thingRows(['t1']), [{name: 't1'}]);
  assert.throws(() => thingRows([1]), /Invalid/);
});

test('a revoked certificate offers no status change', () => {
  assert.deepEqual(statusActions('ACTIVE'), ['INACTIVE', 'REVOKED']);
  assert.deepEqual(statusActions('INACTIVE'), ['ACTIVE', 'REVOKED']);
  assert.deepEqual(statusActions('REVOKED'), []);
});

test('a load for an earlier selection that resolves last is dropped and aborted', async () => {
  const selection = latestSelection();
  const first = selection.begin('certificate-a');
  const second = selection.begin('certificate-b');
  assert.equal(first.controller.signal.aborted, true);
  let shown = '';
  const settle = async (ticket, value, delay) => {
    await new Promise(resolve => setTimeout(resolve, delay));
    if (selection.current(ticket)) shown = value;
  };
  await Promise.all([settle(second, 'b', 1), settle(first, 'a', 5)]);
  assert.equal(shown, 'b');
  selection.clear();
  assert.equal(selection.current(second), false);
  assert.equal(second.controller.signal.aborted, true);
});
