// Reads behind the AWS Private CA authority panel. Each one returns public PEM
// text. The simulator has no operation that returns a private key, and this
// module refuses any response that holds something other than the expected
// PEM blocks, so the console never offers one for download.
export const privateCAOperations = ['GetCertificateAuthorityCsr', 'GetCertificateAuthorityCertificate'];

const reads = {
  csr: {operation: 'GetCertificateAuthorityCsr', member: 'Csr', label: 'CERTIFICATE REQUEST', suffix: '.csr'},
  certificate: {operation: 'GetCertificateAuthorityCertificate', member: 'Certificate', label: 'CERTIFICATE', suffix: '.pem'},
  chain: {operation: 'GetCertificateAuthorityCertificate', member: 'CertificateChain', label: 'CERTIFICATE', suffix: '-chain.pem'},
};

const day = 86400000;

// pemBlockCount counts the PEM blocks of one label in a text made only of
// such blocks, and returns 0 for any other text.
export function pemBlockCount(text, label) {
  if (typeof text !== 'string') return 0;
  const block = new RegExp('-----BEGIN ' + label + '-----\\n(?:[A-Za-z0-9+/=]+\\n)+-----END ' + label + '-----', 'g');
  const found = text.match(block) || [];
  return found.length && found.join('\n') === text.trim() ? found.length : 0;
}

function authorityId(arn) {
  const id = typeof arn === 'string' ? arn.split(':certificate-authority/')[1] : '';
  return /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/.test(id || '') ? id : '';
}

// privateCARead fetches one PEM text of an authority and names the file it
// is saved as. kind is csr, certificate or chain.
export async function privateCARead(request, service, region, arn, kind, signal) {
  const read = Object.hasOwn(reads, kind) ? reads[kind] : null;
  const id = authorityId(arn);
  if (!read || !id) throw Error('Unknown AWS Private CA read.');
  const response = await request('/', {
    method: 'POST', signal, redirect: 'error',
    headers: {'Content-Type': 'application/x-amz-json-' + service.jsonVersion, 'X-Simulator-Region': region,
      'X-Amz-Target': service.targetPrefix + '.' + read.operation},
    body: JSON.stringify({CertificateAuthorityArn: arn}),
  });
  const output = await response.json();
  if (!response.ok) throw Error(output.message || output.__type || String(response.status));
  const text = output[read.member];
  if (kind === 'chain' && text === undefined) throw Error('This certificate authority has no certificate chain.');
  const count = pemBlockCount(text, read.label);
  if (!count || kind !== 'chain' && count !== 1) throw Error('Invalid AWS Private CA response.');
  return {name: id + read.suffix, text: text.trim() + '\n'};
}

// authorityValidity projects the status and the validity window of the
// installed CA certificate from a DescribeCertificateAuthority result. The
// JSON protocol carries timestamps as epoch seconds.
export function authorityValidity(detail, now) {
  const time = value => typeof value === 'number' && Number.isFinite(value) ? Math.round(value * 1000) : null;
  const notBefore = time(detail?.NotBefore), notAfter = time(detail?.NotAfter);
  const status = typeof detail?.Status === 'string' ? detail.Status : '';
  if (notBefore === null || notAfter === null) return {status, installed: false};
  return {status, installed: true, notBefore, notAfter, expired: now > notAfter,
    remainingDays: now > notAfter ? 0 : Math.floor((notAfter - now) / day)};
}
