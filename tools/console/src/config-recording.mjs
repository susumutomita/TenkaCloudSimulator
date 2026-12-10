// Native AWS Config calls and the state of the recording panel. The panel
// state lives in a framework-free model so that its request handling (one
// error per section, a selection change that drops the previous selection's
// load) can be tested without a browser.
export const configTarget = 'StarlingDoveService';
export const configOperations = ['DescribeConfigurationRecorders', 'DescribeConfigurationRecorderStatus', 'DescribeDeliveryChannels', 'PutConfigurationRecorder',
  'PutDeliveryChannel', 'StartConfigurationRecorder', 'StopConfigurationRecorder', 'ListDiscoveredResources', 'GetResourceConfigHistory',
  'DescribeConfigRules', 'DescribeComplianceByConfigRule', 'GetComplianceDetailsByConfigRule', 'PutConfigRule', 'DeleteConfigRule'];
// The resource types the simulator records.
export const configTypes = ['AWS::ACM::Certificate', 'AWS::Athena::WorkGroup', 'AWS::CloudTrail::Trail', 'AWS::CodeBuild::Project', 'AWS::Events::EventBus',
  'AWS::RDS::DBSubnetGroup', 'AWS::Redshift::ClusterParameterGroup', 'AWS::Redshift::ClusterSubnetGroup'];
const maxPages = 200;

// Whether the selected service is the one this panel drives.
export function configPanel(service) {
  return service?.model === 'config' && configOperations.every(operation => service.operations?.includes(operation));
}

// An empty body is a valid answer (HTTP 200 without content or 204). A body
// that is not a JSON object is marked so the caller reports the status.
export function readBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const body = JSON.parse(text);
    return body && typeof body === 'object' && !Array.isArray(body) ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

export function errorMessage(status, body) {
  return (body && !body.unreadable && (body.message || body.Message)) || 'HTTP ' + status;
}

export async function configCall(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error', body: JSON.stringify(input ?? {}),
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': configTarget + '.' + operation, 'X-Simulator-Service': 'config', 'X-Simulator-Region': region}});
  const body = readBody(await response.text());
  if (!response.ok || body.unreadable) throw Error(errorMessage(response.status, body));
  return body;
}

// Follows the continuation token until the list ends, so the panel shows
// what the API lists. AWS Config names the token nextToken or NextToken.
export async function configPages(request, region, operation, input, member, token, signal) {
  const items = [];
  let next;
  for (let page = 0; page < maxPages; page++) {
    const output = await configCall(request, region, operation, next ? {...input, [token]: next} : input, signal);
    if (!Array.isArray(output[member])) throw Error('Unexpected ' + operation + ' response.');
    items.push(...output[member]);
    next = output[token];
    if (!next) return items;
  }
  throw Error(operation + ' did not finish within ' + maxPages + ' pages.');
}

// JSON 1.1 timestamps are epoch seconds.
export function formatTime(seconds) {
  return typeof seconds === 'number' && Number.isFinite(seconds) ? new Date(Math.round(seconds * 1000)).toISOString() : '';
}

// A REQUIRED_TAGS rule with one required tag key and optional allowed values.
export function ruleInput(name, key, values) {
  const ruleName = String(name ?? '').trim(), tagKey = String(key ?? '');
  if (!ruleName || ruleName.length > 128) throw Error('A rule name has 1 to 128 characters.');
  if (!tagKey) throw Error('A required tag key is needed.');
  const parameters = {tag1Key: tagKey};
  if (String(values ?? '') !== '') parameters.tag1Value = String(values);
  const text = JSON.stringify(parameters);
  if (text.length > 1024) throw Error('The rule parameters exceed 1024 characters.');
  return {ConfigRule: {ConfigRuleName: ruleName, Source: {Owner: 'AWS', SourceIdentifier: 'REQUIRED_TAGS'}, InputParameters: text}};
}

export function setupInput(role, bucket) {
  const roleARN = String(role ?? '').trim(), s3BucketName = String(bucket ?? '').trim();
  if (!roleARN) throw Error('A role ARN is needed.');
  if (!s3BucketName) throw Error('A bucket name is needed.');
  return {recorder: {ConfigurationRecorder: {roleARN}}, channel: {DeliveryChannel: {s3BucketName}}};
}

export function resourceKey(type, item) {
  return type + '\u0000' + item.resourceId;
}

function initialState() {
  return {
    recorder: {loading: false, error: null, value: null, channel: null},
    resources: {type: configTypes[0], loading: false, error: null, items: []},
    history: {key: null, resource: null, loading: false, error: null, items: []},
    rules: {loading: false, error: null, items: []},
    details: {rule: null, loading: false, error: null, items: []},
    action: {busy: false, error: null, notice: null},
  };
}

// The panel model. Every section keeps its own error and its own request:
// a newer load of a section aborts the older one and an answer that arrives
// for an older load is dropped, so a selection never shows another
// selection's data. A write reports in the action section only.
export function createConfigModel({request, region, onChange = () => {}}) {
  const state = initialState();
  const controllers = {};
  let disposed = false;
  const set = (section, patch) => {
    if (disposed) return;
    state[section] = {...state[section], ...patch};
    onChange();
  };
  // load replaces the section's running request. cleared is applied at once,
  // so the previous selection's data is gone before the new answer arrives.
  async function load(section, cleared, work) {
    controllers[section]?.abort();
    const controller = new AbortController();
    controllers[section] = controller;
    set(section, {...cleared, loading: true, error: null});
    try {
      const result = await work(controller.signal);
      if (controllers[section] === controller) set(section, {...result, loading: false});
    } catch (error) {
      if (controllers[section] === controller) set(section, {loading: false, error: error.message});
    }
  }
  function drop(section, cleared) {
    controllers[section]?.abort();
    controllers[section] = null;
    set(section, {...cleared, loading: false, error: null});
  }
  const model = {
    state,
    loadRecorder: () => load('recorder', {}, async signal => {
      const recorders = (await configCall(request, region, 'DescribeConfigurationRecorders', {}, signal)).ConfigurationRecorders;
      const channels = (await configCall(request, region, 'DescribeDeliveryChannels', {}, signal)).DeliveryChannels;
      if (!Array.isArray(recorders) || !Array.isArray(channels)) throw Error('Unexpected recorder response.');
      let value = null;
      if (recorders.length) {
        const statuses = (await configCall(request, region, 'DescribeConfigurationRecorderStatus', {}, signal)).ConfigurationRecordersStatus;
        if (!Array.isArray(statuses) || !statuses.length) throw Error('Unexpected recorder status response.');
        value = {...recorders[0], ...statuses[0]};
      }
      return {value, channel: channels[0] ?? null};
    }),
    loadResources: () => {
      const type = state.resources.type;
      return load('resources', {items: []}, async signal => ({
        items: await configPages(request, region, 'ListDiscoveredResources', {resourceType: type, includeDeletedResources: true}, 'resourceIdentifiers', 'nextToken', signal)}));
    },
    // Changing the type drops the selected resource of the previous type and its history.
    selectType: type => {
      if (!configTypes.includes(type)) return Promise.resolve();
      drop('history', {key: null, resource: null, items: []});
      state.resources = {...state.resources, type};
      return model.loadResources();
    },
    selectResource: item => {
      if (!item) {
        drop('history', {key: null, resource: null, items: []});
        return Promise.resolve();
      }
      const type = state.resources.type;
      return load('history', {key: resourceKey(type, item), resource: item, items: []}, async signal => ({
        items: await configPages(request, region, 'GetResourceConfigHistory', {resourceType: type, resourceId: item.resourceId, limit: 100}, 'configurationItems', 'nextToken', signal)}));
    },
    loadRules: () => load('rules', {}, async signal => {
      const rules = await configPages(request, region, 'DescribeConfigRules', {}, 'ConfigRules', 'NextToken', signal);
      const compliance = await configPages(request, region, 'DescribeComplianceByConfigRule', {}, 'ComplianceByConfigRules', 'NextToken', signal);
      const byName = new Map(compliance.map(entry => [entry.ConfigRuleName, entry.Compliance?.ComplianceType]));
      return {items: rules.map(rule => ({name: rule.ConfigRuleName, id: rule.ConfigRuleId, parameters: rule.InputParameters ?? '', compliance: byName.get(rule.ConfigRuleName) ?? ''}))};
    }),
    selectRule: name => {
      if (!name) {
        drop('details', {rule: null, items: []});
        return Promise.resolve();
      }
      return load('details', {rule: name, items: []}, async signal => ({
        items: await configPages(request, region, 'GetComplianceDetailsByConfigRule', {ConfigRuleName: name, Limit: 100}, 'EvaluationResults', 'NextToken', signal)}));
    },
    // act runs one write at a time and reports only in the action section.
    async act(notice, work) {
      if (state.action.busy) return false;
      set('action', {busy: true, error: null, notice: null});
      try {
        await work();
        set('action', {busy: false, notice});
        return true;
      } catch (error) {
        set('action', {busy: false, error: error.message});
        return false;
      }
    },
    setUp: (role, bucket, notice) => model.act(notice, async () => {
      const input = setupInput(role, bucket);
      await configCall(request, region, 'PutConfigurationRecorder', input.recorder);
      await configCall(request, region, 'PutDeliveryChannel', input.channel);
      await configCall(request, region, 'StartConfigurationRecorder', {ConfigurationRecorderName: 'default'});
    }).then(done => model.refreshAll(done)),
    setRecording: (name, recording, notice) => model.act(notice, () =>
      configCall(request, region, recording ? 'StartConfigurationRecorder' : 'StopConfigurationRecorder', {ConfigurationRecorderName: name})).then(done => model.refreshAll(done)),
    putRule: (name, key, values, notice) => model.act(notice, () => configCall(request, region, 'PutConfigRule', ruleInput(name, key, values)))
      .then(done => done ? model.loadRules().then(() => true) : false),
    // The rule to delete is named by the caller at the moment of the click.
    deleteRule: (name, notice) => model.act(notice, () => configCall(request, region, 'DeleteConfigRule', {ConfigRuleName: name})).then(done => {
      if (!done) return false;
      if (state.details.rule === name) drop('details', {rule: null, items: []});
      return model.loadRules().then(() => true);
    }),
    // After the recorder changed, a pass may have discovered resources.
    refreshAll: done => done ? Promise.all([model.loadRecorder(), model.loadResources(), model.loadRules()]).then(() => true) : Promise.resolve(false),
    start: () => Promise.all([model.loadRecorder(), model.loadResources(), model.loadRules()]),
    dispose: () => {
      disposed = true;
      for (const controller of Object.values(controllers)) controller?.abort();
    },
  };
  return model;
}
