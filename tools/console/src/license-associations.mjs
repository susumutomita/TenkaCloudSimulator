// Requests and response checks of the AWS License Manager association panel.
// The panel sends the same json-1.1 operations an SDK sends and shows only
// what they return.

export const lmTarget = 'AWSLicenseManager';
export const lmPageSize = 20;
export const lmPageLimit = 50;

export function lmRequest(operation, region, input = {}) {
  return {path: '/', options: {method: 'POST', headers: {
    'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': lmTarget + '.' + operation,
    'X-Simulator-Service': 'license-manager', 'X-Simulator-Region': region}, body: JSON.stringify(input)}};
}

// lmCall sends one operation and returns its parsed output. A success with an
// empty body (UpdateLicenseSpecificationsForResource) is an empty object; a
// failure raises the service's message.
export async function lmCall(request, region, operation, input, signal) {
  const {path, options} = lmRequest(operation, region, input);
  const response = await request(path, {...options, signal});
  const text = await response.text();
  let output = {};
  if (text) {
    try { output = JSON.parse(text); } catch { throw Error('Invalid License Manager ' + operation + ' response.'); }
  }
  if (response.ok === false) throw Error(output.message || output.Message || 'HTTP ' + response.status);
  return output;
}

// lmPage reads one page. The first page sends no NextToken; a later page sends
// exactly the token the previous page returned.
export async function lmPage(request, region, operation, member, input, token, signal) {
  const body = {...input, MaxResults: lmPageSize};
  if (token) body.NextToken = token;
  const output = await lmCall(request, region, operation, body, signal);
  if (!Array.isArray(output?.[member])) throw Error('Invalid License Manager ' + operation + ' response.');
  if (output.NextToken !== undefined && (typeof output.NextToken !== 'string' || !output.NextToken))
    throw Error('Invalid License Manager ' + operation + ' token.');
  return {items: output[member], next: output.NextToken || ''};
}

// lmAll follows NextToken until the service stops sending one. A list that
// still has a token after lmPageLimit pages is reported as truncated.
export async function lmAll(request, region, operation, member, input, signal) {
  const items = [];
  let token = '';
  for (let page = 0; page < lmPageLimit; page += 1) {
    const result = await lmPage(request, region, operation, member, input, token, signal);
    items.push(...result.items);
    token = result.next;
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

// The pager keeps the token of every page it reached, so Previous returns to
// exactly the page it came from and the first page stays tokenless.
export function pagerStart() { return {tokens: [''], index: 0}; }
export function pagerNext(pager, next) {
  if (!next) return pager;
  const tokens = pager.tokens.slice(0, pager.index + 1).concat(next);
  return {tokens, index: pager.index + 1};
}
export function pagerPrevious(pager) {
  return pager.index > 0 ? {tokens: pager.tokens, index: pager.index - 1} : pager;
}

const types = new Set(['EC2_INSTANCE', 'EC2_AMI', 'EC2_HOST', 'RDS', 'SYSTEMS_MANAGER_MANAGED_INSTANCE']);

// associationRows checks ListAssociationsForLicenseConfiguration items.
// AssociationTime is epoch seconds on the wire.
export function associationRows(items) {
  return items.map(item => {
    if (typeof item?.ResourceArn !== 'string' || !types.has(item.ResourceType) || !Number.isFinite(item.AssociationTime))
      throw Error('Invalid License Manager association.');
    return {resource: item.ResourceArn, type: item.ResourceType, owner: item.ResourceOwnerId || '',
      scope: item.AmiAssociationScope || '', time: new Date(item.AssociationTime * 1000).toISOString()};
  });
}

export function usageRows(items) {
  return associationRows(items).map((row, i) => {
    const consumed = items[i].ConsumedLicenses;
    if (!Number.isInteger(consumed)) throw Error('Invalid License Manager usage.');
    return {...row, consumed};
  });
}

export function specificationRows(items) {
  return items.map(item => {
    if (typeof item?.LicenseConfigurationArn !== 'string') throw Error('Invalid License Manager license specification.');
    return {configuration: item.LicenseConfigurationArn, scope: item.AmiAssociationScope || ''};
  });
}

// consumptionFacts projects GetLicenseConfiguration onto what the panel shows.
export function consumptionFacts(output) {
  if (typeof output?.LicenseConfigurationArn !== 'string' || !Number.isInteger(output.ConsumedLicenses))
    throw Error('Invalid License Manager license configuration.');
  const limit = Number.isInteger(output.LicenseCount) ? output.LicenseCount : null;
  return {
    arn: output.LicenseConfigurationArn, name: output.Name || '', counting: output.LicenseCountingType || '',
    status: output.Status || '', consumed: output.ConsumedLicenses, limit, hard: output.LicenseCountHardLimit === true,
    exceeded: limit !== null && output.ConsumedLicenses > limit,
  };
}

// specificationInput builds the UpdateLicenseSpecificationsForResource body
// for one configuration and one resource.
export function specificationInput(mode, resource, configuration) {
  const member = mode === 'remove' ? 'RemoveLicenseSpecifications' : 'AddLicenseSpecifications';
  return {ResourceArn: resource.trim(), [member]: [{LicenseConfigurationArn: configuration}]};
}

// readSpecifications reads every configuration of one resource and hands it
// to the panel for that resource only.
export async function readSpecifications(request, region, resource, signal, dispatch) {
  const found = await lmAll(request, region, 'ListLicenseSpecificationsForResource', 'LicenseSpecifications', {ResourceArn: resource}, signal);
  dispatch({type: 'specs', resource, rows: specificationRows(found.items), truncated: found.truncated});
}

// updateSpecifications associates or disassociates one resource and then
// re-reads that resource's configurations, so the lookup table never shows a
// state from before the write. A failed write throws before anything is
// reported; a failed re-read is a lookup error, which clears the table.
// written runs after the write, before the re-read.
export async function updateSpecifications({request, region, mode, resource, configuration, signal, dispatch, notice, written = () => {}}) {
  const target = resource.trim();
  await lmCall(request, region, 'UpdateLicenseSpecificationsForResource', specificationInput(mode, target, configuration), signal);
  dispatch({type: 'written', message: notice});
  written();
  try {
    await readSpecifications(request, region, target, signal, dispatch);
  } catch (cause) {
    dispatch({type: 'failed', section: 'lookup', message: cause.message});
  }
}

// limitLabel names the state of a configuration's count. A hard limit can be
// exceeded too: LicenseCount may be lowered below the current consumption,
// which only blocks new instances.
export function limitLabel(facts) {
  if (facts.limit === null) return 'none';
  if (facts.exceeded) return facts.hard ? 'hard-exceeded' : 'soft-exceeded';
  return facts.hard ? 'hard' : 'soft';
}

// The panel keeps one error per section, so a failed lookup never hides or
// takes the place of a list, details or write error, and the configurations
// of a resource are shown only for the resource they were read for.
export const panelStart = {errors: {list: '', details: '', write: '', lookup: ''}, notice: '', specs: null};

export function panelReduce(state, action) {
  const errors = {...state.errors};
  switch (action.type) {
  case 'failed':
    errors[action.section] = action.message;
    return {...state, errors, notice: action.section === 'write' ? '' : state.notice,
      specs: action.section === 'lookup' ? null : state.specs};
  case 'cleared':
    errors[action.section] = '';
    return {...state, errors};
  case 'written':
    errors.write = '';
    return {...state, errors, notice: action.message};
  case 'specs':
    errors.lookup = '';
    return {...state, errors, specs: {resource: action.resource, rows: action.rows, truncated: action.truncated}};
  case 'resource':
    return {...state, specs: state.specs?.resource === action.resource.trim() ? state.specs : null};
  default:
    return state;
  }
}
