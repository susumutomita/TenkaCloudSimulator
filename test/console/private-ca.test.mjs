import test from 'node:test';
import assert from 'node:assert/strict';
import {authorityValidity, pemBlockCount, privateCARead} from '../../tools/console/src/private-ca.mjs';

const arn = 'arn:aws:acm-pca:us-east-1:000000000000:certificate-authority/0f8d2c1a-3b4e-4c5d-8e9f-a1b2c3d4e5f6';
const service = {jsonVersion: '1.1', targetPrefix: 'ACMPrivateCA'};
const pem = (label, body = 'TUlJQg==') => `-----BEGIN ${label}-----\n${body}\n-----END ${label}-----`;

// A request double that records what the helper sent and answers with one body.
function answering(status, body) {
  const calls = [];
  const request = async (path, options) => {
    calls.push({path, options});
    return {ok: status >= 200 && status < 300, status, json: async () => body};
  };
  return {request, calls};
}

test('a read names the official operation, the authority and the Region', async () => {
  const {request, calls} = answering(200, {Csr: pem('CERTIFICATE REQUEST') + '\n'});
  const file = await privateCARead(request, service, 'ap-northeast-1', arn, 'csr');
  assert.deepEqual(file, {name: '0f8d2c1a-3b4e-4c5d-8e9f-a1b2c3d4e5f6.csr', text: pem('CERTIFICATE REQUEST') + '\n'});
  assert.equal(calls.length, 1);
  assert.equal(calls[0].path, '/');
  assert.equal(calls[0].options.method, 'POST');
  assert.deepEqual(calls[0].options.headers, {'Content-Type': 'application/x-amz-json-1.1',
    'X-Simulator-Region': 'ap-northeast-1', 'X-Amz-Target': 'ACMPrivateCA.GetCertificateAuthorityCsr'});
  assert.deepEqual(JSON.parse(calls[0].options.body), {CertificateAuthorityArn: arn});
});

test('the certificate and its chain come from one operation as separate files', async () => {
  const body = {Certificate: pem('CERTIFICATE', 'QQ=='), CertificateChain: pem('CERTIFICATE', 'Qg==') + '\n' + pem('CERTIFICATE', 'Qw==')};
  const certificate = answering(200, body), chain = answering(200, body);
  assert.deepEqual(await privateCARead(certificate.request, service, 'us-east-1', arn, 'certificate'),
    {name: '0f8d2c1a-3b4e-4c5d-8e9f-a1b2c3d4e5f6.pem', text: pem('CERTIFICATE', 'QQ==') + '\n'});
  assert.deepEqual(await privateCARead(chain.request, service, 'us-east-1', arn, 'chain'),
    {name: '0f8d2c1a-3b4e-4c5d-8e9f-a1b2c3d4e5f6-chain.pem', text: body.CertificateChain + '\n'});
  for (const sent of [certificate, chain])
    assert.equal(sent.calls[0].options.headers['X-Amz-Target'], 'ACMPrivateCA.GetCertificateAuthorityCertificate');
});

test('a response that is not the expected public PEM is never offered as a file', async () => {
  const refused = {
    'a private key': {Csr: pem('PRIVATE KEY')},
    'a key beside the request': {Csr: pem('CERTIFICATE REQUEST') + '\n' + pem('PRIVATE KEY')},
    'text before the block': {Csr: 'note\n' + pem('CERTIFICATE REQUEST')},
    'a certificate where a request belongs': {Csr: pem('CERTIFICATE')},
    'two requests': {Csr: pem('CERTIFICATE REQUEST') + '\n' + pem('CERTIFICATE REQUEST')},
    'no member': {},
    'a member that is not text': {Csr: {value: pem('CERTIFICATE REQUEST')}},
  };
  for (const [name, body] of Object.entries(refused))
    await assert.rejects(privateCARead(answering(200, body).request, service, 'us-east-1', arn, 'csr'),
      /Invalid AWS Private CA response/, name);
  await assert.rejects(privateCARead(answering(200, {Certificate: pem('CERTIFICATE') + '\n' + pem('CERTIFICATE')}).request,
    service, 'us-east-1', arn, 'certificate'), /Invalid AWS Private CA response/);
  await assert.rejects(privateCARead(answering(200, {Certificate: pem('CERTIFICATE')}).request,
    service, 'us-east-1', arn, 'chain'), /no certificate chain/);
});

test('a refusal from the simulator is shown with its own message', async () => {
  const pending = answering(400, {__type: 'InvalidStateException', message: 'The certificate authority has no installed certificate.'});
  await assert.rejects(privateCARead(pending.request, service, 'us-east-1', arn, 'certificate'), /has no installed certificate/);
  await assert.rejects(privateCARead(answering(403, {__type: 'AccessDeniedException'}).request, service, 'us-east-1', arn, 'csr'),
    /AccessDeniedException/);
});

test('an unknown read or an identifier that is not an authority ARN sends nothing', async () => {
  for (const [target, kind] of [[arn, 'privateKey'], [arn, 'constructor'], ['arn:aws:acm-pca:us-east-1:000000000000:certificate-authority/../x', 'csr'], [undefined, 'csr']]) {
    const {request, calls} = answering(200, {Csr: pem('CERTIFICATE REQUEST')});
    await assert.rejects(privateCARead(request, service, 'us-east-1', target, kind), /Unknown AWS Private CA read/);
    assert.equal(calls.length, 0);
  }
});

test('PEM text counts only whole blocks of the requested label', () => {
  assert.equal(pemBlockCount(pem('CERTIFICATE'), 'CERTIFICATE'), 1);
  assert.equal(pemBlockCount(pem('CERTIFICATE') + '\n' + pem('CERTIFICATE') + '\n', 'CERTIFICATE'), 2);
  assert.equal(pemBlockCount(pem('CERTIFICATE REQUEST'), 'CERTIFICATE'), 0);
  assert.equal(pemBlockCount('-----BEGIN CERTIFICATE-----\n-----END CERTIFICATE-----', 'CERTIFICATE'), 0);
  assert.equal(pemBlockCount(undefined, 'CERTIFICATE'), 0);
});

test('validity is read from the installed certificate and counted in whole days', () => {
  const start = Date.UTC(2026, 10, 6, 11) / 1000, end = Date.UTC(2026, 10, 16, 12) / 1000;
  const now = Date.UTC(2026, 10, 6, 12);
  assert.deepEqual(authorityValidity({Status: 'PENDING_CERTIFICATE'}, now), {status: 'PENDING_CERTIFICATE', installed: false});
  assert.deepEqual(authorityValidity({Status: 'ACTIVE', NotBefore: start, NotAfter: end}, now),
    {status: 'ACTIVE', installed: true, notBefore: start * 1000, notAfter: end * 1000, expired: false, remainingDays: 10});
  assert.equal(authorityValidity({Status: 'ACTIVE', NotBefore: start, NotAfter: end}, now + 1).remainingDays, 9);
  assert.deepEqual(authorityValidity({Status: 'ACTIVE', NotBefore: start, NotAfter: end}, end * 1000).expired, false);
  assert.deepEqual(authorityValidity({Status: 'EXPIRED', NotBefore: start, NotAfter: end}, end * 1000 + 1),
    {status: 'EXPIRED', installed: true, notBefore: start * 1000, notAfter: end * 1000, expired: true, remainingDays: 0});
  assert.deepEqual(authorityValidity({Status: 'ACTIVE', NotBefore: '2026-11-06', NotAfter: end}, now), {status: 'ACTIVE', installed: false});
  assert.deepEqual(authorityValidity(null, now), {status: '', installed: false});
});
