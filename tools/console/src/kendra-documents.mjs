export const kendraDocumentOperations = ['BatchPutDocument', 'BatchDeleteDocument', 'BatchGetDocumentStatus', 'Query', 'Retrieve'];

// kendraCall sends one Kendra JSON 1.1 operation for the selected index.
export async function kendraCall(request, region, indexId, operation, input, signal) {
  if (!kendraDocumentOperations.includes(operation)) throw Error('Unknown Kendra document operation.');
  const response = await request('/', {
    method: 'POST', signal, redirect: 'error',
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Simulator-Region': region,
      'X-Amz-Target': 'AWSKendraFrontendService.' + operation},
    body: JSON.stringify({...input, IndexId: indexId}),
  });
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (!response.ok) throw Error(output.Message || output.message || output.__type || String(response.status));
  return output;
}

// utf8Base64 encodes text as the base64 of its UTF-8 bytes, the wire form of a Blob.
export function utf8Base64(text) {
  let binary = '';
  for (const byte of new TextEncoder().encode(text)) binary += String.fromCharCode(byte);
  return btoa(binary);
}

export function documentInput(id, title, text) {
  const document = {Id: id, ContentType: 'PLAIN_TEXT', Blob: utf8Base64(text)};
  if (title) document.Title = title;
  return {Documents: [document]};
}

// highlightParts splits text at highlight offsets, which count Unicode code
// points, into [{text, marked}] parts.
export function highlightParts(value) {
  const chars = Array.from(value?.Text ?? '');
  const marks = [...(value?.Highlights ?? [])].sort((a, b) => a.BeginOffset - b.BeginOffset);
  const parts = [];
  let at = 0;
  for (const {BeginOffset: begin, EndOffset: end} of marks) {
    if (!Number.isInteger(begin) || !Number.isInteger(end) || begin < at || end <= begin || end > chars.length) continue;
    if (begin > at) parts.push({text: chars.slice(at, begin).join(''), marked: false});
    parts.push({text: chars.slice(begin, end).join(''), marked: true});
    at = end;
  }
  if (at < chars.length) parts.push({text: chars.slice(at).join(''), marked: false});
  return parts;
}

// resultRows turns a Query or Retrieve output into table rows.
export function resultRows(output, retrieve) {
  if (!Array.isArray(output?.ResultItems)) throw Error('Invalid Kendra search response.');
  return output.ResultItems.map(item => {
    if (typeof item?.Id !== 'string' || typeof item.DocumentId !== 'string') throw Error('Invalid Kendra search result.');
    return retrieve
      ? {id: item.Id, documentId: item.DocumentId, title: item.DocumentTitle ?? '', excerpt: {Text: item.Content ?? '', Highlights: []}}
      : {id: item.Id, documentId: item.DocumentId, title: item.DocumentTitle?.Text ?? '', excerpt: item.DocumentExcerpt ?? {Text: ''}};
  });
}

export function documentStatus(output, id) {
  const entry = output?.DocumentStatusList?.find(item => item?.DocumentId === id);
  if (!entry || typeof entry.DocumentStatus !== 'string') throw Error('Invalid Kendra document status response.');
  return entry.DocumentStatus;
}

// latestOnly returns a gate: begin() starts a request and returns a check that
// stays true only while no later request has begun, so an older search that
// resolves last cannot replace the newer one's results.
export function latestOnly() {
  let current = 0;
  return {begin() { const ticket = ++current; return () => ticket === current; }};
}
