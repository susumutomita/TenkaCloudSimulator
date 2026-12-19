// Amazon EC2 Auto Scaling groups and scaling policies use native Query
// operations that the generic catalog descriptors leave out, so the panel
// speaks the wire protocol itself. The controller below owns every request:
// each section keeps its own error, and an answer that arrives while another
// group is selected than the one it was asked for is dropped.
import {child, errorMessage, members, parseXML, text} from './beanstalk-environments.mjs';

export const groupOperations = ['CreateAutoScalingGroup', 'DescribeAutoScalingGroups', 'SetDesiredCapacity', 'DescribePolicies', 'ExecutePolicy'];
export const PAGE_SIZE = 100;
export const MAX_PAGES = 50;

export function queryForm(action, input) {
  const form = new URLSearchParams({Action: action, Version: '2011-01-01'});
  for (const [key, value] of Object.entries(input)) if (value !== undefined && value !== null && value !== '') form.append(key, String(value));
  return form.toString();
}

// The operations that change something answer with ResponseMetadata only, so
// a missing result element is an empty result; an empty body never is.
export async function call(request, region, action, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error',
    headers: {'Content-Type': 'application/x-www-form-urlencoded; charset=utf-8', 'X-Simulator-Service': 'autoscaling', 'X-Simulator-Region': region},
    body: queryForm(action, input)});
  const body = await response.text();
  if (!response.ok) throw Error(errorMessage(body, response.status));
  if (!body.trim()) throw Error(`${action} returned an empty response.`);
  const root = parseXML(body);
  if (root.name !== `${action}Response`) throw Error(`${action} returned an unexpected response.`);
  return child(root, `${action}Result`) || {name: `${action}Result`, children: [], text: ''};
}

// The first request carries no token; each NextToken is sent with the next one.
export async function listAll(request, region, action, input, collection, parse, signal) {
  const items = [];
  let token;
  for (let page = 0; page < MAX_PAGES; page++) {
    const result = await call(request, region, action, {...input, MaxRecords: PAGE_SIZE, NextToken: token}, signal);
    items.push(...members(child(result, collection)).map(parse));
    token = text(result, 'NextToken');
    if (!token) return {items, truncated: false};
  }
  return {items, truncated: true};
}

const number = value => value === undefined ? undefined : Number(value);

export function group(node) {
  const get = name => text(node, name);
  return {name: get('AutoScalingGroupName'), arn: get('AutoScalingGroupARN'), launchConfiguration: get('LaunchConfigurationName') || '',
    min: number(get('MinSize')), max: number(get('MaxSize')), desired: number(get('DesiredCapacity')), cooldown: number(get('DefaultCooldown')),
    instances: members(child(node, 'Instances')).length, created: get('CreatedTime')};
}

export function policy(node) {
  const get = name => text(node, name);
  const steps = members(child(node, 'StepAdjustments')).map(step => ({lower: text(step, 'MetricIntervalLowerBound'), upper: text(step, 'MetricIntervalUpperBound'), adjustment: text(step, 'ScalingAdjustment')}));
  return {name: get('PolicyName'), arn: get('PolicyARN'), group: get('AutoScalingGroupName'), type: get('PolicyType'), adjustmentType: get('AdjustmentType'),
    adjustment: get('ScalingAdjustment'), cooldown: get('Cooldown'), enabled: get('Enabled') !== 'false', steps};
}

// "+5", "= 40", "+30%" for a simple policy; one entry per step for a step policy.
export function describeAdjustment(item) {
  const one = value => item.adjustmentType === 'ExactCapacity' ? `= ${value}` : `${Number(value) > 0 ? '+' : ''}${value}${item.adjustmentType === 'PercentChangeInCapacity' ? '%' : ''}`;
  if (item.type !== 'StepScaling') return one(item.adjustment);
  return item.steps.map(step => `[${step.lower ?? '-inf'}, ${step.upper ?? '+inf'}): ${one(step.adjustment)}`).join('; ');
}

const whole = value => /^(0|[1-9][0-9]*)$/.test(String(value).trim());
const finite = value => String(value).trim() !== '' && Number.isFinite(Number(value));

// The capacity the form may send: a whole number inside the group's limits.
export function capacityProblem(selected, value) {
  if (!selected) return 'Select a group.';
  if (!whole(value)) return 'Enter a whole number.';
  const capacity = Number(String(value).trim());
  if (capacity < selected.min || capacity > selected.max) return `Enter a value from ${selected.min} to ${selected.max}.`;
  return '';
}

// A step policy needs the metric value and the breach threshold; a simple policy takes neither.
export function executeInput(item, form) {
  const input = {AutoScalingGroupName: item.group, PolicyName: item.name};
  if (item.type === 'StepScaling') {
    if (!finite(form.metric) || !finite(form.threshold)) return {problem: 'Enter the metric value and the breach threshold.'};
    return {input: {...input, MetricValue: String(form.metric).trim(), BreachThreshold: String(form.threshold).trim()}};
  }
  return {input: form.honor ? {...input, HonorCooldown: 'true'} : input};
}

export function createInput(form) {
  const name = form.name.trim(), launch = form.launch.trim();
  if (!name || !launch) return {problem: 'Enter the group name and the launch configuration name.'};
  if (!whole(form.min) || !whole(form.max)) return {problem: 'Enter whole numbers for the minimum and maximum size.'};
  if (Number(form.min) > Number(form.max)) return {problem: 'The minimum size must not exceed the maximum size.'};
  return {input: {AutoScalingGroupName: name, LaunchConfigurationName: launch, MinSize: form.min.trim(), MaxSize: form.max.trim()}};
}

// The panel's state. Groups, policies and writes each have their own error;
// nothing one section does clears another section's failure.
export function createController(request, region, notify = () => {}) {
  const state = {groups: [], truncated: false, groupsLoading: false, groupsError: '',
    selected: null, policies: [], policiesTruncated: false, policiesLoading: false, policiesError: '',
    writing: false, writeError: '', notice: ''};
  let groupsRequest = null, policiesRequest = null, closed = false;
  const publish = () => { if (!closed) notify({...state}); };

  async function loadPolicies() {
    policiesRequest?.abort();
    const name = state.selected;
    state.policies = []; state.policiesTruncated = false; state.policiesError = '';
    state.policiesLoading = Boolean(name);
    publish();
    if (!name) return;
    const controller = policiesRequest = new AbortController();
    try {
      const {items, truncated} = await listAll(request, region, 'DescribePolicies', {AutoScalingGroupName: name}, 'ScalingPolicies', policy, controller.signal);
      // The selection may have changed while this answer was on its way.
      if (controller.signal.aborted || state.selected !== name) return;
      state.policies = items; state.policiesTruncated = truncated;
    } catch (e) {
      if (controller.signal.aborted || state.selected !== name) return;
      state.policiesError = e.message;
    }
    state.policiesLoading = false;
    publish();
  }

  async function loadGroups() {
    groupsRequest?.abort();
    const controller = groupsRequest = new AbortController();
    state.groupsLoading = true; state.groupsError = '';
    publish();
    try {
      const {items, truncated} = await listAll(request, region, 'DescribeAutoScalingGroups', {}, 'AutoScalingGroups', group, controller.signal);
      if (controller.signal.aborted) return;
      state.groups = items; state.truncated = truncated;
      if (state.selected && !items.some(item => item.name === state.selected)) {
        state.selected = null;
        state.groupsLoading = false;
        await loadPolicies();
        return;
      }
    } catch (e) {
      if (controller.signal.aborted) return;
      state.groups = []; state.truncated = false; state.groupsError = e.message;
    }
    state.groupsLoading = false;
    publish();
  }

  function select(name) {
    if (name === state.selected) return Promise.resolve();
    state.selected = name || null;
    // What a write reported belongs to the selection it was made for.
    state.writeError = ''; state.notice = '';
    return loadPolicies();
  }

  // One write at a time. A write is started for the group selected at that
  // moment (none, for a new group created with nothing selected). Its outcome
  // is reported in the write section only, and only when that group is the
  // selected one as the answer arrives: selecting another group and coming
  // back keeps the outcome, staying on another group drops it.
  async function write(action, input, done) {
    if (state.writing) return false;
    const startedFor = state.selected;
    state.writing = true; state.writeError = ''; state.notice = '';
    publish();
    let ok = false;
    try {
      await call(request, region, action, input);
      ok = true;
      if (startedFor === state.selected) state.notice = done;
    } catch (e) {
      if (startedFor === state.selected) state.writeError = e.message;
    }
    state.writing = false;
    publish();
    // These writes change groups only; the policy list of the selection stays.
    if (ok && !closed) await loadGroups();
    return ok;
  }

  return {
    state: () => ({...state}),
    selectedGroup: () => state.groups.find(item => item.name === state.selected) || null,
    loadGroups, select,
    setDesired(value, honor) {
      const selected = state.groups.find(item => item.name === state.selected) || null;
      const problem = capacityProblem(selected, value);
      if (problem) { state.writeError = problem; state.notice = ''; publish(); return Promise.resolve(false); }
      return write('SetDesiredCapacity', {AutoScalingGroupName: selected.name, DesiredCapacity: String(value).trim(), HonorCooldown: honor ? 'true' : undefined}, `SetDesiredCapacity ${selected.name}`);
    },
    execute(item, form) {
      // A policy of another group is never run for the selected one.
      if (!item || item.group !== state.selected || !state.policies.includes(item)) { state.writeError = 'Select a policy of the selected group.'; state.notice = ''; publish(); return Promise.resolve(false); }
      const {input, problem} = executeInput(item, form);
      if (problem) { state.writeError = problem; state.notice = ''; publish(); return Promise.resolve(false); }
      return write('ExecutePolicy', input, `ExecutePolicy ${item.name}`);
    },
    create(form) {
      const {input, problem} = createInput(form);
      if (problem) { state.writeError = problem; state.notice = ''; publish(); return Promise.resolve(false); }
      return write('CreateAutoScalingGroup', input, `CreateAutoScalingGroup ${input.AutoScalingGroupName}`);
    },
    close() { closed = true; groupsRequest?.abort(); policiesRequest?.abort(); },
  };
}
