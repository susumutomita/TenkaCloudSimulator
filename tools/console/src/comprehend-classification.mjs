// Pure helpers for the Amazon Comprehend classifiers and classification jobs panel.
export const TARGET_PREFIX = 'Comprehend_20171127';
export const MAX_PAGES = 50;

export const requestFor = (op, input, region) => ({
  path: '/',
  options: {method: 'POST', headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': TARGET_PREFIX + '.' + op, 'X-Simulator-Region': region}, body: JSON.stringify(input)},
});

// An empty body (HTTP 204 or 200 with no content) is an empty result; an
// error body carries the modeled Message.
export function parseBody(status, text) {
  let body = {};
  if (text && text.trim()) {
    try { body = JSON.parse(text); } catch { throw new Error('HTTP ' + status); }
  }
  if (status < 200 || status >= 300) throw new Error(body.Message || body.message || 'HTTP ' + status);
  return body;
}

// Follows NextToken until the list ends, so the panel shows every stored
// row. The first request carries no token; a repeated token stops the walk.
export async function collectPages(fetchPage, items) {
  const rows = [];
  const seen = new Set();
  let token = '';
  for (let page = 0; page < MAX_PAGES; page++) {
    const out = (await fetchPage(token ? {NextToken: token} : {})) || {};
    rows.push(...(Array.isArray(out[items]) ? out[items] : []));
    token = out.NextToken || '';
    if (!token) return {rows, complete: true};
    if (seen.has(token)) break;
    seen.add(token);
  }
  return {rows, complete: false};
}

// Timestamps arrive as epoch seconds on the JSON protocol.
export const isoTime = seconds => seconds !== undefined && seconds !== null && Number.isFinite(Number(seconds))
  ? new Date(Math.round(Number(seconds) * 1000)).toISOString() : '';

const classifierName = arn => String(arn || '').replace(/^arn:[^:]*:comprehend:[^:]*:[0-9]*:document-classifier\//, '').replace('/version/', ' / ');

export function classifierRows(list) {
  return (list || []).map(item => ({
    arn: item.DocumentClassifierArn || '',
    name: classifierName(item.DocumentClassifierArn),
    status: item.Status || '',
    language: item.LanguageCode || '',
    labels: item.ClassifierMetadata?.NumberOfLabels ?? '',
    documents: item.ClassifierMetadata?.NumberOfTrainedDocuments ?? '',
    submitted: isoTime(item.SubmitTime),
    message: item.Message || '',
  }));
}

export function jobRows(list) {
  return (list || []).map(item => ({
    id: item.JobId || '',
    name: item.JobName || '',
    status: item.JobStatus || '',
    classifier: classifierName(item.DocumentClassifierArn),
    submitted: isoTime(item.SubmitTime),
    output: item.JobStatus === 'COMPLETED' ? item.OutputDataConfig?.S3Uri || '' : '',
    message: item.Message || '',
  }));
}
