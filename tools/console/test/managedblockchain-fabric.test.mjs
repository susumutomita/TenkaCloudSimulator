import assert from 'node:assert/strict';
import test from 'node:test';
import {editions, fabricOperations, fetchPage, headers, instanceTypes, listPath, networkBody, nextPage, nodeBody, parseBody, send}
  from '../src/managedblockchain-fabric.mjs';

const reply = (status, body) => ({ok: status < 400, status, text: async () => body === undefined ? '' : JSON.stringify(body)});

test('an empty response body parses to an empty object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"a":1}'), {a: 1});
});

test('list paths carry the token and filters and the first page carries none', () => {
  assert.equal(listPath('/networks', ''), '/networks');
  assert.equal(listPath('/networks', 'abc'), '/networks?nextToken=abc');
  assert.equal(listPath('/networks/n-1/nodes', 'abc', {memberId: 'm-1'}), '/networks/n-1/nodes?memberId=m-1&nextToken=abc');
});

test('Next twice stores each returned token at the following page index', async () => {
  const calls = [];
  const pages = {'': {Networks: [{Id: 'n-1'}], NextToken: 't1'}, t1: {Networks: [{Id: 'n-2'}], NextToken: 't2'}, t2: {Networks: [{Id: 'n-3'}]}};
  const request = async (path, init) => {
    calls.push([path, init.headers['X-Simulator-Service'], init.headers['X-Simulator-Region']]);
    const token = new URL('http://x' + path).searchParams.get('nextToken') || '';
    return reply(200, pages[token]);
  };
  let tokens = [''], index = 0, seen = [];
  for (let step = 0; step < 3; step++) {
    const page = await fetchPage(request, 'us-east-1', '/networks', 'Networks', tokens[index], {});
    seen.push(...page.items.map(item => item.Id));
    tokens = nextPage(tokens, index, page.next);
    if (page.next) index++;
  }
  assert.deepEqual(seen, ['n-1', 'n-2', 'n-3']);
  assert.deepEqual(tokens, ['', 't1', 't2']);
  assert.deepEqual(calls.map(call => call[0]), ['/networks', '/networks?nextToken=t1', '/networks?nextToken=t2']);
  assert.ok(calls.every(call => call[1] === 'managedblockchain' && call[2] === 'us-east-1'));
  // Going back keeps the earlier tokens and drops the later ones.
  assert.deepEqual(nextPage(['', 't1', 't2'], 0, 'u1'), ['', 'u1']);
});

test('a failed list reports the service message, not an empty table', async () => {
  const request = async () => reply(400, {Message: 'bad token'});
  await assert.rejects(fetchPage(request, 'us-east-1', '/networks', 'Networks', 'x', {}), /bad token/);
});

test('a delete that answers with no body succeeds', async () => {
  const request = async () => reply(200);
  assert.deepEqual(await send(request, 'us-east-1', '/networks/n-1/members/m-1', 'DELETE'), {});
  const failing = async () => reply(404, {message: 'The member does not exist.'});
  await assert.rejects(send(failing, 'us-east-1', '/networks/n-1/members/m-1', 'DELETE'), /does not exist/);
});

test('request bodies use the official members and the pinned editions', () => {
  const body = networkBody({token: 'k', name: ' net ', version: '2.2', edition: 'STANDARD', member: ' org1 ', username: 'admin', password: 'x'});
  assert.equal(body.Name, 'net');
  assert.equal(body.MemberConfiguration.Name, 'org1');
  assert.equal(body.FrameworkConfiguration.Fabric.Edition, 'STANDARD');
  assert.equal(body.Framework, 'HYPERLEDGER_FABRIC');
  assert.deepEqual(nodeBody({token: 'k', member: 'm-1', instanceType: 'bc.t3.small'}), {ClientRequestToken: 'k', MemberId: 'm-1', NodeConfiguration: {InstanceType: 'bc.t3.small'}});
  assert.deepEqual([...editions], ['STARTER', 'STANDARD']);
  assert.deepEqual([...instanceTypes.STARTER], ['bc.t3.small', 'bc.t3.medium']);
  assert.equal(headers('eu-west-1')['X-Simulator-Region'], 'eu-west-1');
  assert.ok(fabricOperations.includes('ListNetworks'));
});
