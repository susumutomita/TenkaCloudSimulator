// Reads behind the AWS Certificate Manager certificate panel. GetCertificate
// returns public PEM text only. The console never calls ExportCertificate, and
// this module refuses any response that holds something other than the
// expected CERTIFICATE blocks, so it never offers a private key for download.
export const acmCertificateOperations = ['GetCertificate', 'DescribeCertificate', 'RenewCertificate', 'RevokeCertificate'];

const day = 86400000;

// ListCertificates lists only RSA_1024 and RSA_2048 certificates unless
// Includes.keyTypes names others, so the catalog list asks for every key type
// the simulator stores: the whole KeyAlgorithm enum of the model, as the AWS
// console also lists ECDSA certificates.
export const acmListKeyTypes = Object.freeze(['RSA_1024', 'RSA_2048', 'RSA_3072', 'RSA_4096', 'EC_prime256v1', 'EC_secp384r1', 'EC_secp521r1']);

// acmListInput is the extra input of the catalog's list request for one
// service and list operation, and is empty for every other one.
export function acmListInput(service, operation) {
  return service?.model === 'acm' && operation?.name === 'ListCertificates' ? {Includes: {keyTypes: [...acmListKeyTypes]}} : {};
}

// pemBlockCount counts the PEM blocks of one label in a text made only of
// such blocks, and returns 0 for any other text.
export function pemBlockCount(text, label) {
  if (typeof text !== 'string') return 0;
  const block = new RegExp('-----BEGIN ' + label + '-----\\n(?:[A-Za-z0-9+/=]+\\n)+-----END ' + label + '-----', 'g');
  const found = text.match(block) || [];
  return found.length && found.join('\n') === text.trim() ? found.length : 0;
}

function certificateId(arn) {
  const id = typeof arn === 'string' ? arn.split(':certificate/')[1] : '';
  return /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/.test(id || '') ? id : '';
}

// acmCertificateRead fetches the certificate or its chain and names the file it
// is saved as. kind is certificate or chain.
export async function acmCertificateRead(request, service, region, arn, kind, signal) {
  const member = {certificate: 'Certificate', chain: 'CertificateChain'}[Object.hasOwn({certificate: 1, chain: 1}, kind) ? kind : ''];
  const id = certificateId(arn);
  if (!member || !id) throw Error('Unknown AWS Certificate Manager read.');
  const response = await request('/', {
    method: 'POST', signal, redirect: 'error',
    headers: {'Content-Type': 'application/x-amz-json-' + service.jsonVersion, 'X-Simulator-Region': region,
      'X-Amz-Target': service.targetPrefix + '.GetCertificate'},
    body: JSON.stringify({CertificateArn: arn}),
  });
  const output = await response.json();
  if (!response.ok) throw Error(output.message || output.__type || String(response.status));
  const text = output[member];
  if (kind === 'chain' && text === undefined) throw Error('This certificate has no certificate chain.');
  const count = pemBlockCount(text, 'CERTIFICATE');
  if (!count || kind === 'certificate' && count !== 1) throw Error('Invalid AWS Certificate Manager response.');
  return {name: id + (kind === 'chain' ? '-chain.pem' : '.pem'), text: text.trim() + '\n'};
}

// certificateValidity projects the status and the validity window from a
// DescribeCertificate result. The JSON protocol carries epoch seconds.
export function certificateValidity(detail, now) {
  const time = value => typeof value === 'number' && Number.isFinite(value) ? Math.round(value * 1000) : null;
  const notBefore = time(detail?.NotBefore), notAfter = time(detail?.NotAfter);
  const status = typeof detail?.Status === 'string' ? detail.Status : '';
  if (notBefore === null || notAfter === null) return {status, issued: false};
  return {status, issued: true, notBefore, notAfter, expired: now > notAfter,
    remainingDays: now > notAfter ? 0 : Math.floor((notAfter - now) / day)};
}

// The reasons RevokeCertificate accepts: the four the ACM user guide page
// "Revoke an AWS Certificate Manager public certificate" lists.
export const acmRevocationReasons = Object.freeze(['UNSPECIFIED', 'AFFILIATION_CHANGED', 'SUPERSEDED', 'CESSATION_OF_OPERATION']);

async function acmCall(request, service, region, operation, input, signal) {
  const response = await request('/', {
    method: 'POST', signal, redirect: 'error',
    headers: {'Content-Type': 'application/x-amz-json-' + service.jsonVersion, 'X-Simulator-Region': region,
      'X-Amz-Target': service.targetPrefix + '.' + operation},
    body: JSON.stringify(input),
  });
  const text = await response.text();
  let output = {};
  if (text.trim()) {
    try {
      output = JSON.parse(text);
    } catch {
      throw Error('HTTP ' + response.status);
    }
  }
  if (!response.ok) throw Error(output.message || output.Message || output.__type || 'HTTP ' + response.status);
  return output;
}

// acmCertificateAction renews or revokes one certificate and reads it again,
// so the panel shows the stored result. RenewCertificate answers with an empty
// body. The detail read must name the same certificate.
export async function acmCertificateAction(request, service, region, arn, action, reason, signal) {
  if (!certificateId(arn)) throw Error('Unknown AWS Certificate Manager certificate.');
  if (action === 'renew') {
    await acmCall(request, service, region, 'RenewCertificate', {CertificateArn: arn}, signal);
  } else if (action === 'revoke') {
    if (!acmRevocationReasons.includes(reason)) throw Error('Choose a revocation reason.');
    await acmCall(request, service, region, 'RevokeCertificate', {CertificateArn: arn, RevocationReason: reason}, signal);
  } else {
    throw Error('Unknown AWS Certificate Manager action.');
  }
  const detail = (await acmCall(request, service, region, 'DescribeCertificate', {CertificateArn: arn}, signal)).Certificate;
  if (detail?.CertificateArn !== arn) throw Error('Invalid AWS Certificate Manager response.');
  return detail;
}
