import assert from 'node:assert/strict';
import {createRequire} from 'node:module';
import {fileURLToPath} from 'node:url';
import test from 'node:test';
import {build} from 'esbuild';
import {serviceAvailable} from '../src/console-navigation.mjs';
import {EMULATOR_COLUMNS, compareResources, emulatorList, readEmulatorResources, resourceText, statusKind} from '../src/emulator-resources.mjs';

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
    const view = emulatorList(delegated, operator, page, '');
    assert.equal(view.service, service);
    assert.equal(view.partial, false);
    for (const column of view.columns) assert.equal(EMULATOR_COLUMNS[column].length, 2);
  }
  assert.equal(emulatorList(delegated, operator, 'catalog', 'stepfunctions').service, 'states');
  assert.equal(emulatorList(delegated, operator, 'catalog', 'codebuild').partial, true);
});

test('every other page and session keeps the view of the simulator', () => {
  for (const [capabilities, principal, page, model] of [
    [null, operator, 'lambda', ''],
    [{}, operator, 'lambda', ''],
    [{emulatorResources: {s3: 'all'}}, operator, 'lambda', ''],
    [{emulatorResources: {lambda: true}}, operator, 'lambda', ''],
    [delegated, 'reader', 'lambda', ''],
    [{...delegated, consoleScope: {region: 'us-east-1'}}, operator, 'lambda', ''],
    [delegated, operator, 'kms', ''],
    [delegated, operator, 'catalog', ''],
    [delegated, operator, 'catalog', 'glue'],
    [delegated, operator, 'codebuild', ''],
  ]) assert.equal(emulatorList(capabilities, principal, page, model), null);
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
  for (const change of [{Service: 's3'}, {Region: 'us-east-1'}, {Items: null}, {Items: [{}]}, {Truncated: undefined}]) {
    await assert.rejects(read({...good, ...change}), /Invalid list/);
  }
  await assert.rejects(read(null), /Invalid list/);
});

test('values read as an operator expects them', () => {
  assert.equal(resourceText('retention', 0, 'en-US'), 'Never expire');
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
    ['UPDATE_IN_PROGRESS', 'in-progress'], ['UPDATE_COMPLETE_CLEANUP_IN_PROGRESS', 'in-progress'], ['CREATING', 'in-progress'], ['UPDATING', 'in-progress'], ['DELETING', 'in-progress'], ['ARCHIVED', 'info']]) {
    assert.equal(statusKind(status), kind, status);
  }
  assert.ok(compareResources('items', {items: 10}, {items: 9}) > 0);
  assert.ok(compareResources('memory', {memory: 128}, {memory: 1024}) < 0);
  assert.ok(compareResources('name', {name: 'b'}, {name: 'a'}) > 0);
});

test('a list that appears above a page does not replace the page', () => {
  const page = createElement('main'), list = createElement('table');
  const without = module.exports.aboveNative(null, page), beside = module.exports.aboveNative(list, page);
  assert.equal(without.type, beside.type);
  assert.deepEqual([without, beside].map(frame => frame.props.children.indexOf(page)), [1, 1]);
  assert.equal(renderToStaticMarkup(beside).endsWith('</table></div><main></main>'), true);
});

const render = (view, label) => renderToStaticMarkup(createElement(module.exports.default, {
  view, label, region: 'us-east-1', request: () => assert.fail('no request while rendering'),
}));

test('the page names its owner and offers no change', () => {
  const page = render(emulatorList(delegated, operator, 'lambda', ''), 'Lambda');
  assert.match(page, /Lambda · Functions/);
  assert.match(page, /The AWS Emulator owns this service/);
  assert.match(page, /Loading resources/);
  assert.doesNotMatch(page, /Create|Delete|has no resources|page below/);
  const part = render(emulatorList(delegated, operator, 'catalog', 'codebuild'), 'CodeBuild');
  assert.match(part, /CodeBuild · Build projects/);
  assert.match(part, /The page below belongs to the simulator and does not show them/);
  assert.doesNotMatch(part, /owns this service/);
});
