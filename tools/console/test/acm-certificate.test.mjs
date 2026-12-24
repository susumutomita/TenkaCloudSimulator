import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {acmCertificateAction, acmCertificateOperations, acmCertificateRead, acmListInput, acmListKeyTypes, acmRevocationReasons, certificateValidity, pemBlockCount} from '../src/acm-certificate.mjs';

const arn = 'arn:aws:acm:us-east-1:000000000000:certificate/0f8d2c1a-3b4e-4c5d-8e9f-a1b2c3d4e5f6';
const service = {jsonVersion: '1.1', targetPrefix: 'CertificateManager'};
const pem = (label, body = 'TUlJQg==') => `-----BEGIN ${label}-----\n${body}\n-----END ${label}-----`;

function answering(status, body) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    return {ok: status >= 200 && status < 300, status, json: async () => body};
  };
  return {request, calls};
}

test('a read names GetCertificate, the certificate and the Region', async () => {
  const {request, calls} = answering(200, {Certificate: pem('CERTIFICATE') + '\n'});
  const file = await acmCertificateRead(request, service, 'ap-northeast-1', arn, 'certificate');
  assert.deepEqual(file, {name: '0f8d2c1a-3b4e-4c5d-8e9f-a1b2c3d4e5f6.pem', text: pem('CERTIFICATE') + '\n'});
  assert.equal(calls.length, 1);
  assert.deepEqual(calls[0].options.headers, {'Content-Type': 'application/x-amz-json-1.1',
    'X-Simulator-Region': 'ap-northeast-1', 'X-Amz-Target': 'CertificateManager.GetCertificate'});
  assert.deepEqual(JSON.parse(calls[0].options.body), {CertificateArn: arn});
});

test('the chain is a separate file of one or more certificates', async () => {
  const body = {Certificate: pem('CERTIFICATE', 'QQ=='), CertificateChain: pem('CERTIFICATE', 'Qg==') + '\n' + pem('CERTIFICATE', 'Qw==')};
  assert.deepEqual(await acmCertificateRead(answering(200, body).request, service, 'us-east-1', arn, 'chain'),
    {name: '0f8d2c1a-3b4e-4c5d-8e9f-a1b2c3d4e5f6-chain.pem', text: body.CertificateChain + '\n'});
  await assert.rejects(acmCertificateRead(answering(200, {Certificate: pem('CERTIFICATE')}).request, service, 'us-east-1', arn, 'chain'), /no certificate chain/);
});

test('a response that is not public certificate PEM is never offered as a file', async () => {
  const refused = {
    'a private key': {Certificate: pem('PRIVATE KEY')},
    'an encrypted private key': {Certificate: pem('ENCRYPTED PRIVATE KEY')},
    'a key beside the certificate': {Certificate: pem('CERTIFICATE') + '\n' + pem('PRIVATE KEY')},
    'text before the block': {Certificate: 'note\n' + pem('CERTIFICATE')},
    'two certificates': {Certificate: pem('CERTIFICATE') + '\n' + pem('CERTIFICATE')},
    'no member': {},
    'a member that is not text': {Certificate: {value: pem('CERTIFICATE')}},
  };
  for (const [name, body] of Object.entries(refused))
    await assert.rejects(acmCertificateRead(answering(200, body).request, service, 'us-east-1', arn, 'certificate'),
      /Invalid AWS Certificate Manager response/, name);
  await assert.rejects(acmCertificateRead(answering(200, {CertificateChain: pem('PRIVATE KEY')}).request, service, 'us-east-1', arn, 'chain'),
    /Invalid AWS Certificate Manager response/);
});

test('a refusal from the simulator is shown with its own message', async () => {
  const pending = answering(400, {__type: 'RequestInProgressException', message: 'The certificate request is pending validation.'});
  await assert.rejects(acmCertificateRead(pending.request, service, 'us-east-1', arn, 'certificate'), /pending validation/);
  await assert.rejects(acmCertificateRead(answering(403, {__type: 'AccessDeniedException'}).request, service, 'us-east-1', arn, 'certificate'), /AccessDeniedException/);
});

test('an unknown read, such as an export, or an identifier that is not a certificate ARN sends nothing', async () => {
  for (const [target, kind] of [[arn, 'privateKey'], [arn, 'export'], [arn, 'constructor'], ['arn:aws:acm:us-east-1:000000000000:certificate/../x', 'certificate'], [undefined, 'certificate']]) {
    const {request, calls} = answering(200, {Certificate: pem('CERTIFICATE')});
    await assert.rejects(acmCertificateRead(request, service, 'us-east-1', target, kind), /Unknown AWS Certificate Manager read/);
    assert.equal(calls.length, 0);
  }
});

test('PEM text counts only whole blocks of the requested label', () => {
  assert.equal(pemBlockCount(pem('CERTIFICATE') + '\n' + pem('CERTIFICATE') + '\n', 'CERTIFICATE'), 2);
  assert.equal(pemBlockCount(pem('CERTIFICATE REQUEST'), 'CERTIFICATE'), 0);
  assert.equal(pemBlockCount('-----BEGIN CERTIFICATE-----\n-----END CERTIFICATE-----', 'CERTIFICATE'), 0);
  assert.equal(pemBlockCount(undefined, 'CERTIFICATE'), 0);
});

test('validity is read from the certificate and counted in whole days', () => {
  const start = Date.UTC(2026, 10, 6, 11) / 1000, end = Date.UTC(2026, 10, 16, 12) / 1000;
  const now = Date.UTC(2026, 10, 6, 12);
  assert.deepEqual(certificateValidity({Status: 'PENDING_VALIDATION'}, now), {status: 'PENDING_VALIDATION', issued: false});
  assert.deepEqual(certificateValidity({Status: 'ISSUED', NotBefore: start, NotAfter: end}, now),
    {status: 'ISSUED', issued: true, notBefore: start * 1000, notAfter: end * 1000, expired: false, remainingDays: 10});
  assert.equal(certificateValidity({Status: 'ISSUED', NotBefore: start, NotAfter: end}, now + 1).remainingDays, 9);
  assert.deepEqual(certificateValidity({Status: 'EXPIRED', NotBefore: start, NotAfter: end}, end * 1000 + 1),
    {status: 'EXPIRED', issued: true, notBefore: start * 1000, notAfter: end * 1000, expired: true, remainingDays: 0});
  assert.deepEqual(certificateValidity({Status: 'ISSUED', NotBefore: '2026-11-06', NotAfter: end}, now), {status: 'ISSUED', issued: false});
  assert.deepEqual(certificateValidity(null, now), {status: '', issued: false});
});

test('the certificate list asks for every key type the simulator stores', () => {
  const model = JSON.parse(readFileSync(new URL('../../../internal/aws/catalog/models/acm.json', import.meta.url), 'utf8'));
  assert.deepEqual([...acmListKeyTypes], model.shapes.KeyAlgorithm.enum);
  const acm = {model: 'acm'};
  const input = acmListInput(acm, {name: 'ListCertificates'});
  assert.deepEqual(input, {Includes: {keyTypes: model.shapes.KeyAlgorithm.enum}});
  input.Includes.keyTypes.pop();
  assert.equal(acmListInput(acm, {name: 'ListCertificates'}).Includes.keyTypes.length, 7);
  assert.deepEqual(acmListInput(acm, {name: 'ListTagsForCertificate'}), {});
  assert.deepEqual(acmListInput({model: 'acm-pca'}, {name: 'ListCertificates'}), {});
  assert.deepEqual(acmListInput(undefined, undefined), {});
});

test('the catalog list request sends the ACM list input', () => {
  const source = readFileSync(new URL('../src/catalog.jsx', import.meta.url), 'utf8');
  const body = name => source.slice(source.indexOf(name), source.indexOf(name) + 1000);
  assert.match(body(' function listInput('), /return \{\.\.\.acmListInput\(service,list\),/);
  const load = source.slice(source.indexOf(' async function load('), source.indexOf(' async function load(') + 4000);
  assert.match(load, /input=list&&listInput\(list,token,owner,values,ancestor\);[^]*const page=await call\(list,input\);/);
});

function scripted(answers) {
  const calls = [];
  const request = async (path, options) => {
    const operation = options.headers['X-Amz-Target'].split('.')[1];
    calls.push({operation, input: JSON.parse(options.body)});
    const answer = answers[operation](calls.length);
    return {ok: answer.status < 300, status: answer.status, text: async () => answer.text};
  };
  return {request, calls};
}

test('the panel needs every operation it calls', () => {
  assert.deepEqual(acmCertificateOperations, ['GetCertificate', 'DescribeCertificate', 'RenewCertificate', 'RevokeCertificate']);
});

test('renew accepts the empty answer of RenewCertificate and reads the certificate again', async () => {
  for (const text of ['', '{}']) {
    const {request, calls} = scripted({
      RenewCertificate: () => ({status: 200, text}),
      DescribeCertificate: () => ({status: 200, text: JSON.stringify({Certificate: {CertificateArn: arn, Serial: '02', Status: 'ISSUED'}})}),
    });
    const detail = await acmCertificateAction(request, service, 'us-east-1', arn, 'renew');
    assert.equal(detail.Serial, '02');
    assert.deepEqual(calls.map(call => call.operation), ['RenewCertificate', 'DescribeCertificate']);
    assert.deepEqual(calls[0].input, {CertificateArn: arn});
  }
});

test('revoke sends one of the documented reasons and reports a refusal', async () => {
  assert.deepEqual(acmRevocationReasons, ['UNSPECIFIED', 'AFFILIATION_CHANGED', 'SUPERSEDED', 'CESSATION_OF_OPERATION']);
  const ok = scripted({
    RevokeCertificate: () => ({status: 200, text: JSON.stringify({CertificateArn: arn})}),
    DescribeCertificate: () => ({status: 200, text: JSON.stringify({Certificate: {CertificateArn: arn, Status: 'REVOKED', RevocationReason: 'SUPERSEDED'}})}),
  });
  assert.equal((await acmCertificateAction(ok.request, service, 'us-east-1', arn, 'revoke', 'SUPERSEDED')).Status, 'REVOKED');
  assert.deepEqual(ok.calls[0].input, {CertificateArn: arn, RevocationReason: 'SUPERSEDED'});
  const none = scripted({});
  await assert.rejects(acmCertificateAction(none.request, service, 'us-east-1', arn, 'revoke', 'KEY_COMPROMISE'), /Choose a revocation reason/);
  await assert.rejects(acmCertificateAction(none.request, service, 'us-east-1', arn, 'revoke', null), /Choose a revocation reason/);
  assert.equal(none.calls.length, 0);
  const refused = scripted({RevokeCertificate: () => ({status: 400, text: JSON.stringify({__type: 'ConflictException', message: 'Only a certificate that was exported can be revoked; delete it instead.'})})});
  await assert.rejects(acmCertificateAction(refused.request, service, 'us-east-1', arn, 'revoke', 'UNSPECIFIED'), /was exported/);
  const garbled = scripted({RenewCertificate: () => ({status: 502, text: '<html>'})});
  await assert.rejects(acmCertificateAction(garbled.request, service, 'us-east-1', arn, 'renew'), /HTTP 502/);
});

test('an action never trusts a detail of another certificate or an unknown action', async () => {
  const other = scripted({
    RenewCertificate: () => ({status: 200, text: ''}),
    DescribeCertificate: () => ({status: 200, text: JSON.stringify({Certificate: {CertificateArn: arn.replace('a1b2', 'ffff')}})}),
  });
  await assert.rejects(acmCertificateAction(other.request, service, 'us-east-1', arn, 'renew'), /Invalid AWS Certificate Manager response/);
  await assert.rejects(acmCertificateAction(other.request, service, 'us-east-1', 'arn:aws:acm:us-east-1:000000000000:certificate/x', 'renew'), /Unknown AWS Certificate Manager certificate/);
  await assert.rejects(acmCertificateAction(other.request, service, 'us-east-1', arn, 'delete'), /Unknown AWS Certificate Manager action/);
});
