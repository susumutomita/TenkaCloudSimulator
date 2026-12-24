// Event history and trail logging state of the local AWS CloudTrail service.
// Every request is the official AWS JSON 1.1 operation; nothing is derived in
// the browser except the display rows.
const model = 'cloudtrail';
const targetPrefix = 'com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101';
const mediaType = 'application/x-amz-json-1.1';

// The lookup attributes the simulator accepts. ResourceType and ResourceName
// are refused by the server because few operations record resources.
export const CLOUDTRAIL_LOOKUP_KEYS = Object.freeze(['EventName', 'EventSource', 'ReadOnly', 'Username', 'EventId', 'AccessKeyId']);

const object = value => !!value && typeof value === 'object' && !Array.isArray(value);
const invalid = () => new Error('Invalid CloudTrail response.');

export function cloudTrailLookupInput(filter, token) {
  const input = {};
  const key = filter?.key, value = filter?.value;
  if (key) {
    if (!CLOUDTRAIL_LOOKUP_KEYS.includes(key) || typeof value !== 'string' || value === '') throw new Error('Enter a value for the selected attribute.');
    input.LookupAttributes = [{AttributeKey:key, AttributeValue:value}];
  }
  if (token) input.NextToken = token;
  return input;
}

// EventTime is epoch seconds on the wire. errorCode comes from the event record.
export function cloudTrailEventRows(body) {
  if (!object(body) || !Array.isArray(body.Events) || (body.NextToken !== undefined && (typeof body.NextToken !== 'string' || body.NextToken === ''))) throw invalid();
  const events = body.Events.map(event => {
    if (!object(event) || typeof event.EventId !== 'string' || event.EventId === '' || typeof event.EventName !== 'string' ||
        typeof event.EventSource !== 'string' || typeof event.EventTime !== 'number' || !Number.isFinite(event.EventTime) ||
        typeof event.CloudTrailEvent !== 'string' || (event.ReadOnly !== 'true' && event.ReadOnly !== 'false') ||
        (event.Username !== undefined && typeof event.Username !== 'string') || !Array.isArray(event.Resources) ||
        !event.Resources.every(item => object(item) && typeof item.ResourceType === 'string' && typeof item.ResourceName === 'string')) throw invalid();
    let record;
    try { record = JSON.parse(event.CloudTrailEvent); } catch { throw invalid(); }
    if (!object(record) || (record.errorCode !== undefined && typeof record.errorCode !== 'string')) throw invalid();
    return Object.freeze({id:event.EventId, name:event.EventName, source:event.EventSource, time:new Date(event.EventTime * 1000).toISOString(),
      user:event.Username ?? '', readOnly:event.ReadOnly === 'true', errorCode:record.errorCode ?? '', resources:Object.freeze(event.Resources.map(item => Object.freeze({type:item.ResourceType, name:item.ResourceName}))), record:event.CloudTrailEvent});
  });
  if (new Set(events.map(event => event.id)).size !== events.length) throw invalid();
  return {events:Object.freeze(events), next:body.NextToken};
}

// The stored record in full, as the lookup-events command returns it. Only the
// space between its parts changes: a parsed and rewritten record could show
// another number than the stored one.
export function cloudTrailRecordText(event) {
  let depth = 0;
  const line = () => '\n' + '  '.repeat(depth);
  return event.record.replace(/"(?:[^"\\]|\\.)*"|\{\s*\}|\[\s*\]|\s+|[{}[\],:]/g, part => {
    if (part[0] === '"') return part;
    if (part.length > 1 || /\s/.test(part)) return part.replace(/\s+/g, '');
    if (part === ':') return ': ';
    if (part === ',') return part + line();
    if (part === '{' || part === '[') { depth++; return part + line(); }
    depth--;
    return line() + part;
  });
}

function time(value) {
  if (value === undefined) return '';
  if (typeof value !== 'number' || !Number.isFinite(value)) throw invalid();
  return new Date(Math.round(value * 1000)).toISOString();
}

export function cloudTrailStatusRow(body) {
  if (!object(body) || typeof body.IsLogging !== 'boolean') throw invalid();
  return Object.freeze({logging:body.IsLogging, started:time(body.StartLoggingTime), stopped:time(body.StopLoggingTime)});
}

export function cloudTrailEventsClient({request, region}) {
  async function call(action, input, signal) {
    const response = await request('/', {method:'POST', signal, credentials:'same-origin', redirect:'error', headers:{'Content-Type':mediaType,
      'X-Amz-Target':`${targetPrefix}.${action}`, 'X-Simulator-Service':model, 'X-Simulator-Region':region}, body:JSON.stringify(input)});
    // A success may have no body at all (for example HTTP 204).
    const text = await response.text();
    let body = {};
    if (text !== '') {
      try { body = JSON.parse(text); } catch { throw response.ok ? invalid() : new Error('HTTP ' + response.status); }
    }
    if (!response.ok) throw new Error(((body?.__type ? String(body.__type).split('#').pop() + ': ' : '') + (body?.message || body?.Message || 'HTTP ' + response.status)));
    return body;
  }
  return {
    async lookup(filter, token, signal) { return cloudTrailEventRows(await call('LookupEvents', cloudTrailLookupInput(filter, token), signal)); },
    async status(arn, signal) { return cloudTrailStatusRow(await call('GetTrailStatus', {Name:arn}, signal)); },
    async setLogging(arn, logging, signal) { await call(logging ? 'StartLogging' : 'StopLogging', {Name:arn}, signal); },
  };
}

// The event history keeps its own request, error and paging state. Page 0 has
// no token; the token returned with page n is stored at index n+1.
export function cloudTrailEventHistory(client, onChange = () => {}) {
  let state = Object.freeze({filter:{key:'', value:''}, page:0, tokens:[undefined], events:null, busy:false, error:''});
  let active;
  const set = patch => { state = Object.freeze({...state, ...patch}); onChange(state); };
  async function load(filter, page, tokens) {
    active?.abort();
    const current = new AbortController();
    active = current;
    // Rows of the previous lookup or page are not shown while this one loads.
    set({busy:true, error:'', events:null});
    try {
      const result = await client.lookup(filter, tokens[page], current.signal);
      if (active !== current) return;
      const next = tokens.slice(0, page + 1);
      if (result.next) next[page + 1] = result.next;
      set({filter, page, tokens:next, events:result.events, busy:false});
    } catch (error) {
      if (active !== current) return;
      // A failed lookup shows no rows of another filter or page.
      set({filter, page, tokens:tokens.slice(0, page + 1), events:null, busy:false, error:error.message});
    }
  }
  return {
    state:() => state,
    search:filter => load({key:filter?.key || '', value:filter?.value || ''}, 0, [undefined]),
    next:() => state.tokens[state.page + 1] ? load(state.filter, state.page + 1, state.tokens) : Promise.resolve(),
    previous:() => state.page > 0 ? load(state.filter, state.page - 1, state.tokens) : Promise.resolve(),
    hasNext:() => !!state.tokens[state.page + 1],
    cancel() { active?.abort(); active = undefined; },
  };
}

// The logging state of one selected trail. Selecting another trail aborts the
// load or write of the previous one and clears what was shown for it; a write
// always names the trail whose status is displayed.
export function cloudTrailLoggingState(client, onChange = () => {}) {
  let state = Object.freeze({arn:'', status:null, busy:false, error:''});
  let active;
  const set = patch => { state = Object.freeze({...state, ...patch}); onChange(state); };
  async function run(arn, work) {
    active?.abort();
    const current = new AbortController();
    active = current;
    set({arn, busy:true, error:'', ...(arn === state.arn ? {} : {status:null})});
    try {
      const status = await work(current.signal);
      if (active === current) set({status, busy:false});
    } catch (error) {
      if (active === current) set({status:null, busy:false, error:error.message});
    }
  }
  return {
    state:() => state,
    select:arn => run(arn, signal => client.status(arn, signal)),
    setLogging(logging) {
      const arn = state.arn;
      if (!arn || !state.status || state.busy) return Promise.resolve();
      return run(arn, async signal => { await client.setLogging(arn, logging, signal); return client.status(arn, signal); });
    },
    clear() { active?.abort(); active = undefined; set({arn:'', status:null, busy:false, error:''}); },
  };
}
