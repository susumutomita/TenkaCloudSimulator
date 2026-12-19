import assert from 'node:assert/strict';
import test from 'node:test';
import {call, capacityProblem, createController, createInput, describeAdjustment, executeInput, group, groupOperations, listAll, policy, queryForm, MAX_PAGES} from '../src/autoscaling-groups.mjs';
import {parseXML} from '../src/beanstalk-environments.mjs';

const NS = 'xmlns="http://autoscaling.amazonaws.com/doc/2011-01-01/"';
const reply = (body, status = 200) => ({ok: status < 400, status, text: async () => body});
const result = (action, inner) => `<?xml version="1.0" encoding="UTF-8"?>\n<${action}Response ${NS}><${action}Result>${inner}</${action}Result><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></${action}Response>`;
const empty = action => `<${action}Response ${NS}><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></${action}Response>`;
const failure = (code, message, status = 400) => reply(`<ErrorResponse ${NS}><Error><Type>Sender</Type><Code>${code}</Code><Message>${message}</Message></Error><RequestId>r</RequestId></ErrorResponse>`, status);
const groupXML = (name, desired = 2) => `<member><AutoScalingGroupName>${name}</AutoScalingGroupName><AutoScalingGroupARN>arn:${name}</AutoScalingGroupARN><LaunchConfigurationName>web</LaunchConfigurationName><MinSize>1</MinSize><MaxSize>10</MaxSize><DesiredCapacity>${desired}</DesiredCapacity><DefaultCooldown>300</DefaultCooldown><Instances/><CreatedTime>2026-11-06T12:00:00.123Z</CreatedTime></member>`;
const simpleXML = (groupName, name) => `<member><AutoScalingGroupName>${groupName}</AutoScalingGroupName><PolicyName>${name}</PolicyName><PolicyARN>arn:${groupName}:${name}</PolicyARN><PolicyType>SimpleScaling</PolicyType><AdjustmentType>ChangeInCapacity</AdjustmentType><ScalingAdjustment>5</ScalingAdjustment><Enabled>true</Enabled><Alarms/></member>`;
const stepXML = (groupName, name) => `<member><AutoScalingGroupName>${groupName}</AutoScalingGroupName><PolicyName>${name}</PolicyName><PolicyARN>arn:${groupName}:${name}</PolicyARN><PolicyType>StepScaling</PolicyType><AdjustmentType>PercentChangeInCapacity</AdjustmentType><Enabled>false</Enabled><StepAdjustments><member><MetricIntervalLowerBound>0</MetricIntervalLowerBound><MetricIntervalUpperBound>10</MetricIntervalUpperBound><ScalingAdjustment>10</ScalingAdjustment></member><member><MetricIntervalLowerBound>10</MetricIntervalLowerBound><ScalingAdjustment>-30</ScalingAdjustment></member></StepAdjustments></member>`;
const groupsPage = (names, token) => result('DescribeAutoScalingGroups', `<AutoScalingGroups>${names.map(name => groupXML(name)).join('')}</AutoScalingGroups>${token ? `<NextToken>${token}</NextToken>` : ''}`);
const policiesPage = (items, token) => result('DescribePolicies', `<ScalingPolicies>${items.join('')}</ScalingPolicies>${token ? `<NextToken>${token}</NextToken>` : ''}`);

// A request double: answers come from handlers keyed by Action; a handler may
// return a promise the test resolves later.
function server(handlers) {
  const seen = [];
  const request = async (path, options) => {
    const form = new URLSearchParams(options.body);
    const entry = {path, action: form.get('Action'), form, headers: options.headers, signal: options.signal};
    seen.push(entry);
    return handlers[entry.action](form, entry);
  };
  return {request, seen};
}
const deferred = () => { let resolve; const promise = new Promise(r => { resolve = r; }); return {promise, resolve}; };

test('the panel needs every operation it calls', () => {
  assert.deepEqual(groupOperations, ['CreateAutoScalingGroup', 'DescribeAutoScalingGroups', 'SetDesiredCapacity', 'DescribePolicies', 'ExecutePolicy']);
});

test('a call is a 2011-01-01 Query form for the Region, and omits empty values', async () => {
  const form = new URLSearchParams(queryForm('SetDesiredCapacity', {AutoScalingGroupName: 'a b', DesiredCapacity: 0, HonorCooldown: undefined, Skip: ''}));
  assert.deepEqual([...form.entries()], [['Action', 'SetDesiredCapacity'], ['Version', '2011-01-01'], ['AutoScalingGroupName', 'a b'], ['DesiredCapacity', '0']]);
  const {request, seen} = server({SetDesiredCapacity: () => reply(empty('SetDesiredCapacity'))});
  const answer = await call(request, 'ap-northeast-1', 'SetDesiredCapacity', {AutoScalingGroupName: 'g'});
  assert.deepEqual(answer.children, []);
  assert.equal(seen[0].path, '/');
  assert.equal(seen[0].headers['X-Simulator-Service'], 'autoscaling');
  assert.equal(seen[0].headers['X-Simulator-Region'], 'ap-northeast-1');
});

test('an empty body, another response and a wire error are failures, never an empty list', async () => {
  await assert.rejects(call(async () => reply(''), 'us-east-1', 'DescribeAutoScalingGroups', {}), /empty response/);
  await assert.rejects(call(async () => ({ok: true, status: 204, text: async () => ''}), 'us-east-1', 'ExecutePolicy', {}), /empty response/);
  await assert.rejects(call(async () => reply(empty('Other')), 'us-east-1', 'ExecutePolicy', {}), /unexpected response/);
  await assert.rejects(call(async () => failure('ScalingActivityInProgress', 'cooling'), 'us-east-1', 'ExecutePolicy', {}), /ScalingActivityInProgress: cooling/);
  await assert.rejects(call(async () => reply('', 500), 'us-east-1', 'ExecutePolicy', {}), /HTTP 500/);
});

test('paging keeps the first request tokenless, sends each returned token next and reports an endless list as truncated', async () => {
  const pages = {null: groupsPage(['a', 'b'], 't1'), t1: groupsPage(['c'], 't2'), t2: groupsPage(['d'])};
  const {request, seen} = server({DescribeAutoScalingGroups: form => reply(pages[form.get('NextToken')])});
  const {items, truncated} = await listAll(request, 'us-east-1', 'DescribeAutoScalingGroups', {}, 'AutoScalingGroups', group);
  assert.deepEqual(items.map(item => item.name), ['a', 'b', 'c', 'd']);
  assert.equal(truncated, false);
  assert.deepEqual(seen.map(entry => entry.form.get('NextToken')), [null, 't1', 't2']);
  assert.ok(seen.every(entry => entry.form.get('MaxRecords') === '100'));
  let calls = 0;
  const endless = await listAll(async () => { calls++; return reply(groupsPage(['x'], 'again')); }, 'us-east-1', 'DescribeAutoScalingGroups', {}, 'AutoScalingGroups', group);
  assert.equal(endless.truncated, true);
  assert.equal(calls, MAX_PAGES);
  assert.equal(endless.items.length, MAX_PAGES);
});

test('groups and policies are read from the wire members', () => {
  const g = group(parseXML(groupXML('web', 4)));
  assert.deepEqual(g, {name: 'web', arn: 'arn:web', launchConfiguration: 'web', min: 1, max: 10, desired: 4, cooldown: 300, instances: 0, created: '2026-11-06T12:00:00.123Z'});
  const simple = policy(parseXML(simpleXML('web', 'out')));
  assert.equal(simple.enabled, true);
  assert.equal(describeAdjustment(simple), '+5');
  assert.equal(describeAdjustment({...simple, adjustment: '-2'}), '-2');
  assert.equal(describeAdjustment({...simple, adjustmentType: 'ExactCapacity', adjustment: '40'}), '= 40');
  const step = policy(parseXML(stepXML('web', 'steps')));
  assert.equal(step.enabled, false);
  assert.deepEqual(step.steps, [{lower: '0', upper: '10', adjustment: '10'}, {lower: '10', upper: undefined, adjustment: '-30'}]);
  assert.equal(describeAdjustment(step), '[0, 10): +10%; [10, +inf): -30%');
});

test('form checks: capacity inside the limits, step policies need both numbers, a new group needs names and ordered sizes', () => {
  const selected = {name: 'web', min: 1, max: 10};
  assert.equal(capacityProblem(null, '2'), 'Select a group.');
  for (const bad of ['', ' ', '1.5', '-1', '01', 'x', '1e1']) assert.equal(capacityProblem(selected, bad), 'Enter a whole number.', bad);
  assert.match(capacityProblem(selected, '0'), /from 1 to 10/);
  assert.match(capacityProblem(selected, '11'), /from 1 to 10/);
  assert.equal(capacityProblem(selected, '1'), '');
  assert.equal(capacityProblem(selected, ' 10 '), '');
  const step = {group: 'web', name: 'steps', type: 'StepScaling'}, simple = {group: 'web', name: 'out', type: 'SimpleScaling'};
  assert.deepEqual(executeInput(step, {metric: '61.5', threshold: ' 50 ', honor: true}), {input: {AutoScalingGroupName: 'web', PolicyName: 'steps', MetricValue: '61.5', BreachThreshold: '50'}});
  for (const form of [{metric: '', threshold: '50'}, {metric: '61', threshold: ''}, {metric: 'x', threshold: '50'}, {metric: 'Infinity', threshold: '50'}]) assert.ok(executeInput(step, form).problem);
  assert.deepEqual(executeInput(simple, {metric: '1', threshold: '2', honor: false}), {input: {AutoScalingGroupName: 'web', PolicyName: 'out'}});
  assert.deepEqual(executeInput(simple, {honor: true}), {input: {AutoScalingGroupName: 'web', PolicyName: 'out', HonorCooldown: 'true'}});
  assert.deepEqual(createInput({name: ' web ', launch: ' lc ', min: '0', max: '3'}), {input: {AutoScalingGroupName: 'web', LaunchConfigurationName: 'lc', MinSize: '0', MaxSize: '3'}});
  for (const form of [{name: '', launch: 'lc', min: '0', max: '1'}, {name: 'g', launch: ' ', min: '0', max: '1'}, {name: 'g', launch: 'lc', min: '-1', max: '1'}, {name: 'g', launch: 'lc', min: '0', max: '1.5'}, {name: 'g', launch: 'lc', min: '2', max: '1'}]) assert.ok(createInput(form).problem);
});

test('the list shows every page the API returns and selecting a group loads its policies', async () => {
  const pages = {null: groupsPage(['a', 'b'], 't1'), t1: groupsPage(['c'])};
  const {request, seen} = server({DescribeAutoScalingGroups: form => reply(pages[form.get('NextToken')]),
    DescribePolicies: form => reply(form.get('NextToken') ? policiesPage([stepXML('b', 'steps')]) : policiesPage([simpleXML('b', 'out')], 'p1'))});
  const views = [];
  const c = createController(request, 'us-east-1', view => views.push(view));
  await c.loadGroups();
  assert.deepEqual(c.state().groups.map(item => item.name), ['a', 'b', 'c']);
  assert.equal(views[0].groupsLoading, true);
  assert.equal(c.state().groupsLoading, false);
  await c.select('b');
  assert.deepEqual(c.state().policies.map(item => item.name), ['out', 'steps']);
  assert.equal(c.selectedGroup().name, 'b');
  const policyCalls = seen.filter(entry => entry.action === 'DescribePolicies');
  assert.deepEqual(policyCalls.map(entry => [entry.form.get('AutoScalingGroupName'), entry.form.get('NextToken')]), [['b', null], ['b', 'p1']]);
  // Selecting the same group again asks nothing.
  await c.select('b');
  assert.equal(seen.filter(entry => entry.action === 'DescribePolicies').length, 2);
});

test('an answer for the previous selection that resolves last is dropped and its request aborted', async () => {
  const slow = deferred();
  const {request, seen} = server({DescribeAutoScalingGroups: () => reply(groupsPage(['a', 'b'])),
    DescribePolicies: form => form.get('AutoScalingGroupName') === 'a' ? slow.promise : reply(policiesPage([simpleXML('b', 'of-b')]))});
  const c = createController(request, 'us-east-1');
  await c.loadGroups();
  const first = c.select('a');
  assert.equal(c.state().policiesLoading, true);
  const second = c.select('b');
  // The old selection's detail is cleared at once and its request is aborted.
  assert.deepEqual(c.state().policies, []);
  assert.equal(seen.find(entry => entry.action === 'DescribePolicies' && entry.form.get('AutoScalingGroupName') === 'a').signal.aborted, true);
  await second;
  assert.deepEqual(c.state().policies.map(item => item.name), ['of-b']);
  slow.resolve(reply(policiesPage([simpleXML('a', 'of-a')])));
  await first;
  assert.deepEqual(c.state().policies.map(item => item.name), ['of-b']);
  assert.equal(c.state().policiesLoading, false);
  assert.equal(c.state().policiesError, '');
});

test('a failure for the previous selection that resolves last is not shown for the new one', async () => {
  const slow = deferred();
  const {request} = server({DescribeAutoScalingGroups: () => reply(groupsPage(['a', 'b'])),
    DescribePolicies: form => form.get('AutoScalingGroupName') === 'a' ? slow.promise : reply(policiesPage([]))});
  const c = createController(request, 'us-east-1');
  await c.loadGroups();
  const first = c.select('a');
  await c.select('b');
  slow.resolve(failure('AccessDenied', 'no', 403));
  await first;
  assert.equal(c.state().policiesError, '');
  // Clearing the selection clears the detail and asks nothing.
  await c.select(null);
  assert.equal(c.state().selected, null);
  assert.deepEqual(c.state().policies, []);
});

test('each section keeps its own error: a later success elsewhere never hides an earlier failure', async () => {
  let policiesFail = true, groupsFail = false;
  const {request} = server({
    DescribeAutoScalingGroups: () => groupsFail ? failure('AccessDenied', 'groups denied', 403) : reply(groupsPage(['a'])),
    DescribePolicies: () => policiesFail ? failure('AccessDenied', 'policies denied', 403) : reply(policiesPage([simpleXML('a', 'out')])),
    SetDesiredCapacity: () => reply(empty('SetDesiredCapacity')),
    ExecutePolicy: () => failure('ScalingActivityInProgress', 'cooling'),
  });
  const c = createController(request, 'us-east-1');
  await c.loadGroups();
  await c.select('a');
  assert.equal(c.state().policiesError, 'AccessDenied: policies denied');
  // A successful write and the group reload after it leave the policy failure visible.
  assert.equal(await c.setDesired('3', false), true);
  assert.equal(c.state().notice, 'SetDesiredCapacity a');
  assert.equal(c.state().writeError, '');
  assert.equal(c.state().policiesError, 'AccessDenied: policies denied');
  // A failed group reload does not clear the write notice or the policy failure.
  groupsFail = true;
  await c.loadGroups();
  assert.equal(c.state().groupsError, 'AccessDenied: groups denied');
  assert.deepEqual(c.state().groups, []);
  assert.equal(c.state().notice, 'SetDesiredCapacity a');
  assert.equal(c.state().policiesError, 'AccessDenied: policies denied');
  // A refused write is reported in the write section and leaves the other errors.
  groupsFail = false; policiesFail = false;
  await c.loadGroups();
  await c.select(null);
  await c.select('a');
  assert.equal(c.state().policiesError, '');
  assert.equal(await c.execute(c.state().policies[0], {honor: true}), false);
  assert.equal(c.state().writeError, 'ScalingActivityInProgress: cooling');
  assert.equal(c.state().notice, '');
  assert.equal(c.state().groupsError, '');
});

test('writes name the selected group, validate first, run one at a time and reload the groups', async () => {
  const gate = deferred();
  let desired = 2;
  const {request, seen} = server({
    DescribeAutoScalingGroups: () => reply(result('DescribeAutoScalingGroups', `<AutoScalingGroups>${groupXML('a', desired)}${groupXML('b')}</AutoScalingGroups>`)),
    DescribePolicies: form => reply(policiesPage([simpleXML(form.get('AutoScalingGroupName'), 'out'), stepXML(form.get('AutoScalingGroupName'), 'steps')])),
    SetDesiredCapacity: async form => { await gate.promise; desired = Number(form.get('DesiredCapacity')); return reply(empty('SetDesiredCapacity')); },
    ExecutePolicy: () => reply(empty('ExecutePolicy')),
    CreateAutoScalingGroup: () => reply(empty('CreateAutoScalingGroup')),
  });
  const writes = () => seen.filter(entry => !entry.action.startsWith('Describe'));
  const c = createController(request, 'us-east-1');
  await c.loadGroups();
  assert.equal(await c.setDesired('3', false), false);
  assert.equal(c.state().writeError, 'Select a group.');
  await c.select('a');
  assert.equal(await c.setDesired('11', false), false);
  assert.match(c.state().writeError, /from 1 to 10/);
  assert.equal(writes().length, 0);
  const running = c.setDesired('7', true);
  assert.equal(c.state().writing, true);
  // A second write while one is running is not sent.
  assert.equal(await c.execute(c.state().policies[0], {}), false);
  assert.equal(writes().length, 1);
  gate.resolve();
  assert.equal(await running, true);
  assert.deepEqual([...writes()[0].form.entries()].slice(2), [['AutoScalingGroupName', 'a'], ['DesiredCapacity', '7'], ['HonorCooldown', 'true']]);
  assert.equal(c.selectedGroup().desired, 7);
  assert.equal(c.state().writing, false);
  // A policy loaded for the previous selection is never run for the new one.
  const ofA = c.state().policies;
  await c.select('b');
  assert.equal(await c.execute(ofA[0], {}), false);
  assert.equal(c.state().writeError, 'Select a policy of the selected group.');
  assert.equal(await c.execute({...c.state().policies[0]}, {}), false);
  assert.equal(writes().length, 1);
  const ofB = c.state().policies;
  assert.equal(await c.execute(ofB[1], {metric: '', threshold: '50'}), false);
  assert.match(c.state().writeError, /metric value/);
  assert.equal(await c.execute(ofB[1], {metric: '61', threshold: '50'}), true);
  assert.deepEqual([...writes()[1].form.entries()].slice(2), [['AutoScalingGroupName', 'b'], ['PolicyName', 'steps'], ['MetricValue', '61'], ['BreachThreshold', '50']]);
  assert.equal(c.state().notice, 'ExecutePolicy steps');
  // The policies of the selection stay after a write.
  assert.equal(c.state().policies, ofB);
  assert.equal(await c.create({name: '', launch: '', min: '0', max: '1'}), false);
  assert.equal(await c.create({name: 'new', launch: 'web', min: '0', max: '1'}), true);
  assert.deepEqual([...writes()[2].form.entries()].slice(2), [['AutoScalingGroupName', 'new'], ['LaunchConfigurationName', 'web'], ['MinSize', '0'], ['MaxSize', '1']]);
});

test('a selected group that disappears from the list is deselected, and a closed panel stops publishing', async () => {
  let names = ['a', 'b'];
  const {request, seen} = server({DescribeAutoScalingGroups: () => reply(groupsPage(names)), DescribePolicies: () => reply(policiesPage([simpleXML('b', 'out')]))});
  const views = [];
  const c = createController(request, 'us-east-1', view => views.push(view));
  await c.loadGroups();
  await c.select('b');
  assert.equal(c.state().policies.length, 1);
  names = ['a'];
  await c.loadGroups();
  assert.equal(c.state().selected, null);
  assert.deepEqual(c.state().policies, []);
  assert.equal(c.state().groupsLoading, false);
  // A reload that starts while another is running aborts the older one.
  const slow = deferred();
  const racing = server({DescribeAutoScalingGroups: () => slow.promise});
  const d = createController(racing.request, 'us-east-1');
  const older = d.loadGroups();
  const newer = d.loadGroups();
  assert.equal(racing.seen[0].signal.aborted, true);
  slow.resolve(reply(groupsPage(['z'])));
  await Promise.all([older, newer]);
  assert.deepEqual(d.state().groups.map(item => item.name), ['z']);
  const count = views.length;
  c.close();
  await c.loadGroups();
  assert.equal(views.length, count);
  assert.ok(seen.length > 0);
});

test('the outcome of a write for one group is cleared when another group is selected', async () => {
  const {request} = server({DescribeAutoScalingGroups: () => reply(groupsPage(['a', 'b'])), DescribePolicies: () => reply(policiesPage([])),
    SetDesiredCapacity: form => form.get('DesiredCapacity') === '9' ? failure('ScalingActivityInProgress', 'cooling') : reply(empty('SetDesiredCapacity'))});
  const c = createController(request, 'us-east-1');
  await c.loadGroups();
  await c.select('a');
  assert.equal(await c.setDesired('9', true), false);
  assert.equal(c.state().writeError, 'ScalingActivityInProgress: cooling');
  // Selecting the same group keeps what its write reported.
  await c.select('a');
  assert.equal(c.state().writeError, 'ScalingActivityInProgress: cooling');
  await c.select('b');
  assert.equal(c.state().writeError, '');
  assert.equal(await c.setDesired('3', false), true);
  assert.equal(c.state().notice, 'SetDesiredCapacity b');
  await c.select('a');
  assert.equal(c.state().notice, '');
  assert.equal(c.state().writeError, '');
});

test('the outcome of a write that completes after another group was selected is dropped', async () => {
  const answers = [];
  const {request} = server({DescribeAutoScalingGroups: () => reply(groupsPage(['a', 'b'])), DescribePolicies: () => reply(policiesPage([])),
    SetDesiredCapacity: () => { const answer = deferred(); answers.push(answer); return answer.promise; }});
  const c = createController(request, 'us-east-1');
  await c.loadGroups();
  await c.select('a');
  // A failure for a that arrives once b is selected is not shown under b.
  const failed = c.setDesired('9', true);
  await c.select('b');
  answers.shift().resolve(failure('ScalingActivityInProgress', 'cooling'));
  assert.equal(await failed, false);
  assert.equal(c.state().selected, 'b');
  assert.equal(c.state().writeError, '');
  assert.equal(c.state().writing, false);
  // Nor is a success for b that arrives once a is selected again.
  const done = c.setDesired('3', false);
  await c.select('a');
  answers.shift().resolve(reply(empty('SetDesiredCapacity')));
  assert.equal(await done, true);
  assert.equal(c.state().notice, '');
  assert.equal(c.state().writeError, '');
  // A write that completes under its own selection still reports.
  const kept = c.setDesired('4', false);
  answers.shift().resolve(failure('ScalingActivityInProgress', 'still cooling'));
  assert.equal(await kept, false);
  assert.equal(c.state().writeError, 'ScalingActivityInProgress: still cooling');
});

test('the outcome of a write for a group is shown when that group is selected again before the write completes', async () => {
  const answers = [];
  const later = () => { const answer = deferred(); answers.push(answer); return answer.promise; };
  const {request} = server({DescribeAutoScalingGroups: () => reply(groupsPage(['a', 'b'])), DescribePolicies: () => reply(policiesPage([])),
    SetDesiredCapacity: later, CreateAutoScalingGroup: later});
  const c = createController(request, 'us-east-1');
  await c.loadGroups();
  await c.select('a');
  // A failure for a that arrives after a -> b -> a belongs to the group on screen.
  const failed = c.setDesired('9', true);
  await c.select('b');
  await c.select('a');
  assert.equal(c.state().writeError, '');
  answers.shift().resolve(failure('ScalingActivityInProgress', 'cooling'));
  assert.equal(await failed, false);
  assert.equal(c.state().selected, 'a');
  assert.equal(c.state().writeError, 'ScalingActivityInProgress: cooling');
  assert.equal(c.state().notice, '');
  assert.equal(c.state().writing, false);
  // So does a success.
  const done = c.setDesired('3', false);
  await c.select('b');
  await c.select('a');
  answers.shift().resolve(reply(empty('SetDesiredCapacity')));
  assert.equal(await done, true);
  assert.equal(c.state().notice, 'SetDesiredCapacity a');
  assert.equal(c.state().writeError, '');
  // A new group is created under the selection of the moment: its outcome
  // is kept when that selection is back, and dropped when it is not.
  const created = c.create({name: 'c', launch: 'web', min: '1', max: '2'});
  await c.select('b');
  await c.select('a');
  answers.shift().resolve(failure('AlreadyExists', 'c exists'));
  assert.equal(await created, false);
  assert.equal(c.state().writeError, 'AlreadyExists: c exists');
  const lost = c.create({name: 'd', launch: 'web', min: '1', max: '2'});
  await c.select('b');
  answers.shift().resolve(failure('AlreadyExists', 'd exists'));
  assert.equal(await lost, false);
  assert.equal(c.state().selected, 'b');
  assert.equal(c.state().writeError, '');
});
