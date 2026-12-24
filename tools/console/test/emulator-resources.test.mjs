import assert from 'node:assert/strict';
import {createRequire} from 'node:module';
import {fileURLToPath} from 'node:url';
import test from 'node:test';
import {build} from 'esbuild';
import {serviceAvailable} from '../src/console-navigation.mjs';
import {EMULATOR_COLUMNS, InvalidList, capabilitiesForOperator, compareResources, emulatorHint, emulatorList, matchesResource, readEmulatorResources, resourceText, statusKind} from '../src/emulator-resources.mjs';
import {operations as scalingOperations} from '../src/application-autoscaling.mjs';
import {quotaOperations} from '../src/service-quotas.mjs';
import {mountConsole} from './mounted-console.mjs';

const require = createRequire(import.meta.url);
const {outputFiles} = await build({
  absWorkingDir: fileURLToPath(new URL('..', import.meta.url)),
  entryPoints: ['src/emulator-resources.jsx'], bundle: true, platform: 'node', format: 'cjs', write: false,
  loader: {'.css': 'empty'}, external: ['react', 'react-dom', 'react/jsx-runtime'], define: {'process.env.NODE_ENV': '"production"'},
});
const module = {exports: {}};
Function('require', 'module', 'exports', outputFiles[0].text)(require, module, module.exports);
const {createElement} = require('react'), {renderToStaticMarkup} = require('react-dom/server');

const delegated = {emulatorResources: {
  cloudformation: 'all', lambda: 'all', dynamodb: 'all', 'cognito-idp': 'all', s3: 'all', iam: 'all', logs: 'all', states: 'all', codebuild: 'part',
}};
const operator = 'simulator-admin';

test('a delegated service shows the list of the AWS Emulator on its own page', () => {
  const pages = {cfn: 'cloudformation', lambda: 'lambda', dynamodb: 'dynamodb', 'cognito-idp': 'cognito-idp', s3: 's3', iam: 'iam', logs: 'logs'};
  for (const [page, service] of Object.entries(pages)) {
    const view = emulatorList(delegated, page);
    assert.equal(view.service, service);
    assert.equal(view.partial, false);
    for (const column of view.columns) assert.equal(EMULATOR_COLUMNS[column].length, 2);
  }
  assert.equal(emulatorList(delegated, 'catalog', 'stepfunctions').service, 'states');
  assert.equal(emulatorList(delegated, 'catalog', 'codebuild').partial, true);
});

test('every other page keeps the view of the simulator', () => {
  for (const [capabilities, page, model] of [
    [null, 'lambda'], [{}, 'lambda'], [{emulatorResources: {s3: 'all'}}, 'lambda'], [{emulatorResources: {lambda: true}}, 'lambda'],
    [delegated, 'kms'], [delegated, 'catalog'], [delegated, 'catalog', 'glue'], [delegated, 'codebuild'],
  ]) assert.equal(emulatorList(capabilities, page, model), null);
});

test('only the operator outside a session scope keeps the delegated lists', () => {
  const scoped = {...delegated, consoleScope: {region: 'us-east-1'}};
  assert.equal(capabilitiesForOperator(delegated, operator), delegated);
  assert.deepEqual(capabilitiesForOperator({services: {}, ...delegated}, 'reader'), {services: {}});
  assert.deepEqual(capabilitiesForOperator(scoped, operator), {consoleScope: scoped.consoleScope});
  for (const other of [null, {services: {}}]) assert.equal(capabilitiesForOperator(other, 'reader'), other);
});

test('delegated user pools make the Cognito page available', () => {
  assert.equal(serviceAvailable('cognito-idp', {services: {}}), false);
  assert.equal(serviceAvailable('cognito-idp', {services: {}, ...delegated}), true);
  assert.equal(serviceAvailable('cognito-idp', {services: {}, emulatorResources: {'cognito-idp': 'part'}}), false);
});

test('a list is read for one service and Region, and an answer about another one is refused', async () => {
  const answers = body => async (path, {signal}) => {
    assert.equal(path, '/_simulator/v1/emulator-resources/lambda?region=us-west-2');
    assert.ok(signal);
    return {json: async () => body};
  };
  const good = {Service: 'lambda', Region: 'us-west-2', Items: [{name: 'lend'}], Truncated: true};
  const read = body => readEmulatorResources(answers(body), 'lambda', 'us-west-2', new AbortController().signal);
  assert.deepEqual(await read(good), {items: [{name: 'lend'}], truncated: true});
  for (const change of [{Service: 's3'}, {Region: 'us-east-1'}, {Items: null}, {Items: [{}]}, {Items: [{name: ''}]}, {Items: [{name: 7}]}, {Truncated: undefined}]) {
    await assert.rejects(read({...good, ...change}), InvalidList);
  }
  await assert.rejects(read(null), InvalidList);
  const unreadable = failure => readEmulatorResources(async () => ({json: async () => { throw failure; }}), 'lambda', 'us-west-2', new AbortController().signal);
  await assert.rejects(unreadable(new SyntaxError('not JSON')), InvalidList);
  const cancelled = new DOMException('The operation was aborted.', 'AbortError');
  await assert.rejects(unreadable(cancelled), failure => failure === cancelled);
});

test('values read as an operator expects them', () => {
  assert.equal(resourceText('retention', 0, 'en-US'), 'Never expire');
  assert.deepEqual([1, 2].map(days => resourceText('retention', days, 'en-US')), ['1 day', '2 days']);
  assert.equal(resourceText('retention', 30, 'ja-JP'), '30日');
  assert.equal(resourceText('timeout', 30, 'en-US'), '30 s');
  assert.equal(resourceText('memory', 256, 'en-US'), '256 MB');
  assert.equal(resourceText('bytes', 0, 'en-US'), '0');
  assert.equal(resourceText('items', 1234567, 'en-US'), '1,234,567');
  for (const value of ['', null, undefined]) assert.equal(resourceText('description', value, 'en-US'), '—');
  assert.equal(resourceText('created', '', 'en-US'), '—');
  assert.equal(resourceText('modified', 'not a date', 'en-US'), 'not a date');
  assert.notEqual(resourceText('created', '2026-12-01T00:00:00Z', 'en-US'), '2026-12-01T00:00:00Z');
  for (const [status, kind] of [['CREATE_COMPLETE', 'success'], ['ACTIVE', 'success'], ['UPDATE_ROLLBACK_COMPLETE', 'error'], ['DELETE_FAILED', 'error'],
    ['UPDATE_IN_PROGRESS', 'in-progress'], ['UPDATE_COMPLETE_CLEANUP_IN_PROGRESS', 'in-progress'], ['CREATING', 'in-progress'], ['UPDATING', 'in-progress'], ['DELETING', 'in-progress'], ['ARCHIVED', 'info'], ['INCOMPLETE', 'pending']]) {
    assert.equal(statusKind(status), kind, status);
  }
});

test('rows sort by number, instant and text, with missing values first', () => {
  const sorted = (column, ...values) => values.map(value => ({[column]: value})).sort((a, b) => compareResources(column, a, b)).map(item => item[column]);
  assert.deepEqual(sorted('items', 10, 9, null, 0), [null, 0, 9, 10]);
  assert.deepEqual(sorted('name', 'b', 'a', 'B'), ['a', 'b', 'B']);
  const [early, later, last] = ['2026-12-01T09:00:00.000+09:00', '2026-12-01T00:00:00.5Z', '2026-12-01T01:00:00Z'];
  for (const column of ['created', 'modified']) assert.deepEqual(sorted(column, last, 'soon', later, '', early), ['', 'soon', early, later, last]);
});

test('search finds the text in the table and the value behind it', () => {
  const view = emulatorList({emulatorResources: {logs: 'all', lambda: 'all'}}, 'logs'), group = {name: '/desk', retention: 0, bytes: 1234567, created: '2026-12-01T00:00:00Z'};
  for (const [words, locale] of [['never', 'en-US'], ['失効しない', 'ja-JP'], ['1,234', 'en-US'], ['1234', 'en-US'], ['2026-12-01t00', 'ja-JP'], ['/desk', 'ja-JP']]) {
    assert.equal(matchesResource(view, group, words, locale), true, words);
  }
  for (const [words, locale] of [['never', 'ja-JP'], ['30', 'en-US']]) assert.equal(matchesResource(view, group, words, locale), false, words);
  assert.equal(matchesResource(emulatorList(delegated, 'lambda'), {name: 'lend', timeout: 30}, '30秒', 'ja-JP'), true);
  assert.equal(matchesResource(view, {...group, arn: 'hidden'}, 'hidden', 'en-US'), false);
});

test('the service menu describes a delegated service by its list', () => {
  assert.deepEqual(emulatorHint(delegated, 'cognito-idp'), ['User pools in the AWS Emulator (read-only)', 'AWS Emulator のユーザープール（読み取り専用）']);
  assert.equal(emulatorHint(delegated, 'kms'), null);
});

const render = (view, label) => renderToStaticMarkup(createElement(module.exports.default, {
  view, label, region: 'us-east-1', request: () => assert.fail('no request while rendering'),
}));

test('the page names its owner and offers no change', () => {
  const page = render(emulatorList(delegated, 'lambda'), 'Lambda');
  assert.match(page, /Lambda · Functions/);
  assert.match(page, /The AWS Emulator owns this service/);
  assert.match(page, /Loading resources/);
  assert.doesNotMatch(page, /Create|Delete|has no resources|page below|Region/);
  const part = render(emulatorList(delegated, 'catalog', 'codebuild'), 'CodeBuild');
  assert.match(part, /CodeBuild · Build projects/);
  assert.match(part, /The page below belongs to the simulator and does not show them/);
  assert.doesNotMatch(part, /owns this service/);
  for (const name of ['Next page of ', 'Previous page of ', '']) assert.match(part, new RegExp('aria-label="' + name + 'CodeBuild · Build projects"'));
  assert.match(render(emulatorList(delegated, 's3'), 'S3'), /shows every Region/);
  assert.match(render(emulatorList(delegated, 'iam'), 'IAM'), /the same in every Region/);
});

// The remaining tests open the whole console and count what it asks for.
const lists = '/_simulator/v1/emulator-resources/';
const answerOf = (path, items, truncated = false) => {
  const url = new URL(path, 'http://localhost');
  return {Service: url.pathname.slice(lists.length), Region: url.searchParams.get('region'), Items: items, Truncated: truncated};
};
const paths = opened => opened.requests.map(it => it.path);
const ownTable = opened => opened.find('table', props => props.ariaLabels?.tableLabel?.includes(' · '));
const names = opened => ownTable(opened).props.items.map(item => item.name);
const button = (opened, label) => opened.find('button', (props, it) => opened.text(it).trim() === label || props.ariaLabel === label || props['aria-label'] === label);
// A user cannot press a disabled control, so a test cannot either.
const press = async (opened, label) => {
  const found = button(opened, label);
  assert.ok(!found.props.disabled, label + ' is disabled');
  found.props.onClick();
  await opened.settle();
};
const chooseUtility = async (opened, title, id) => {
  opened.find('top-navigation').props.utilities.find(it => it.title === title).onItemClick({detail: {id}});
  await opened.settle();
};
const held = () => { let open; const answer = new Promise(resolve => { open = resolve; }); return {answer, open}; };
const become = async (opened, principal) => {
  await chooseUtility(opened, 'Account', 'identity');
  opened.find('input', props => props.autoFocus).props.onChange({detail: {value: principal}});
  opened.nodes();
  await press(opened, 'Choose identity');
};
const services = {lambda: {console: true}, s3: {console: true}};

for (const [end, late] of [['answer', path => answerOf(path, [{name: 'old'}])], ['failure', () => [502, {error: 'late'}]]]) test('a late ' + end + ' does not replace a newer list, even when a refresh is forced past the disabled button', async () => {
  const slow = held(), answers = [slow.answer];
  const opened = await mountConsole({capabilities: {services, ...delegated}, hash: '#/lambda', answer: path => answers.shift() ?? answerOf(path, [{name: 'new'}])});
  assert.equal(button(opened, 'Refresh the list').props.disabled, true);
  // The page offers no refresh now. The call stands for any overlap of reads.
  button(opened, 'Refresh the list').props.onClick();
  await opened.settle();
  assert.deepEqual(names(opened), ['new']);
  slow.open(late(paths(opened)[0]));
  await opened.settle();
  assert.deepEqual(names(opened), ['new']);
  assert.deepEqual(paths(opened), Array(2).fill(lists + 'lambda?region=us-east-1'));
  assert.deepEqual(opened.requests.map(it => it.options.signal.aborted), [true, false]);
});

test('a change of the Region or service reads one new list and drops the old answer', async () => {
  const slow = held(), answers = [slow.answer];
  const opened = await mountConsole({capabilities: {services, ...delegated}, hash: '#/lambda', answer: path => answers.shift() ?? answerOf(path, [{name: path}])});
  const search = () => ownTable(opened).props.filter.props;
  search().onChange({detail: {filteringText: 'desk'}});
  await chooseUtility(opened, 'Region', 'us-west-2');
  assert.equal(search().filteringText, '');
  slow.open(answerOf(paths(opened)[0], [{name: 'old'}]));
  await opened.settle();
  assert.deepEqual(names(opened), [lists + 'lambda?region=us-west-2']);
  search().onChange({detail: {filteringText: 'lambda'}});
  opened.location.hash = '#/dynamodb';
  await opened.settle();
  assert.equal(search().filteringText, '');
  assert.deepEqual(names(opened), [lists + 'dynamodb?region=us-west-2']);
  assert.deepEqual(paths(opened), ['lambda?region=us-east-1', 'lambda?region=us-west-2', 'dynamodb?region=us-west-2'].map(it => lists + it));
  assert.deepEqual(opened.requests.map(it => it.options.signal.aborted), [true, true, false]);
});

const lateEnds = [['answer', path => answerOf(path, [{name: 'old'}])], ['failure', () => [502, {error: 'late'}]]];
const failureShown = opened => opened.nodes().some(it => it.type === 'alert' && it.props.type === 'error');

for (const [end, late] of lateEnds) test('a late ' + end + ' of the service that was left shows nothing', async () => {
  const slow = held(), answers = [slow.answer];
  const opened = await mountConsole({capabilities: {services, ...delegated}, hash: '#/lambda', answer: path => answers.shift() ?? answerOf(path, [{name: 'new'}])});
  assert.equal(button(opened, 'Refresh the list').props.disabled, true);
  opened.location.hash = '#/dynamodb';
  await opened.settle();
  assert.equal(opened.requests[0].options.signal.aborted, true);
  slow.open(late(paths(opened)[0]));
  await opened.settle();
  assert.deepEqual(names(opened), ['new']);
  assert.equal(failureShown(opened), false);
  assert.equal(opened.text(ownTable(opened).props.empty).includes('late'), false);
});

for (const [end, late] of lateEnds) test('a late ' + end + ' shows nothing after the choice of another identity', async () => {
  const slow = held(), answers = [slow.answer];
  const opened = await mountConsole({capabilities: {services, identitySelection: true, ...delegated}, hash: '#/cognito-idp',
    answer: path => !path.startsWith(lists) ? [403, {message: 'denied'}] : answers.shift() ?? answerOf(path, [{name: 'new'}])});
  await become(opened, 'reader');
  assert.equal(opened.requests[0].options.signal.aborted, true);
  slow.open(late(paths(opened)[0]));
  await opened.settle();
  assert.equal(!!ownTable(opened), false);
  assert.equal(failureShown(opened), false);
  await become(opened, operator);
  assert.deepEqual(names(opened), ['new']);
});

for (const [locale, words] of [
  ['en', {again: 'Try again', failed: 'Could not read the AWS Emulator', invalid: 'The simulator returned an invalid list.', refresh: 'Refresh the list', empty: 'The AWS Emulator has no resources of this kind.',
    running: 'Check that the AWS Emulator is running', inUse: 'Another request is using these resources.', retry: 'Try again later.',
    more: 'Only the first 1 resources are shown. There can be more.'}],
  ['ja', {again: '再試行', failed: 'AWS Emulator から読み込めませんでした', invalid: 'シミュレーターが返した一覧の形式が正しくありません。', refresh: '一覧を更新', empty: 'AWS Emulator に、この種類のリソースはありません。',
    running: 'AWS Emulator が動作していることを確認', inUse: 'ほかの要求がこれらの資源を使っています。', retry: 'しばらくしてから、もう一度お試しください。',
    more: '先頭の 1 件を表示しています。ほかにもある可能性があります。'}],
]) {
  test('a failed read shows its reason until another one succeeds (' + locale + ')', async () => {
    const answers = [[502, {error: 'The AWS Emulator did not answer.'}], {}, '<html>incomplete', null];
    const opened = await mountConsole({capabilities: {services, ...delegated}, hash: '#/s3', locale, answer: path => answers.shift() ?? answerOf(path, [])});
    const shown = () => opened.text(ownTable(opened).props.empty);
    assert.ok(shown().includes('The AWS Emulator did not answer.') && opened.find('alert', props => props.header === words.failed), shown());
    await press(opened, words.again);
    assert.ok(shown().includes(words.invalid), shown());
    await press(opened, words.refresh);
    assert.ok(shown().includes(words.invalid), shown());
    assert.equal(shown().includes('incomplete'), false, shown());
    await press(opened, words.refresh);
    assert.equal(shown().trim(), words.empty);
    assert.deepEqual(paths(opened), Array(4).fill(lists + 's3?region=us-east-1'));
  });

  test('a list whose stacks another request holds is not a failure of the AWS Emulator (' + locale + ')', async () => {
    const held = {error: 'Another request is using these resources. Try again later.'};
    const answers = [[503, held], [503, {error: 'Another text.'}], [502, held]];
    const opened = await mountConsole({capabilities: {services, ...delegated}, hash: '#/cfn', locale, answer: path => answers.shift() ?? answerOf(path, [{name: 'desk'}], true)});
    const shown = () => opened.text(ownTable(opened).props.empty);
    const headed = header => !!opened.find('alert', props => props.header === header);
    for (let turn = 0; turn < 2; turn++) {
      assert.equal(headed(words.inUse), true);
      assert.ok(shown().includes(words.retry), shown());
      assert.equal(shown().includes(words.running), false, shown());
      await press(opened, words.again);
    }
    // Only the status tells, so the same text with another status is a failed read.
    assert.equal(headed(words.failed), true);
    assert.ok(shown().includes(words.running), shown());
    await press(opened, words.again);
    assert.deepEqual(names(opened), ['desk']);
    assert.ok(opened.text(ownTable(opened).props.header).includes(words.more));
  });
}

test('a filter covers every page and a limited list says so', async () => {
  const items = Array.from({length: 45}, (_, index) => ({name: 'desk-' + String(index).padStart(2, '0'), timeout: index === 7 ? 90 : 3}));
  const answers = [items, items.slice(0, 21)];
  const opened = await mountConsole({capabilities: {services, ...delegated}, hash: '#/lambda', answer: path => answerOf(path, answers.shift(), true)});
  const filter = () => ownTable(opened).props.filter.props;
  assert.equal(names(opened).length, 20);
  assert.match(opened.text(ownTable(opened).props.header), /Only the first 45 resources are shown\. There can be more\./);
  const pagination = ownTable(opened).props.pagination.props;
  assert.equal(pagination.pagesCount, 3);
  pagination.onChange({detail: {currentPageIndex: 3}});
  assert.deepEqual(names(opened), items.slice(40).map(item => item.name));
  ownTable(opened).props.onSortingChange({detail: {sortingColumn: {sortingField: 'timeout'}, isDescending: true}});
  assert.equal(names(opened).length, 5);
  filter().onChange({detail: {filteringText: '3 s'}});
  assert.equal(filter().countText, '44 matches');
  assert.equal(names(opened)[0], 'desk-00');
  filter().onChange({detail: {filteringText: '90 s'}});
  assert.equal(filter().countText, '1 match');
  assert.deepEqual(names(opened), ['desk-07']);
  filter().onChange({detail: {filteringText: ''}});
  assert.equal(names(opened)[0], 'desk-07');
  ownTable(opened).props.pagination.props.onChange({detail: {currentPageIndex: 3}});
  await press(opened, 'Refresh the list');
  assert.equal(names(opened).length, 1);
  assert.equal(opened.requests.length, 2);
});

test('an exercise identity gets the pages of the simulator, and the operator the lists again', async () => {
  const opened = await mountConsole({capabilities: {services, identitySelection: true, ...delegated}, hash: '#/cognito-idp', answer: path => path.startsWith(lists) ? answerOf(path, [{name: 'readers', id: 'us-east-1_a'}]) : [403, {message: 'denied'}]});
  const link = () => opened.find('side-navigation').props.items.find(item => item.href === '#/cognito-idp')?.text;
  const menu = async () => {
    await press(opened, 'Services');
    const entry = opened.nodes().find(it => it.type === 'button' && it.props['aria-label'] === 'Lambda');
    await press(opened, 'Services');
    return opened.text(entry);
  };
  assert.deepEqual(names(opened), ['readers']);
  assert.equal(link(), 'User pools');
  assert.match(await menu(), /Functions in the AWS Emulator \(read-only\)/);
  await become(opened, 'reader');
  assert.equal(!!ownTable(opened), false);
  assert.equal(!!opened.find('CognitoPasswordConsole'), false);
  assert.equal(link(), 'Application user');
  assert.match(await menu(), /Run functions/);
  await become(opened, operator);
  assert.deepEqual(names(opened), ['readers']);
  assert.deepEqual(paths(opened).filter(path => path.startsWith(lists)), Array(2).fill(lists + 'cognito-idp?region=us-east-1'));
});

// Descriptors as the catalog describes these services, cut to what decides
// which readers the page starts.
const resource = (kind, list, wire, extra = {}) => ({kind, arnMember: 'arn', nameMember: 'name', arnWire: 'arn', nameWire: 'name', limit: 100, ...extra,
  operations: {list: {name: list, method: 'POST', uri: '/', members: [], ...wire}}});
const described = (model, title, jsonVersion, targetPrefix, signingName, resources, operations = []) => ({model, title, protocol: 'json', jsonVersion,
  targetPrefix, signingName, account: '000000000000', operations: [...resources.map(it => it.operations.list.name), ...operations], officialOperations: 99,
  issues: [], bounds: [], inputShapes: {}, source: {package: 'botocore', version: '1', file: '', license: ''}, resources});
const paged = member => ({inputToken: member, outputToken: member, members: [{name: member, type: 'string'}]});
const tokens = paged('nextToken');
const glueList = (items, name) => ({items, itemName: name, ...paged('NextToken')});
const machine = (kind, list, items, arn) => resource(kind, list, {items, itemName: 'name', itemArn: arn, ...tokens}, {arnMember: arn, arnWire: arn});
const catalog = [
  described('glue', 'AWS Glue', '1.1', 'AWSGlue', 'glue',
    [resource('database', 'GetDatabases', glueList('DatabaseList', 'Name'), {nameWire: 'Name'})], ['GetJobs', 'ListJobs', 'StartJobRun', 'GetJobRun', 'GetJobRuns']),
  described('stepfunctions', 'AWS Step Functions', '1.0', 'AWSStepFunctions', 'states',
    [machine('stateMachine', 'ListStateMachines', 'stateMachines', 'stateMachineArn'), machine('activity', 'ListActivities', 'activities', 'activityArn')]),
  described('codebuild', 'AWS CodeBuild', '1.1', 'CodeBuild_20161006', 'codebuild',
    [resource('project', 'ListProjects', {valueItems: 'projects', valueMember: 'name', ...tokens}),
      resource('reportGroup', 'ListReportGroups', {valueItems: 'reportGroups', valueMember: 'arn', ...tokens})],
    ['ListBuildsForProject', 'BatchGetBuilds', 'StartBuild', 'StopBuild', 'BatchDeleteBuilds']),
];
// Every first page of the simulator has one row and a second page with another
// row, under the token member its operation names.
const ownRows = {
  GetDatabases: ['NextToken', 'DatabaseList', page => [{Name: 'own' + page}]],
  ListJobs: ['NextToken', 'JobNames', () => []],
  ListStateMachines: ['nextToken', 'stateMachines', page => [{name: 'own-machine' + page, stateMachineArn: 'arn:machine' + page}]],
  ListActivities: ['nextToken', 'activities', page => [{name: 'own-activity' + page, activityArn: 'arn:activity' + page}]],
  ListProjects: ['nextToken', 'projects', page => ['own' + page]],
  ListReportGroups: ['nextToken', 'reportGroups', page => ['arn:own' + page]],
  ListBuilds: ['nextToken', 'ids', () => []],
};
const ownPage = options => {
  const [prefix, operation] = new Headers(options.headers).get('X-Amz-Target').split('.');
  assert.ok(ownRows[operation], prefix + '.' + operation);
  const [member, items, rows] = ownRows[operation];
  return JSON.parse(options.body)[member] ? {[items]: rows('-2')} : {[items]: rows(''), [member]: 'more'};
};
// The Glue page has a second reader for jobs, which follows the second page.
const glueReads = ['AWSGlue.GetDatabases', 'AWSGlue.ListJobs', 'AWSGlue.ListJobs'];
const openCatalog = (share, {services = catalog, own = ownPage, list = path => answerOf(path, [{name: 'bind', arn: 'arn:bind'}])} = {}) => mountConsole({
  capabilities: {services: {catalog: {descriptors: '/descriptors', services: []}}, emulatorResources: {states: 'all', codebuild: share, logs: 'all'}}, hash: '#/catalog',
  answer: (path, options) => path === '/descriptors' ? {services} : path.startsWith(lists) ? list(path) : own(options),
});
const calls = opened => opened.requests.map(it => new Headers(it.options.headers).get('X-Amz-Target') ?? it.path).filter(it => it !== '/descriptors');
const select = async (opened, value) => {
  const picker = opened.find('select', props => props.options?.some(it => it.value === value));
  assert.ok(!picker.props.disabled, 'the picker is disabled');
  picker.props.onChange({detail: {selectedOption: {value}}});
  await opened.settle();
};
const tab = async (opened, id) => {
  opened.find('tabs').props.onChange({detail: {activeTabId: id}});
  await opened.settle();
};
const section = (opened, title) => opened.find('header', (_, it) => opened.text(it.props.children).trim() === title);
// The table of the simulator's resources is, after that of its builds, the one that can select rows.
const nativeTable = opened => opened.find('table', props => ![undefined, 'Builds in the simulator'].includes(props.ariaLabels?.selectionGroupLabel));

// React keeps the picker, and the focus in it, while its place stays the same.
const pickerIsFirst = opened => {
  const [first] = opened.find('content-layout').props.children.flatMap(it => it?.props?.children ?? []);
  assert.equal(first.props.label, 'Catalog service');
};

test('the catalog asks only the owner of the selected service', async () => {
  const opened = await openCatalog('all');
  assert.deepEqual(calls(opened).sort(), glueReads);
  assert.equal(!!ownTable(opened), false);
  for (const [model, own] of [['stepfunctions', 'states'], ['codebuild', 'codebuild']]) {
    opened.requests.length = 0;
    await select(opened, model);
    assert.deepEqual(calls(opened), [lists + own + '?region=us-east-1']);
    assert.deepEqual(names(opened), ['bind']);
    assert.equal(opened.nodes().filter(it => it.type === 'table').length, 1);
    pickerIsFirst(opened);
    assert.equal(ownTable(opened).props.filter.props.filteringText, '');
    ownTable(opened).props.filter.props.onChange({detail: {filteringText: 'bind'}});
  }
  opened.requests.length = 0;
  assert.equal(!!section(opened, 'Builds'), false);
  assert.equal(!!opened.find('tabs'), false);
  await select(opened, 'glue');
  assert.deepEqual(calls(opened).sort(), glueReads);
  assert.equal(!!ownTable(opened), false);
});

test('delegated build projects stay above the view of the simulator while it changes', async () => {
  const opened = await openCatalog('part');
  await select(opened, 'codebuild');
  const projects = 'CodeBuild_20161006.ListProjects', builds = 'CodeBuild_20161006.ListBuilds';
  // The list of the simulator and the builds each read the projects, and the builds follow the second page.
  assert.deepEqual(calls(opened).filter(it => !it.startsWith('AWSGlue.')).sort(), [lists + 'codebuild?region=us-east-1', builds, builds, projects, projects, projects].sort());
  assert.equal(!!section(opened, 'Builds'), true);
  assert.equal(opened.find('form-field', props => props.label === 'Build project').props.children[0].props.options.length, 2);
  const own = ownTable(opened), native = nativeTable(opened);
  assert.deepEqual([own, native].map(it => it.props.items[0].name), ['bind', 'own']);
  pickerIsFirst(opened);
  assert.deepEqual([own, native].map(it => it.props.pagination.props.ariaLabels.paginationLabel), ['CodeBuild · Build projects', 'Projects']);
  own.props.filter.props.onChange({detail: {filteringText: 'bin'}});
  opened.requests.length = 0;
  await tab(opened, 'reportGroup');
  assert.deepEqual(calls(opened), ['CodeBuild_20161006.ListReportGroups']);
  assert.equal(nativeTable(opened).props.items[0].arn, 'arn:own');
  assert.equal(!!section(opened, 'Builds'), true);
  assert.equal(ownTable(opened).props.filter.props.filteringText, 'bin');
  opened.requests.length = 0;
  await chooseUtility(opened, 'Region', 'us-west-2');
  assert.deepEqual(calls(opened).sort(), glueReads);
  assert.equal(!!ownTable(opened), false);
});

// The operator follows a build of a delegated project without a click.
test('the builds of delegated projects show their phases and their log, and are read again', async t => {
  t.mock.timers.enable({apis: ['setTimeout']});
  const build = (number, more) => ({id: 'bind:' + number, projectName: 'bind', buildNumber: number, buildStatus: 'SUCCEEDED', currentPhase: 'COMPLETED', buildComplete: true, startTime: 1000 * number, endTime: 1000 * number + 95,
    phases: [{phaseType: 'BUILD', phaseStatus: 'SUCCEEDED', startTime: 1000 * number, endTime: 1000 * number + 65}, {phaseType: 'COMPLETED', startTime: 1000 * number + 95}], logs: {groupName: '/builds/bind', streamName: 'run-' + number}, ...more});
  let builds = [build(1), build(2, {buildStatus: 'IN_PROGRESS', currentPhase: 'BUILD', buildComplete: false, endTime: undefined, phases: [{phaseType: 'BUILD', startTime: 2000}]})];
  let events = [{time: 1, message: 'Binding page 1\n'}], refused = false;
  const opened = await openCatalog('part', {
    own: options => {
      const operation = new Headers(options.headers).get('X-Amz-Target').split('.')[1];
      return operation === 'ListBuilds' ? refused ? [500, {message: 'No builds now.'}] : {ids: builds.map(it => it.id)} : operation === 'BatchGetBuilds' ? {builds} : ownPage(options);
    },
    list: path => path.includes('/log-events?') ? {Service: 'log-events', Region: 'us-east-1', Items: events, Truncated: events.length > 1} : answerOf(path, [{name: 'bind', arn: 'arn:bind'}]),
  });
  const table = label => opened.find('table', props => [props.ariaLabels?.tableLabel, props.ariaLabels?.selectionGroupLabel].some(it => it?.includes(label)));
  const cells = (label, id) => table(label).props.items.map(item => opened.text(table(label).props.columnDefinitions.find(it => it.id === id).cell(item)).trim());
  const log = () => opened.text(opened.find('pre')?.props.children);
  const later = async () => { opened.requests.length = 0; t.mock.timers.tick(5000); await opened.settle(); };
  const logReads = () => calls(opened).filter(it => it.includes('/log-events?'));
  await select(opened, 'codebuild');
  pickerIsFirst(opened);
  assert.deepEqual(cells('Builds in the simulator', 'project'), ['bind #2', 'bind #1']);
  assert.deepEqual(cells('Phases', 'status'), ['IN_PROGRESS']);
  assert.equal(log(), 'Binding page 1');
  assert.deepEqual(logReads(), [lists + 'log-events?region=us-east-1&group=%2Fbuilds%2Fbind&stream=run-2']);
  // The build goes on, and then ends.
  events = [...events, {time: 2, message: 'Binding page 2\n'}];
  await later();
  assert.equal(log(), 'Binding page 1\nBinding page 2');
  assert.ok(section(opened, 'Build log').props.description.includes('last 2 lines'));
  builds = [build(1), build(2, {buildStatus: 'FAILED', phases: [{phaseType: 'BUILD', phaseStatus: 'FAILED', startTime: 2000, endTime: 2065, contexts: [{statusCode: 'COMMAND_EXECUTION_ERROR', message: 'exit status 3'}]}]})];
  await later();
  assert.deepEqual([cells('Phases', 'status'), cells('Phases', 'time'), cells('Phases', 'reason')], [['FAILED'], ['1:05'], ['exit status 3']]);
  // The log of a build that ended does not change, but another build can start.
  await later();
  assert.deepEqual([logReads(), calls(opened).includes('CodeBuild_20161006.ListBuilds')], [[], true]);
  table('Builds in the simulator').props.onSelectionChange({detail: {selectedItems: [builds[0]]}});
  await opened.settle();
  assert.ok(logReads()[0].endsWith('stream=run-1'));
  // A failure is shown, and the rows stay.
  refused = true;
  await later();
  assert.ok(opened.nodes().some(it => it.type === 'alert' && opened.text(it.props.children).includes('No builds now.')));
  assert.equal(cells('Builds in the simulator', 'project').length, 2);
  refused = false;
  await later();
  assert.equal(opened.nodes().some(it => it.type === 'alert'), false);
  await select(opened, 'stepfunctions');
  await later();
  assert.deepEqual(calls(opened), []);
});

test('a list is read again while one of its resources changes', async t => {
  t.mock.timers.enable({apis: ['setTimeout']});
  const row = status => path => answerOf(path, [{name: 'desk', status}]);
  const answers = [row('CREATING'), () => [503, {error: 'Another request is using these resources.'}], row('CREATING'), row('ACTIVE')];
  const opened = await mountConsole({capabilities: {services, ...delegated}, hash: '#/dynamodb', answer: path => answers.shift()(path)});
  for (const left of [3, 2, 1, 0, 0]) {
    assert.deepEqual([names(opened), answers.length, ownTable(opened).props.loading], [['desk'], left, false]);
    t.mock.timers.tick(5000);
    await opened.settle();
  }
});

// The operator watches a deployment as in CloudFormation.
test('a stack shows its events while it is deployed, and its resources and outputs', async t => {
  t.mock.timers.enable({apis: ['setTimeout']});
  const id = name => 'arn:aws:cloudformation:us-east-1:000000000000:stack/' + name + '/1';
  const event = (logical, status, reason = '') => ({id: logical + status, logical, physical: 'p-' + logical, type: 'AWS::Desk::' + logical, status, reason, time: '2030-04-05T06:00:07Z'});
  let stacks = [], rows = {'stack-events': [], 'stack-resources': [], 'stack-outputs': []}, partial = false, refused = null;
  const opened = await mountConsole({capabilities: {services, ...delegated}, hash: '#/cfn', answer: path => {
    const list = path.slice(lists.length).split('?')[0];
    return !rows[list] ? answerOf(path, stacks) : refused ?? {...answerOf(path, rows[list], list === 'stack-events' && rows[list].length > 2), Partial: partial};
  }});
  const later = async () => { opened.requests.length = 0; t.mock.timers.tick(5000); await opened.settle(); };
  const read = list => paths(opened).filter(path => path.startsWith(lists + list + '?'));
  const table = label => opened.find('table', props => props.ariaLabels?.tableLabel === label);
  const cells = (label, ...ids) => table(label).props.items.map(item => ids.map(id => opened.text(table(label).props.columnDefinitions.find(it => it.id === id).cell(item)).trim()).join(' | '));
  // The list shows a stack as soon as a deployment creates it.
  assert.deepEqual(names(opened), []);
  stacks = [{name: 'desk', id: id('desk'), status: 'CREATE_IN_PROGRESS'}, {name: 'shelf', id: id('shelf'), status: 'CREATE_COMPLETE'}];
  await later();
  rows['stack-events'] = [event('Pool', 'CREATE_IN_PROGRESS', 'Resource creation Initiated')];
  ownTable(opened).props.columnDefinitions[0].cell(ownTable(opened).props.items[0]).props.onClick();
  await opened.settle();
  assert.equal(!!ownTable(opened), false);
  assert.deepEqual(cells('Events', 'logical', 'status', 'reason'), ['Pool | CREATE_IN_PROGRESS | Resource creation Initiated']);
  assert.deepEqual(read('stack-events').slice(-1), [lists + 'stack-events?' + new URLSearchParams({region: 'us-east-1', stack: id('desk')})]);
  // New events arrive without a click, and the last ones after the end.
  rows['stack-events'] = [event('Pool', 'CREATE_FAILED', 'no room'), ...rows['stack-events']];
  await later();
  assert.deepEqual(cells('Events', 'status', 'reason')[0], 'CREATE_FAILED | no room');
  refused = [502, {error: 'The AWS Emulator refused DescribeStackEvents.'}];
  await later();
  assert.ok(opened.nodes().some(it => it.type === 'alert' && opened.text(it).includes('refused DescribeStackEvents')));
  assert.equal(cells('Events', 'status').length, 2);
  refused = null;
  // A rollback is a failure that goes on.
  stacks = [{...stacks[0], status: 'ROLLBACK_IN_PROGRESS'}, stacks[1]];
  await later();
  await later();
  assert.equal(read('stack-events').length, 1);
  stacks = [{...stacks[0], status: 'ROLLBACK_COMPLETE'}, stacks[1]];
  rows['stack-events'] = [event('desk', 'ROLLBACK_COMPLETE'), ...rows['stack-events']];
  await later();
  await later();
  assert.equal(opened.nodes().some(it => it.type === 'alert'), false);
  assert.equal(cells('Events', 'logical')[0], 'desk');
  assert.equal(table('Events').props.header.props.counter, '(3+)');
  await later();
  assert.deepEqual([read('stack-events').length, read('cloudformation').length], [0, 1]);
  table('Events').props.filter.props.onChange({detail: {filteringText: 'NO ROOM'}});
  assert.deepEqual(cells('Events', 'status'), ['CREATE_FAILED']);
  // A part of the stack that the simulator makes can follow later.
  partial = true;
  rows['stack-resources'] = [event('Pool', 'CREATE_COMPLETE')];
  await tab(opened, 'stack-resources');
  assert.deepEqual(cells('Resources', 'logical', 'physical', 'type'), ['Pool | p-Pool | AWS::Desk::Pool']);
  partial = false;
  await later();
  assert.equal(read('stack-resources').length, 1);
  await later();
  assert.equal(read('stack-resources').length, 0);
  rows['stack-outputs'] = [{key: 'Site', value: 'https://desk.example.com', description: '', export: ''}];
  await tab(opened, 'stack-outputs');
  assert.deepEqual(cells('Outputs', 'key', 'value', 'export'), ['Site | https://desk.example.com | —']);
  // CloudFormation lists no deleted stack, but its events remain.
  stacks = [stacks[1]];
  await later();
  assert.ok(opened.nodes().some(it => it.type === 'status-indicator' && opened.text(it.props.children) === 'DELETE_COMPLETE'));
  await press(opened, 'All stacks');
  assert.deepEqual(names(opened), ['shelf']);
});

// The place of the picker: the type and key of the Select and of every element
// above it. React mounts it anew when one of them changes.
const pickerPlace = opened => {
  const step = it => it.type + '#' + (it.key ?? '');
  const walk = (from, path) => {
    if (Array.isArray(from)) return from.reduce((hit, child, index) => hit ?? walk(child, [...path, index]), null);
    if (!from?.props) return null;
    if (from.type === 'select' && from.props.options?.some(it => it.value === 'glue')) return [...path, step(from)].join('/');
    return Object.entries(from.props).reduce((hit, [name, value]) => hit ?? walk(value, [...path, step(from), name]), null);
  };
  return walk(opened.find('CatalogViewBody'), []);
};
// The panels start when the descriptor names the protocol and every operation.
const panels = {
  'application-autoscaling': ['ApplicationAutoScaling', described('application-autoscaling', 'application-autoscaling', '1.1', 'AnyScaleFrontendService', 'application-autoscaling', [], scalingOperations)],
  'timestream-query': [null, described('timestream-query', 'timestream-query', '1.0', 'Timestream_20181101', 'timestream', [])],
  'service-quotas': ['ServiceQuotas', described('service-quotas', 'service-quotas', '1.1', 'ServiceQuotasV20190624', 'servicequotas', [], quotaOperations)],
  cloudcontrol: ['CloudControl', described('cloudcontrol', 'cloudcontrol', '1.0', 'CloudApiService', 'cloudcontrolapi', [], ['CreateResource', 'GetResource', 'ListResources', 'UpdateResource', 'DeleteResource', 'GetResourceRequestStatus', 'ListResourceRequests', 'CancelResourceRequest'])],
  organizations: ['Organizations', described('organizations', 'organizations', '1.1', 'AWSOrganizationsV20161128', 'organizations', [])],
};

test('the picker is not mounted anew when the selection moves to any view of the catalog and back', async () => {
  const opened = await openCatalog('part', {services: [...catalog, ...Object.values(panels).map(([, service]) => service)],
    own: options => new Headers(options.headers).get('X-Amz-Target')?.match(/^(AWSGlue|AWSStepFunctions|CodeBuild)/) ? ownPage(options) : {}});
  const place = pickerPlace(opened);
  assert.ok(place);
  // glue is a view of the simulator, stepfunctions a delegated one.
  for (const from of ['glue', 'stepfunctions']) for (const [model, [panel]] of Object.entries(panels)) {
    await select(opened, from);
    assert.equal(pickerPlace(opened), place, from);
    await select(opened, model);
    assert.equal(pickerPlace(opened), place, from + ' to ' + model);
    if (panel) assert.ok(opened.find(panel), panel);
    await select(opened, from);
    assert.equal(pickerPlace(opened), place, model + ' to ' + from);
  }
});

// Eleven rows fill one page of the native list and start a second one.
const eleven = row => Array.from({length: 11}, (_, index) => row(String(index).padStart(2, '0'))).join('');
const s3Answer = path => {
  if (path === '/') return '<ListAllMyBucketsResult><Buckets>' + eleven(n => '<Bucket><Name>shelf-' + n + '</Name><BucketRegion>us-east-1</BucketRegion></Bucket>') + '</Buckets></ListAllMyBucketsResult>';
  if (path.includes('?versions')) return '<ListVersionsResult>' + eleven(n => '<Version><Key>old-' + n + '</Key><VersionId>v1</VersionId></Version>') + '</ListVersionsResult>';
  return '<ListBucketResult>' + eleven(n => '<Contents><Key>key-' + n + '</Key></Contents>') + '</ListBucketResult>';
};
const nativeState = opened => {
  const {items, header, pagination} = nativeTable(opened).props;
  return [items[0]?.name, header.props.counter, pagination.props.currentPageIndex];
};
const emptied = [undefined, undefined, 1];
const openRow = async (opened, name) => {
  nativeTable(opened).props.columnDefinitions.find(it => it.id === 'name').cell({name}).props.onFollow({preventDefault() {}});
  await opened.settle();
};
const versions = async (opened, checked) => {
  opened.find('toggle').props.onChange({detail: {checked}});
  await opened.settle();
};
const secondPage = async opened => {
  nativeTable(opened).props.pagination.props.onChange({detail: {currentPageIndex: 2}});
  await opened.settle();
};
const bucketTabs = opened => opened.find('tabs', props => props.tabs.some(it => it.id === 'properties'));

test('another identity starts without the bucket, tab, versions and filter of the earlier one', async () => {
  const opened = await mountConsole({capabilities: {services, identitySelection: true, ...delegated}, hash: '#/s3',
    answer: path => path.startsWith(lists) ? answerOf(path, [{name: 'delegated'}]) : s3Answer(path)});
  const crumbs = () => opened.find('breadcrumb-group').props.items.map(it => it.text);
  const top = crumbs();
  for (const next of [operator, 'other']) {
    await become(opened, 'reader');
    await openRow(opened, 'shelf-00');
    assert.deepEqual(crumbs(), [...top, 'shelf-00']);
    await versions(opened, true);
    assert.deepEqual(nativeState(opened), ['old-00', '(11)', 1]);
    opened.find('text-filter').props.onChange({detail: {filteringText: 'old'}});
    bucketTabs(opened).props.onChange({detail: {activeTabId: 'properties'}});
    await opened.settle();
    opened.requests.length = 0;
    await become(opened, next);
    assert.deepEqual(crumbs(), top, next);
    assert.deepEqual(paths(opened).filter(path => path.startsWith('/shelf-00')), [], next);
    if (next === operator) {
      assert.deepEqual(names(opened), ['delegated']);
      continue;
    }
    assert.deepEqual(nativeState(opened), ['shelf-00', '(11)', 1]);
    assert.equal(nativeTable(opened).props.filter.props.children.flat().find(it => it?.type === 'text-filter').props.filteringText, '');
    await openRow(opened, 'shelf-00');
    assert.equal(bucketTabs(opened).props.activeTabId, 'objects');
    assert.equal(opened.find('toggle').props.checked, false);
  }
});

const parameterAnswer = () => ({Parameters: Array.from({length: 11}, (_, index) => ({Name: 'note-' + index, Type: 'String', Version: 1, LastModifiedDate: 0}))});
const openNative = async hash => {
  const gate = {};
  const opened = await mountConsole({capabilities: {services: {s3: {console: true}, ssm: {console: true}}, identitySelection: true}, hash,
    answer: async (path, options) => {
      if (gate.held) await gate.held.answer;
      return new Headers(options.headers).has('X-Amz-Target') ? parameterAnswer() : s3Answer(path);
    }});
  // Holds the reads that the change starts, and returns their release. open
  // answers them without rendering first.
  const hold = async change => {
    const slow = gate.held = held();
    await change();
    await opened.settle();
    gate.held = undefined;
    return Object.assign(async () => { slow.open(); await opened.settle(); }, {open: slow.open});
  };
  return {opened, hold};
};

for (const [name, hash, prepare, change] of [
  ['identity', '#/parameters', null, opened => become(opened, 'reader')],
  ['Region', '#/parameters', null, opened => chooseUtility(opened, 'Region', 'us-west-2')],
  ['service address', '#/parameters', null, opened => { opened.location.hash = '#/s3'; }],
  ['service from the menu', '#/s3', null, async opened => {
    await press(opened, 'Services');
    menuEntry(opened, 'Systems Manager').props.onClick({preventDefault() {}});
  }],
  ['bucket', '#/s3', null, opened => openRow(opened, 'shelf-00')],
  ['version view', '#/s3', opened => openRow(opened, 'shelf-00'), opened => versions(opened, true)],
]) test('another ' + name + ' shows no row, count or page of the earlier native list while it loads', async () => {
  const {opened, hold} = await openNative(hash);
  await prepare?.(opened);
  await secondPage(opened);
  assert.equal(nativeState(opened)[2], 2);
  const release = await hold(() => change(opened));
  assert.deepEqual(nativeState(opened), emptied);
  await release();
  assert.equal(nativeState(opened)[1], '(11)');
});

test('an earlier answer that arrives before the next read of the native list starts is dropped', async () => {
  const {opened, hold} = await openNative('#/parameters');
  const releaseEarlier = await hold(() => { button(opened, 'Refresh resources').props.onClick(); });
  const region = opened.find('top-navigation').props.utilities.find(it => it.title === 'Region');
  const release = await hold(async () => {
    region.onItemClick({detail: {id: 'us-west-2'}});
    // The answer ends here, while the change has not rendered yet.
    releaseEarlier.open();
    for (let turn = 0; turn < 12; turn++) await new Promise(resolve => setImmediate(resolve));
  });
  assert.deepEqual(nativeState(opened), emptied);
  await release();
});

test('a refresh of the native list keeps the rows, the count and the page while it loads', async () => {
  const {opened, hold} = await openNative('#/s3');
  await secondPage(opened);
  const before = nativeState(opened);
  // The button returns the read, which ends only when it is released.
  const release = await hold(() => { button(opened, 'Refresh resources').props.onClick(); });
  assert.deepEqual(nativeState(opened), before);
  await release();
});

test('another Region in the bucket form drops the buckets, and the same Region keeps them', async () => {
  const {opened, hold} = await openNative('#/s3');
  const region = async value => {
    opened.find('select', props => props.options?.some(it => it.value === 'us-west-2')).props.onChange({detail: {selectedOption: {value}}});
    await opened.settle();
  };
  const search = () => nativeTable(opened).props.filter.props.children.flat().find(it => it?.type === 'text-filter').props;
  search().onChange({detail: {filteringText: 'shelf-0'}});
  await opened.settle();
  await press(opened, 'Create bucket');
  await region('us-east-1');
  await press(opened, 'Cancel');
  assert.deepEqual(nativeState(opened), ['shelf-00', '(11)', 1]);
  assert.equal(search().filteringText, 'shelf-0');
  await press(opened, 'Create bucket');
  const release = await hold(() => region('us-west-2'));
  await press(opened, 'Cancel');
  assert.deepEqual(nativeState(opened), emptied);
  assert.equal(search().filteringText, '');
  await release();
});

test('another identity or Region starts with an empty stack lookup and asks for no stack of the earlier one', async () => {
  const opened = await mountConsole({capabilities: {services: {cloudformation: {console: true}}, identitySelection: true}, hash: '#/stacks', answer: () => ''});
  const field = () => opened.find('form-field', props => props.label === 'Stack name or ID').props.children[0];
  const type = async value => {
    field().props.onChange({detail: {value}});
    await opened.settle();
  };
  const sent = () => opened.requests.map(it => String(it.options.body)).filter(body => body.includes('StackName=desk'));
  await type('desk');
  opened.find('form').props.onSubmit({preventDefault() {}});
  await opened.settle();
  assert.ok(opened.find('CloudFormationDetails'));
  assert.equal(sent().length, 1);
  opened.requests.length = 0;
  await become(opened, 'other');
  assert.equal(field().props.value, '');
  assert.equal(!!opened.find('CloudFormationDetails'), false);
  assert.deepEqual(sent(), []);
  await type('desk');
  await chooseUtility(opened, 'Region', 'us-west-2');
  assert.equal(field().props.value, '');
});

// What the page of the simulator offers for a service that is not delegated.
const tabLabels = opened => opened.find('tabs')?.props.tabs.map(it => it.label);
const inputs = (opened, operation) => opened.requests
  .filter(it => new Headers(it.options.headers).get('X-Amz-Target')?.endsWith('.' + operation)).map(it => String(it.options.body)).sort();
const rowsOf = (opened, member) => nativeTable(opened).props.items.map(item => item[member]);
const nativeViews = async opened => {
  opened.requests.length = 0;
  await select(opened, 'stepfunctions');
  assert.deepEqual(tabLabels(opened), ['State machines', 'Activities']);
  assert.deepEqual(rowsOf(opened, 'name'), ['own-machine']);
  await tab(opened, 'activity');
  assert.deepEqual(rowsOf(opened, 'name'), ['own-activity']);
  assert.deepEqual(calls(opened), ['AWSStepFunctions.ListStateMachines', 'AWSStepFunctions.ListActivities']);
  opened.requests.length = 0;
  await select(opened, 'codebuild');
  assert.deepEqual(tabLabels(opened), ['Projects', 'Report groups']);
  assert.equal(!!section(opened, 'Builds'), true);
  assert.deepEqual(rowsOf(opened, 'name'), ['own']);
  // The table reads the first page. The builds read both pages.
  assert.deepEqual(inputs(opened, 'ListProjects'), ['{"nextToken":"more"}', '{}', '{}']);
  await tab(opened, 'reportGroup');
  assert.deepEqual(rowsOf(opened, 'arn'), ['arn:own']);
  const builds = opened.find('form-field', props => props.label === 'Build project').props.children[0];
  assert.ok(!builds.props.disabled, 'the project choice is disabled');
  assert.deepEqual(builds.props.options.map(it => it.value), ['own', 'own-2']);
  builds.props.onChange({detail: {selectedOption: builds.props.options[1]}});
  await opened.settle();
  assert.deepEqual(inputs(opened, 'ListBuildsForProject').map(body => JSON.parse(body).projectName), ['own-2']);
  assert.equal(inputs(opened, 'ListReportGroups').length, 1);
  assert.deepEqual(calls(opened).filter(it => it.startsWith(lists)), []);
  assert.equal(!!ownTable(opened), false);
};
const buildsPage = options => new Headers(options.headers).get('X-Amz-Target').endsWith('.ListBuildsForProject') ? {ids: []} : ownPage(options);
const openNativeCatalog = emulatorResources => mountConsole({
  capabilities: {services: {catalog: {descriptors: '/descriptors', services: []}}, identitySelection: true, ...emulatorResources}, hash: '#/catalog',
  answer: (path, options) => path === '/descriptors' ? {services: catalog} : path.startsWith(lists) ? answerOf(path, [{name: 'bind', arn: 'arn:bind'}]) : buildsPage(options),
});

test('without delegation the catalog shows every native tab of Step Functions and CodeBuild', async () => {
  await nativeViews(await openNativeCatalog({}));
});

test('an exercise identity under a delegated operator gets the native tabs, and the operator the lists again', async () => {
  const opened = await openNativeCatalog({emulatorResources: {states: 'all', codebuild: 'all'}});
  await become(opened, 'reader');
  await nativeViews(opened);
  await become(opened, operator);
  for (const [model, service] of [['stepfunctions', 'states'], ['codebuild', 'codebuild']]) {
    opened.requests.length = 0;
    await select(opened, model);
    assert.deepEqual(calls(opened), [lists + service + '?region=us-east-1']);
    assert.equal(!!opened.find('tabs'), false);
    assert.equal(!!section(opened, 'Builds'), false);
  }
});

// Each list has a first and a second page with rows of their own, and follows
// only the token member its descriptor names.
for (const [model, kind, operation, member, items, row] of [
  ['glue', 'database', 'GetDatabases', 'NextToken', 'DatabaseList', name => ({Name: name})],
  ['codebuild', 'reportGroup', 'ListReportGroups', 'nextToken', 'reportGroups', name => 'arn:' + name],
]) test('one click on the open next page of ' + operation + ' reads the following page once, and Back shows the first page', async () => {
  const opened = await openCatalog(undefined, {own: options => {
    if (!new Headers(options.headers).get('X-Amz-Target').endsWith('.' + operation)) return buildsPage(options);
    return JSON.parse(options.body)[member] === 'more' ? {[items]: [row('second')]} : {[items]: [row('first')], [member]: 'more'};
  }});
  if (model !== 'glue') {
    await select(opened, model);
    await tab(opened, kind);
  }
  const table = () => nativeTable(opened).props;
  const shown = () => [table().items, table().pagination.props.currentPageIndex, table().pagination.props.pagesCount, table().pagination.props.openEnd];
  const first = table().items;
  opened.requests.length = 0;
  // The component calls both handlers of one click on the same properties.
  const pagination = table().pagination.props;
  pagination.onChange({detail: {currentPageIndex: 2}});
  pagination.onNextPageClick?.({detail: {requestedPageAvailable: false, requestedPageIndex: 2}});
  await opened.settle();
  assert.equal(opened.requests.length, 1);
  assert.equal(JSON.parse(opened.requests[0].options.body)[member], 'more');
  const second = table().items;
  assert.notDeepEqual(second, first);
  assert.deepEqual(shown(), [second, 2, 2, false]);
  table().pagination.props.onChange({detail: {currentPageIndex: 1}});
  await opened.settle();
  assert.deepEqual([table().items, table().pagination.props.currentPageIndex], [first, 1]);
});

// A service with a list under a parent, under a grandparent, and with a
// selector and a text that the list requires.
const under = (name, list, items, parent, required) => resource(name, list, {items, itemName: 'name', ...tokens,
  ...(parent ? {parent} : {}), members: [...required, ...tokens.members]}, parent ? {parent} : {});
const required = (name, extra = {}) => ({name, type: 'string', required: true, ...extra});
const nested = described('nested', 'Nested', '1.1', 'Nested', 'nested', [
  under('org', 'ListOrgs', 'orgs', undefined, []),
  {...under('folder', 'ListFolders', 'folders', 'org', [required('org')]), parent: 'org'},
  {...under('item', 'ListItems', 'items', 'folder', [required('org'), required('folder'), required('mode', {enum: ['a', 'b']}), required('owner')]), parent: 'folder'},
]);

test('another grandparent, parent, choice or submitted text shows no count and no next page until it loads', async () => {
  let gate;
  const rows = () => ({orgs: [{name: 'o1'}, {name: 'o2'}], folders: [{name: 'f1'}, {name: 'f2'}], items: [{name: 'row'}], nextToken: 'more'});
  const opened = await openCatalog(undefined, {services: [nested], own: () => gate ? gate.answer.then(rows) : rows()});
  await tab(opened, 'item');
  const table = () => nativeTable(opened).props;
  const counter = () => table().header.props.counter;
  const choose = (label, value) => opened.find('form-field', props => props.label === label).props.children[0].props.onChange({detail: {selectedOption: {value}, value}});
  const submit = owner => async () => {
    choose('Owner', owner);
    await opened.settle();
    button(opened, 'List').props.onClick();
  };
  await submit('me')();
  await opened.settle();
  assert.equal(counter(), '(1+)');
  for (const change of [() => choose('Org', 'o2'), () => choose('Folder', 'f2'), () => choose('Mode', 'b'), submit('you')]) {
    const slow = gate = held();
    await change();
    await opened.settle();
    gate = undefined;
    assert.deepEqual([table().items, counter(), table().pagination.props.openEnd], [[], undefined, false]);
    slow.open();
    await opened.settle();
    assert.equal(counter(), '(1+)');
  }
  const slow = gate = held();
  button(opened, 'Refresh').props.onClick();
  await opened.settle();
  assert.equal(counter(), '(1+)');
  slow.open();
  await opened.settle();
});

test('a new selection shows no count and no next page of the earlier one', async () => {
  let gate;
  const opened = await openCatalog('part', {own: options => gate ? gate.answer.then(() => ownPage(options)) : ownPage(options)});
  const table = () => nativeTable(opened).props;
  const counter = () => table().header.props.counter;
  const hold = async change => {
    const slow = gate = held();
    await change();
    gate = undefined;
    return async () => { slow.open(); await opened.settle(); };
  };
  const unknown = () => {
    assert.deepEqual([table().items, counter(), table().pagination.props.openEnd], [[], undefined, false]);
  };
  assert.equal(counter(), '(1+)');
  // Through a delegated view, which reads nothing of the simulator.
  await select(opened, 'stepfunctions');
  let release = await hold(() => select(opened, 'codebuild'));
  unknown();
  await release();
  assert.equal(counter(), '(1+)');
  // From one service of the simulator to another, and from one kind to another.
  for (const change of [() => select(opened, 'glue'), () => select(opened, 'codebuild'), () => tab(opened, 'reportGroup')]) {
    release = await hold(change);
    unknown();
    await release();
    assert.equal(counter(), '(1+)');
  }
  // The next page of the same selection keeps the count.
  release = await hold(async () => {
    table().pagination.props.onChange({detail: {currentPageIndex: 2}});
    await opened.settle();
  });
  assert.equal(counter(), '(1+)');
  await release();
});

// The list of items under a folder under an org, listed by its owner.
const openItems = async own => {
  const opened = await openCatalog(undefined, {services: [nested, ...Object.values(panels).map(([, service]) => service)],
    own: options => new Headers(options.headers).get('X-Amz-Target').startsWith('Nested.') ? own(options) : {}});
  await tab(opened, 'item');
  return opened;
};
const chooseIn = (opened, label, value) => opened.find('form-field', props => props.label === label).props.children[0]
  .props.onChange({detail: {selectedOption: {value}, value}});
const listItems = async opened => {
  chooseIn(opened, 'Owner', 'me');
  await opened.settle();
  button(opened, 'List').props.onClick();
  await opened.settle();
};
const nestedCalls = opened => opened.requests.map(it => new Headers(it.options.headers).get('X-Amz-Target'))
  .filter(it => it?.startsWith('Nested.')).map(it => it.slice('Nested.'.length));
const known = opened => {
  const {items, header, pagination} = nativeTable(opened).props;
  return [items.length, header.props.counter, pagination.props.currentPageIndex, pagination.props.openEnd];
};
const nestedRows = {ListOrgs: ['orgs', ['o1', 'o2']], ListFolders: ['folders', ['f1', 'f2']], ListItems: ['items', ['row']]};
const nestedPage = (options, gone = []) => {
  const operation = new Headers(options.headers).get('X-Amz-Target').slice('Nested.'.length);
  const [member, names] = nestedRows[operation];
  return {[member]: names.filter(name => !gone.includes(name)).map(name => ({name})), nextToken: 'more'};
};

for (const [what, gone, heldRead] of [['parent', 'f1', 'ListItems'], ['grandparent', 'o1', 'ListFolders']]) {
  for (const action of ['Next', 'Refresh']) {
    test('a ' + what + ' that disappears at ' + action + ' on page 2 leaves no row, count or token of it', async () => {
      let removed, gate;
      const opened = await openItems(options => {
        const page = nestedPage(options, removed);
        return gate && new Headers(options.headers).get('X-Amz-Target').endsWith('.' + heldRead) ? gate.answer.then(() => page) : page;
      });
      await listItems(opened);
      const next = index => nativeTable(opened).props.pagination.props.onChange({detail: {currentPageIndex: index}});
      next(2);
      await opened.settle();
      assert.deepEqual(known(opened), [1, '(1+)', 2, true]);
      removed = [gone];
      const slow = gate = held();
      opened.requests.length = 0;
      if (action === 'Next') next(3);
      else button(opened, 'Refresh').props.onClick();
      await opened.settle();
      assert.equal(nestedCalls(opened).at(-1), heldRead);
      assert.deepEqual(known(opened), [0, undefined, 1, false]);
      gate = undefined;
      slow.open();
      await opened.settle();
      const lists = opened.requests.filter(it => new Headers(it.options.headers).get('X-Amz-Target') === 'Nested.ListItems');
      assert.equal(lists.length, 1);
      assert.equal(JSON.parse(lists[0].options.body).nextToken, undefined);
      assert.deepEqual(known(opened), [1, '(1+)', 1, true]);
    });
  }
}

// The one view reads no list because it has no resource, the other because a
// panel of its own shows it.
for (const model of ['application-autoscaling', 'cloudcontrol']) {
  test('a read of parents that ends after the switch to ' + model + ' starts no further read', async () => {
    let gate;
    const opened = await openItems(options => gate ? gate.answer.then(() => nestedPage(options)) : nestedPage(options));
    const slow = gate = held();
    button(opened, 'Refresh').props.onClick();
    await opened.settle();
    gate = undefined;
    await select(opened, model);
    opened.requests.length = 0;
    slow.open();
    await opened.settle();
    assert.deepEqual(nestedCalls(opened), []);
  });
}

const nativeFilter = opened => nativeTable(opened).props.filter.props;
const catalogCount = async opened => {
  nativeFilter(opened).onChange({detail: {filteringText: 'row'}});
  await opened.settle();
  return [nativeTable(opened).props.header.props.counter, nativeFilter(opened).countText];
};
for (const [what, body, after] of [
  ['failed', [403, {message: 'denied'}], [undefined, '']],
  ['empty', {orgs: [], folders: [], items: []}, ['(0)', '0 matches']],
]) test('a ' + what + ' list of the catalog, first or at a refresh, shows ' + (what === 'empty' ? 'a count of zero' : 'no count'), async () => {
  let answer;
  const opened = await openItems(options => answer && new Headers(options.headers).get('X-Amz-Target').endsWith('.ListItems') ? answer : nestedPage(options));
  answer = body;
  await listItems(opened);
  assert.deepEqual(await catalogCount(opened), after);
  answer = undefined;
  button(opened, 'Refresh').props.onClick();
  await opened.settle();
  assert.deepEqual(await catalogCount(opened), ['(1+)', '1 match']);
  answer = body;
  button(opened, 'Refresh').props.onClick();
  await opened.settle();
  assert.deepEqual(await catalogCount(opened), after);
});

test('a list of the catalog that lacks a required value or a parent shows no count', async () => {
  const unfilled = await openItems(options => nestedPage(options));
  assert.deepEqual(await catalogCount(unfilled), [undefined, '']);
  const orphan = await openItems(options => nestedPage(options, ['f1', 'f2']));
  await listItems(orphan);
  assert.deepEqual(nestedCalls(orphan).filter(it => it === 'ListItems'), []);
  assert.deepEqual(await catalogCount(orphan), [undefined, '']);
});

const parameterState = opened => {
  const {header, filter} = nativeTable(opened).props;
  return [header.props.counter, filter.props.children.flat().find(it => it?.type === 'text-filter').props.countText];
};
for (const [what, body, after] of [
  ['failed', [403, {message: 'denied'}], [undefined, '']],
  ['empty', {Parameters: []}, ['(0)', '0 matches']],
]) test('a ' + what + ' native list, first or at a refresh, shows ' + (what === 'empty' ? 'a count of zero' : 'no count'), async () => {
  let answer = body;
  const opened = await mountConsole({capabilities: {services: {ssm: {console: true}}}, hash: '#/parameters', answer: () => answer ?? parameterAnswer()});
  const refresh = async () => {
    button(opened, 'Refresh resources').props.onClick();
    await opened.settle();
  };
  assert.deepEqual(parameterState(opened), after);
  answer = undefined;
  await refresh();
  assert.deepEqual(parameterState(opened), ['(11)', '11 matches']);
  answer = body;
  await refresh();
  assert.deepEqual(parameterState(opened), after);
});

test('the search of a delegated list counts no match before a list answers', async () => {
  const opened = await mountConsole({capabilities: {services, ...delegated}, hash: '#/lambda', answer: () => [502, {error: 'late'}]});
  assert.equal(ownTable(opened).props.filter.props.countText, '');
});

// A change of the identity asks for the capabilities again. The answer can
// arrive while the user already works as that identity.
const openAsReader = async (hash, answer) => {
  const gate = {};
  const opened = await mountConsole({capabilities: async () => {
    if (gate.held) await gate.held.answer;
    return {services: {s3: {console: true}, cloudformation: {console: true}}, identitySelection: true};
  }, hash, answer});
  const slow = gate.held = held();
  await become(opened, 'reader');
  return {opened, discover: async () => { slow.open(); await opened.settle(); }};
};

test('a later discovery answer does not read the native list again', async () => {
  const {opened, discover} = await openAsReader('#/s3', path => s3Answer(path));
  await discover();
  assert.deepEqual(paths(opened), ['/', '/']);
});

test('a later discovery answer keeps the stack history that the new identity opened', async () => {
  const {opened, discover} = await openAsReader('#/stacks', () => '');
  opened.find('form-field', props => props.label === 'Stack name or ID').props.children[0].props.onChange({detail: {value: 'desk'}});
  await opened.settle();
  opened.find('form').props.onSubmit({preventDefault() {}});
  await opened.settle();
  opened.requests.length = 0;
  await discover();
  assert.ok(opened.find('CloudFormationDetails'));
  assert.deepEqual(opened.requests.map(it => String(it.options.body)), []);
});

const menuEntry = (opened, label) => opened.find('button', props => props.role === 'menuitem' && props['aria-label'] === label);
const description = (opened, entry) => entry.props['aria-describedby'].split(' ')
  .map(id => opened.text(opened.nodes().find(it => it.props.id === id)).trim()).join(' ');

for (const [locale, words] of [
  ['en', {services: 'Services', functions: 'Functions in the AWS Emulator (read-only)', groups: 'Log groups in the AWS Emulator (read-only)', run: 'Explore metrics, alarms, and logs',
    plain: 'Run functions', current: 'Current', search: 'log groups'}],
  ['ja', {services: 'サービス', functions: 'AWS Emulator の関数（読み取り専用）', groups: 'AWS Emulator のロググループ（読み取り専用）', run: 'メトリクス、アラーム、ログを確認',
    plain: '関数を実行', current: '選択中', search: 'ロググループ'}],
]) {
  const both = {cloudwatch: {console: true, alarms: true, operations: ['DescribeAlarms', 'GetMetricStatistics']}, logs: {console: true}, lambda: {console: true}};
  const openMenu = async (menuServices, hash = '#/home') => {
    const opened = await mountConsole({capabilities: {services: menuServices, identitySelection: true, ...delegated}, hash, locale,
      answer: path => path.startsWith(lists) ? answerOf(path, []) : ''});
    await press(opened, words.services);
    return opened;
  };
  const searchFor = async (opened, query) => {
    opened.find('input', props => props.id === 'cloud-service-query').props.onChange({target: {value: query}});
    await opened.settle();
  };

  test('a menu entry keeps its name and is described by the page it opens (' + locale + ')', async () => {
    const opened = await openMenu(both, '#/lambda');
    assert.equal(description(opened, menuEntry(opened, 'Lambda')), words.functions + ' ' + words.current);
    // Without a search the CloudWatch entry opens the metrics of the simulator.
    assert.equal(description(opened, menuEntry(opened, 'CloudWatch')), words.run);
    await searchFor(opened, words.search);
    assert.equal(description(opened, menuEntry(opened, 'CloudWatch')), words.groups);
  });

  test('the menu of another cloud says which entry is the current one (' + locale + ')', async () => {
    const opened = await mountConsole({hash: '#/gcp-storage', locale, answer: () => '', capabilities: {services: {}, ...delegated,
      cloudStorage: {gcp: {project: 'reading', endpoint: 'http://127.0.0.1:4443'}}, gcpCatalog: {apis: [{title: 'Reading API', name: 'reading'}]}}});
    await press(opened, words.services);
    assert.equal(description(opened, menuEntry(opened, 'Cloud Storage')), words.current);
    assert.equal(menuEntry(opened, 'Service catalog').props['aria-describedby'], undefined);
  });

  test('a CloudWatch that only has logs is described by the delegated list (' + locale + ')', async () => {
    const opened = await openMenu({logs: {console: true}});
    assert.equal(description(opened, menuEntry(opened, 'CloudWatch')), words.groups);
  });

  test('an exercise identity reads the descriptions of the simulator (' + locale + ')', async () => {
    const opened = await mountConsole({capabilities: {services: both, identitySelection: true, ...delegated}, hash: '#/home', locale, answer: () => ''});
    opened.find('top-navigation').props.utilities.find(it => it.items?.some(item => item.id === 'identity')).onItemClick({detail: {id: 'identity'}});
    await opened.settle();
    opened.find('input', props => props.autoFocus).props.onChange({detail: {value: 'reader'}});
    opened.nodes();
    await press(opened, locale === 'en' ? 'Choose identity' : '演習IDを選択');
    await press(opened, words.services);
    assert.equal(description(opened, menuEntry(opened, 'Lambda')), words.plain);
    await searchFor(opened, words.search);
    assert.equal(description(opened, menuEntry(opened, 'CloudWatch')), words.run);
  });
}
