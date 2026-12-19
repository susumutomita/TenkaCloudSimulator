// Requests, paging and response checks of the AWS Security Hub panel. The
// panel sends the same REST-JSON operations an SDK sends and shows only what
// they return.

export const hubPageLimit = 50;
export const WORKFLOW_STATUSES = ['NEW', 'NOTIFIED', 'RESOLVED', 'SUPPRESSED'];

export function hubRequest(method, path, region, body) {
  const headers = {'X-Simulator-Service': 'securityhub', 'X-Simulator-Region': region};
  if (body !== undefined) headers['Content-Type'] = 'application/json';
  return {path, options: {method, headers, ...(body !== undefined && {body: JSON.stringify(body)})}};
}

// An empty body is a valid answer (204, or 200 without content). A body that
// is not a JSON object is marked, so the caller reports the HTTP status.
export function readBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const body = JSON.parse(text);
    return body && typeof body === 'object' && !Array.isArray(body) ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

// hubCall sends one operation. A failure carries the error code of the
// X-Amzn-ErrorType header, so the panel can tell "hub not enabled" apart.
export async function hubCall(request, region, method, path, body, signal) {
  const {path: target, options} = hubRequest(method, path, region, body);
  const response = await request(target, {...options, signal});
  const parsed = readBody(await response.text());
  if (!response.ok || parsed.unreadable) {
    const failure = Error((!parsed.unreadable && (parsed.message || parsed.Message)) || 'HTTP ' + response.status);
    failure.code = String(response.headers?.get?.('X-Amzn-ErrorType') || parsed.__type || '').split(':')[0];
    failure.status = response.status;
    throw failure;
  }
  return parsed;
}

// hubAll follows NextToken until the service stops sending one. send(token)
// returns one page; the first call gets no token. A list that still has a
// token after hubPageLimit pages is reported as truncated, never as complete.
export async function hubAll(send, member) {
  const items = [];
  let token = '';
  for (let page = 0; page < hubPageLimit; page += 1) {
    const output = await send(token);
    if (!Array.isArray(output?.[member])) throw Error('Invalid AWS Security Hub response: ' + member + ' is missing.');
    items.push(...output[member]);
    token = output.NextToken || '';
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

export const query = (path, token) => token ? path + (path.includes('?') ? '&' : '?') + 'NextToken=' + encodeURIComponent(token) : path;

// latestOnly runs one task at a time for a section: starting a task aborts the
// one before it, and a result that arrives after a newer task started is
// reported as stale, so it can never replace or hide the newer one.
export function latestOnly() {
  let current = null;
  return {
    async run(task) {
      current?.abort();
      const controller = new AbortController();
      current = controller;
      try {
        const value = await task(controller.signal);
        return current === controller ? {value} : {stale: true};
      } catch (error) {
        if (current !== controller) return {stale: true};
        return {error};
      }
    },
    cancel() { current?.abort(); current = null; },
  };
}

// Token bookkeeping of a paged table: tokens[i] opens page i, and the first
// page is always tokenless.
export function storeToken(tokens, index, next) {
  const kept = tokens.slice(0, index + 1);
  if (next) kept[index + 1] = next;
  return kept;
}

export function hubFacts(output) {
  if (typeof output?.HubArn !== 'string' || typeof output.SubscribedAt !== 'string') throw Error('Invalid AWS Security Hub DescribeHub response.');
  return {arn: output.HubArn, subscribedAt: output.SubscribedAt, generator: output.ControlFindingGenerator || '', autoEnable: output.AutoEnableControls === true};
}

// standardRows joins the catalogue with the enabled subscriptions.
export function standardRows(standards, subscriptions) {
  const enabled = new Map(subscriptions.map(item => {
    if (typeof item?.StandardsArn !== 'string' || typeof item.StandardsSubscriptionArn !== 'string') throw Error('Invalid AWS Security Hub standards subscription.');
    return [item.StandardsArn, item];
  }));
  return standards.map(item => {
    if (typeof item?.StandardsArn !== 'string' || typeof item.Name !== 'string') throw Error('Invalid AWS Security Hub standard.');
    const subscription = enabled.get(item.StandardsArn);
    return {arn: item.StandardsArn, name: item.Name, byDefault: item.EnabledByDefault === true,
      subscriptionArn: subscription?.StandardsSubscriptionArn || '', status: subscription?.StandardsStatus || ''};
  });
}

export function memberRows(items) {
  return items.map(item => {
    if (typeof item?.AccountId !== 'string' || typeof item.MemberStatus !== 'string') throw Error('Invalid AWS Security Hub member.');
    return {account: item.AccountId, email: item.Email || '', status: item.MemberStatus, updatedAt: item.UpdatedAt || ''};
  });
}

export function findingRows(items) {
  return items.map(item => {
    if (typeof item?.Id !== 'string' || typeof item.ProductArn !== 'string' || typeof item.Title !== 'string') throw Error('Invalid AWS Security Hub finding.');
    return {key: item.ProductArn + '\n' + item.Id, id: item.Id, productArn: item.ProductArn, title: item.Title,
      severity: item.Severity?.Label || '', workflow: item.Workflow?.Status || '', recordState: item.RecordState || '', updatedAt: item.UpdatedAt || ''};
  });
}

// workflowUpdate names exactly the finding that was selected when the button
// was pressed, and reports what BatchUpdateFindings answered for it.
export function workflowUpdate(row, status) {
  if (!WORKFLOW_STATUSES.includes(status)) throw Error('Unknown workflow status.');
  return {FindingIdentifiers: [{Id: row.id, ProductArn: row.productArn}], Workflow: {Status: status}};
}

export function updateOutcome(output) {
  if (!Array.isArray(output?.ProcessedFindings) || !Array.isArray(output.UnprocessedFindings)) throw Error('Invalid AWS Security Hub BatchUpdateFindings response.');
  const refused = output.UnprocessedFindings[0];
  if (refused) throw Error(refused.ErrorCode + ': ' + refused.ErrorMessage);
  if (output.ProcessedFindings.length !== 1) throw Error('The finding was not updated.');
}

export const validAccount = value => /^[0-9]{12}$/.test(String(value || '').trim());
