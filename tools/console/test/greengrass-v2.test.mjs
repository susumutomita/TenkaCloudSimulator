import assert from 'node:assert/strict';
import test from 'node:test';
import {collect, componentPath, deploymentBody, deploymentPath, fetchPage, greengrassOperations, headers, listPath, nextPage, parseBody, recipeBody, send, versionLoader}
  from '../src/greengrass-v2.mjs';

const reply = (status, body) => ({ok: status < 400, status, text: async () => body === undefined ? '' : JSON.stringify(body)});

test('requests are routed to the Greengrass signing name in the chosen Region', () => {
  assert.deepEqual(headers('ap-northeast-1'), {'Content-Type': 'application/json', 'X-Simulator-Service': 'greengrass', 'X-Simulator-Region': 'ap-northeast-1'});
  assert.ok(greengrassOperations.includes('ListComponentVersions'));
});

test('list paths carry the token and filters and the first page carries none', () => {
  assert.equal(listPath('/greengrass/v2/deployments', ''), '/greengrass/v2/deployments');
  assert.equal(listPath('/greengrass/v2/deployments', 'abc', {historyFilter: 'ALL'}), '/greengrass/v2/deployments?historyFilter=ALL&nextToken=abc');
});

test('Next twice stores each returned nextToken at the following page index', async () => {
  const calls = [];
  const pages = {'': {components: [{componentName: 'a'}], nextToken: 't1'}, t1: {components: [{componentName: 'b'}], nextToken: 't2'}, t2: {components: [{componentName: 'c'}]}};
  const request = async path => {
    calls.push(path);
    return reply(200, pages[new URL('http://x' + path).searchParams.get('nextToken') || '']);
  };
  let tokens = [''], index = 0;
  const seen = [];
  for (let step = 0; step < 3; step++) {
    const page = await fetchPage(request, 'us-east-1', '/greengrass/v2/components', 'components', tokens[index], {});
    seen.push(...page.items.map(item => item.componentName));
    tokens = nextPage(tokens, index, page.next);
    if (page.next) index++;
  }
  assert.deepEqual(seen, ['a', 'b', 'c']);
  assert.deepEqual(tokens, ['', 't1', 't2']);
  assert.deepEqual(calls, ['/greengrass/v2/components', '/greengrass/v2/components?nextToken=t1', '/greengrass/v2/components?nextToken=t2']);
  assert.deepEqual(nextPage(['', 't1', 't2'], 0, 'u1'), ['', 'u1']);
});

test('collect follows every nextToken of a native list', async () => {
  const pages = {'': {componentVersions: [{componentVersion: '2.0.0'}], nextToken: 'n'}, n: {componentVersions: [{componentVersion: '1.0.0'}]}};
  const request = async path => reply(200, pages[new URL('http://x' + path).searchParams.get('nextToken') || '']);
  const items = await collect(request, 'us-east-1', componentPath('arn:aws:greengrass:us-east-1:000000000000:components:a', '/versions'), 'componentVersions', {});
  assert.deepEqual(items.map(item => item.componentVersion), ['2.0.0', '1.0.0']);
});

test('a failed list reports the service message instead of an empty table', async () => {
  await assert.rejects(fetchPage(async () => reply(400, {message: 'The nextToken is not valid for this request.'}), 'us-east-1', '/greengrass/v2/components', 'components', 'x', {}), /nextToken is not valid/);
});

test('a delete answering 204 with an empty body succeeds', async () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(await send(async () => reply(204), 'us-east-1', componentPath('arn:x'), 'DELETE'), {});
  await assert.rejects(send(async () => reply(409, {message: 'The deployment d is active; cancel it before deleting it.'}), 'us-east-1', deploymentPath('d'), 'DELETE'), /cancel it before deleting/);
});

test('ARNs and IDs are escaped into the path', () => {
  assert.equal(componentPath('arn:aws:greengrass:us-east-1:000000000000:components:a.b:versions:1.0.0', '/metadata'),
    '/greengrass/v2/components/arn%3Aaws%3Agreengrass%3Aus-east-1%3A000000000000%3Acomponents%3Aa.b%3Aversions%3A1.0.0/metadata');
  assert.equal(deploymentPath('a/b', '/cancel'), '/greengrass/v2/deployments/a%2Fb/cancel');
});

test('the recipe is sent as base64 of its UTF-8 bytes', () => {
  const text = '{"ComponentDescription":"挨拶"}';
  assert.equal(Buffer.from(recipeBody(text).inlineRecipe, 'base64').toString('utf8'), text);
});

test('deployment components are read one name=version per line', () => {
  assert.deepEqual(deploymentBody({target: ' arn:aws:iot:us-east-1:000000000000:thing/core ', name: ' ', components: 'a.b = 1.0.0\n\nc=2.0.0'}),
    {targetArn: 'arn:aws:iot:us-east-1:000000000000:thing/core', components: {'a.b': {componentVersion: '1.0.0'}, c: {componentVersion: '2.0.0'}}});
  assert.equal(deploymentBody({target: 't', name: 'app', components: ''}).deploymentName, 'app');
  assert.throws(() => deploymentBody({target: 't', name: '', components: 'a.b'}), /name=version/);
  assert.throws(() => deploymentBody({target: 't', name: '', components: 'a=1.0.0\na=2.0.0'}), /listed twice/);
});

test('a version load for an earlier selection that resolves last is dropped and aborted', async () => {
  const pending = {};
  const signals = {};
  const request = (path, init) => new Promise(resolve => {
    const name = decodeURIComponent(path).match(/components:([^/:]+)/)[1];
    pending[name] = resolve;
    signals[name] = init.signal;
  });
  const published = [];
  const loader = versionLoader(request, 'us-east-1', (arn, items, error) => published.push([arn, items.map(i => i.componentVersion), error]));
  const first = loader.select('arn:aws:greengrass:us-east-1:000000000000:components:old');
  const second = loader.select('arn:aws:greengrass:us-east-1:000000000000:components:new');
  assert.equal(signals.old.aborted, true);
  pending.new(reply(200, {componentVersions: [{componentVersion: '2.0.0'}]}));
  await second;
  pending.old(reply(200, {componentVersions: [{componentVersion: '1.0.0'}]}));
  await first;
  assert.deepEqual(published, [
    ['arn:aws:greengrass:us-east-1:000000000000:components:old', [], null],
    ['arn:aws:greengrass:us-east-1:000000000000:components:new', [], null],
    ['arn:aws:greengrass:us-east-1:000000000000:components:new', ['2.0.0'], null]]);
  assert.equal(loader.selected(), 'arn:aws:greengrass:us-east-1:000000000000:components:new');
});

test('a failed version load of an earlier selection never shows its error under the new one', async () => {
  const pending = {};
  const request = path => new Promise(resolve => {pending[decodeURIComponent(path).match(/components:([^/:]+)/)[1]] = resolve;});
  const published = [];
  const loader = versionLoader(request, 'us-east-1', (arn, items, error) => published.push([arn, error]));
  const first = loader.select('arn:aws:greengrass:us-east-1:000000000000:components:old');
  const second = loader.select('arn:aws:greengrass:us-east-1:000000000000:components:new');
  pending.new(reply(404, {message: 'The component does not exist.'}));
  await second;
  pending.old(reply(500, {message: 'old failure'}));
  await first;
  assert.deepEqual(published.at(-1), ['arn:aws:greengrass:us-east-1:000000000000:components:new', 'The component does not exist.']);
  assert.ok(!published.some(entry => entry[1] === 'old failure'));
  await loader.select(null);
  assert.deepEqual(published.at(-1), [null, null]);
});
