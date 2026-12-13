// Pure helpers for the ARC routing control panel. The simulator serves the
// route53-recovery-cluster JSON 1.0 API; these helpers build its requests and
// validate what the panel sends or reads.
export const arcOperations = ['ListRoutingControls', 'UpdateRoutingControlState'];
// Identifiers follow the server's rule (internal/aws/catalog/arc.go): 1 to 64
// letters and digits, not only the 32 hexadecimal characters the simulator mints.
const ruleArn = /^arn:aws:route53-recovery-control::[0-9]{12}:controlpanel\/[A-Za-z0-9]{1,64}\/safetyrule\/[A-Za-z0-9]{1,64}$/;
const controlArn = /^arn:aws:route53-recovery-control::[0-9]{12}:controlpanel\/[A-Za-z0-9]{1,64}\/routingcontrol\/[A-Za-z0-9]{1,64}$/;

export function arcRequest(region, operation, input) {
  if (!arcOperations.includes(operation)) throw Error('Unknown routing control operation.');
  return {path: '/', options: {method: 'POST', redirect: 'error',
    headers: {'Content-Type': 'application/x-amz-json-1.0', 'X-Amz-Target': 'ToggleCustomerAPI.' + operation,
      'X-Simulator-Region': region}, body: JSON.stringify(input)}};
}

// Safety rule ARNs to override: comma or whitespace separated, each a full
// safety rule ARN. A malformed entry is refused instead of being dropped.
export function arcOverrides(text) {
  const items = String(text || '').split(/[\s,]+/).filter(Boolean);
  for (const item of items) if (!ruleArn.test(item)) throw Error('Not a safety rule ARN: ' + item);
  return [...new Set(items)];
}

export function arcUpdateInput(arn, state, overrideText) {
  if (!controlArn.test(arn)) throw Error('Not a routing control ARN: ' + arn);
  if (state !== 'On' && state !== 'Off') throw Error('A routing control state is On or Off.');
  const overrides = arcOverrides(overrideText);
  return overrides.length ? {RoutingControlArn: arn, RoutingControlState: state, SafetyRulesToOverride: overrides}
    : {RoutingControlArn: arn, RoutingControlState: state};
}

// Rows of a ListRoutingControls response; a response of another shape is an error.
export function arcRows(output) {
  if (!Array.isArray(output?.RoutingControls)) throw Error('Invalid routing control list.');
  return output.RoutingControls.map(row => {
    if (!controlArn.test(row?.RoutingControlArn) || !['On', 'Off'].includes(row.RoutingControlState))
      throw Error('Invalid routing control entry.');
    return {arn: row.RoutingControlArn, name: row.RoutingControlName || '', state: row.RoutingControlState,
      panel: row.ControlPanelName || ''};
  });
}

export async function arcCall(request, region, operation, input, signal) {
  const {path, options} = arcRequest(region, operation, input);
  const response = await request(path, {...options, signal});
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (!response.ok) throw Error(output.message || output.__type || 'HTTP ' + response.status);
  return output;
}

// Every page of ListRoutingControls, up to maxPages. A repeated token is an
// error; a list that is still continuing at the limit is reported as truncated.
export async function arcListAll(request, region, input, signal, maxPages = 20) {
  const rows = [], seen = new Set();
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await arcCall(request, region, 'ListRoutingControls', token ? {...input, NextToken: token} : input, signal);
    rows.push(...arcRows(output));
    token = output.NextToken;
    if (!token) return {rows, truncated: false};
    if (seen.has(token)) throw Error('Repeated page token.');
    seen.add(token);
  }
  return {rows, truncated: true};
}
