// requestFailure builds the Error the console's shared request function throws
// for a refused call. xmlMessage and xmlCode are what the console read from an
// XML error body, and errorType is the X-Amzn-ErrorType header. A JSON body
// overrides the message, and a string resourceType or reason in it stays on the
// error so a panel can tell which kind of resource was missing or why a
// ValidationException was sent.
export function requestFailure({status, text, errorType, xmlMessage, xmlCode}) {
  let message = xmlMessage, detail;
  try {
    const j = JSON.parse(text);
    detail = j;
    message = j.message || (typeof j.error === 'object' ? j.error?.message : j.error) || j.error_messages?.[0] || message;
  } catch {}
  const failure = Error((xmlCode || status) + ': ' + (message || text));
  failure.status = status;
  failure.code = errorType?.split(':')[0];
  if (typeof detail?.resourceType === 'string') failure.resourceType = detail.resourceType;
  if (typeof detail?.reason === 'string') failure.reason = detail.reason;
  return failure;
}
