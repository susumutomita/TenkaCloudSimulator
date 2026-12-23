// Pure helpers for the AWS End User Messaging SMS panel. The panel calls the same JSON API as SDKs and
// Scalar, and reads the local sink through the team operator's simulator endpoint.

export const SENDER_COUNTRIES = ['AT', 'CH', 'CZ', 'DE', 'DK', 'EE', 'FI', 'FR', 'HK', 'IL', 'IT', 'JE', 'LU', 'MX', 'NL', 'NO', 'PK', 'PL', 'PT', 'RO', 'SE', 'SG'];
export const MESSAGE_TYPES = ['TRANSACTIONAL', 'PROMOTIONAL'];
export const SECTIONS = ['senders', 'pools', 'members', 'messages', 'action'];

/** Parse a response body; a 204 or other empty body is an empty object, and text that is not a JSON object is marked. */
export function parseBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const value = JSON.parse(text);
    return value !== null && typeof value === 'object' && !Array.isArray(value) ? value : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

/** Error text of a failure: the service message with its Reason, or the status. */
export function errorText(status, body) {
  const message = body && !body.unreadable && (body.Message || body.message);
  if (!message) return 'HTTP ' + status;
  return body.Reason ? message + ' (' + body.Reason + ')' : message;
}

export function operationRequest(operation, region, input) {
  return {path: '/', options: {method: 'POST', headers: {'Content-Type': 'application/x-amz-json-1.0',
    'X-Amz-Target': 'PinpointSMSVoiceV2.' + operation, 'X-Simulator-Region': region}, body: JSON.stringify(input || {})}};
}

export function sinkPath(region, id) {
  return '/_simulator/v1/sms/sink/' + encodeURIComponent(region) + '/messages' + (id ? '/' + encodeURIComponent(id) : '');
}

/**
 * Read every page of a NextToken list. The first request carries no token; each returned NextToken is
 * sent with the next request. Stops after maxPages and reports that more results exist.
 */
export async function collectPages(fetchPage, member, maxPages = 10) {
  const items = [];
  let token, pages = 0;
  do {
    const page = await fetchPage(token);
    items.push(...(page[member] || []));
    token = page.NextToken || undefined;
    pages++;
  } while (token && pages < maxPages);
  return {items, truncated: Boolean(token)};
}

/** The request of RequestSenderId for the form; the message types are sent as chosen. */
export function senderRequest(form) {
  const id = String(form.id || '').trim();
  if (!/^[A-Za-z0-9_-]{1,11}$/.test(id)) throw Error('A sender ID is 1 to 11 letters, digits, hyphens or underscores.');
  if (!SENDER_COUNTRIES.includes(form.country)) throw Error('Choose a supported country.');
  return {SenderId: id, IsoCountryCode: form.country, MessageTypes: MESSAGE_TYPES.filter(type => (form.types || []).includes(type))};
}

/** The request of SendTextMessage for the form. The destination is sent as typed, without spaces. */
export function sendRequest(form) {
  const destination = String(form.destination || '').replace(/\s+/g, '');
  if (!/^\+?[1-9][0-9]{1,18}$/.test(destination)) throw Error('Enter a destination phone number in E.164 format.');
  if (!form.origin) throw Error('Choose an origination identity.');
  if (!String(form.body || '').trim()) throw Error('Enter a message body.');
  const input = {DestinationPhoneNumber: destination, OriginationIdentity: form.origin, MessageBody: form.body};
  if (form.feedback) input.MessageFeedbackEnabled = true;
  return input;
}

/** Origination choices of the send form: every sender ID by ARN, then every pool by ID. */
export function originOptions(senders, pools) {
  return [...senders.map(s => ({value: s.SenderIdArn, label: s.SenderId + ' (' + s.IsoCountryCode + ')'})),
    ...pools.map(p => ({value: p.PoolId, label: p.PoolId}))];
}

/** Rows of the sink list; anything that is not a list of message records is an error, never an empty list. */
export function sinkRows(body) {
  if (!body || !Array.isArray(body.messages) || body.messages.some(m => !m || typeof m.messageId !== 'string')) throw Error('Unexpected local sink response.');
  return body.messages;
}

/** The simulated delivery states a message has reached, with the event destinations that could not take an event. */
export function historyText(message) {
  return (message.history || []).map(state => {
    const failed = (state.publications || []).filter(p => p.status === 'FAILED').map(p => p.eventDestination + ': ' + p.detail);
    return failed.length ? state.status + ' (' + failed.join('; ') + ')' : state.status;
  }).join(' → ');
}

export function statusType(value) {
  if (value === 'SUCCESSFUL' || value === 'RECEIVED' || value === 'ACTIVE') return 'success';
  if (value === 'UNKNOWN' || value === 'FAILED') return 'error';
  if (value === 'QUEUED' || value === 'PENDING') return 'pending';
  return 'stopped';
}

/**
 * Error state per section. A result of one section never changes another section's error, so a later
 * success elsewhere cannot hide an earlier failure.
 */
export function sectionErrors(state, section, error) {
  if (!SECTIONS.includes(section)) throw Error('Unknown section ' + section);
  return {...state, [section]: error || ''};
}

/**
 * Loads the detail of the current selection only. A new selection aborts the load of the previous
 * one, clears its detail at once, and a result that arrives for an older selection is dropped.
 */
export function selectionLoader(load, apply) {
  let current = null, controller = null;
  return {
    selected: () => current,
    async select(id) {
      controller?.abort();
      current = id || null;
      apply({id: current, detail: null, error: ''});
      if (!current) return;
      const mine = controller = new AbortController();
      try {
        const detail = await load(current, mine.signal);
        if (controller === mine && current === id) apply({id, detail, error: ''});
      } catch (error) {
        if (controller === mine && current === id) apply({id, detail: null, error: error.message});
      }
    },
  };
}

/**
 * Text of an error thrown by the console's shared request function. It reports "<status>: <body>";
 * this service names its message member Message, so the JSON body is read here.
 */
export function failureText(error) {
  const match = /^(\d{3}): (\{[\s\S]*\})$/.exec(error?.message || '');
  if (!match) return error?.message || 'Request failed.';
  return errorText(Number(match[1]), parseBody(match[2]));
}
