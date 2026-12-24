import assert from 'node:assert/strict';
import {test} from 'node:test';
import {collectPages, errorText, failureText, historyText, operationRequest, originOptions, parseBody, sectionErrors, selectionLoader, sendRequest, senderRequest, sinkPath, sinkRows, statusType} from '../src/sms-messaging.mjs';

test('an empty or 204 body is an empty answer and text that is not a JSON object is marked', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' \n'), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.deepEqual(parseBody('{"MessageId":"m"}'), {MessageId: 'm'});
  assert.deepEqual(parseBody('<html>Bad Gateway</html>'), {unreadable: true});
  assert.deepEqual(parseBody('[1]'), {unreadable: true});
  assert.deepEqual(parseBody('null'), {unreadable: true});
});

test('a failure shows the service message with its Reason, or the status', () => {
  assert.equal(errorText(400, {Message: 'No identity.', Reason: 'NO_ORIGINATION_IDENTITIES_FOUND'}), 'No identity. (NO_ORIGINATION_IDENTITIES_FOUND)');
  assert.equal(errorText(400, {Message: 'IAM evaluation: implicitDeny'}), 'IAM evaluation: implicitDeny');
  assert.equal(errorText(501, {message: 'not implemented'}), 'not implemented');
  assert.equal(errorText(502, {unreadable: true, Message: 'x'}), 'HTTP 502');
  assert.equal(errorText(500, {}), 'HTTP 500');
});

test('an operation is sent as the JSON 1.0 target with its Region', () => {
  const {path, options} = operationRequest('DescribePools', 'ap-northeast-1', {NextToken: 't'});
  assert.equal(path, '/');
  assert.equal(options.method, 'POST');
  assert.equal(options.headers['X-Amz-Target'], 'PinpointSMSVoiceV2.DescribePools');
  assert.equal(options.headers['Content-Type'], 'application/x-amz-json-1.0');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(options.body, '{"NextToken":"t"}');
  assert.equal(operationRequest('DescribePools', 'us-east-1').options.body, '{}');
});

test('the sink path names the Region and, for one message, its identifier', () => {
  assert.equal(sinkPath('us-east-1'), '/_simulator/v1/sms/sink/us-east-1/messages');
  assert.equal(sinkPath('us-east-1', 'a/b'), '/_simulator/v1/sms/sink/us-east-1/messages/a%2Fb');
});

test('pages are followed from a tokenless first request through every returned token', async () => {
  const sent = [];
  const pages = [{Pools: [{PoolId: 'a'}], NextToken: 't1'}, {Pools: [{PoolId: 'b'}], NextToken: 't2'}, {Pools: [{PoolId: 'c'}]}];
  const {items, truncated} = await collectPages(async token => {sent.push(token); return pages[sent.length - 1];}, 'Pools');
  assert.deepEqual(sent, [undefined, 't1', 't2']);
  assert.deepEqual(items.map(p => p.PoolId), ['a', 'b', 'c']);
  assert.equal(truncated, false);
});

test('page collection stops at its bound and says more exist; a page without the member is empty', async () => {
  const {items, truncated} = await collectPages(async () => ({NextToken: 'again'}), 'SenderIds', 3);
  assert.deepEqual(items, []);
  assert.equal(truncated, true);
});

test('the sender ID form sends the chosen types and refuses what the API would refuse', () => {
  assert.deepEqual(senderRequest({id: ' Shop ', country: 'AT', types: ['PROMOTIONAL', 'TRANSACTIONAL']}), {SenderId: 'Shop', IsoCountryCode: 'AT', MessageTypes: ['TRANSACTIONAL', 'PROMOTIONAL']});
  assert.deepEqual(senderRequest({id: 'a_b-1', country: 'SG'}), {SenderId: 'a_b-1', IsoCountryCode: 'SG', MessageTypes: []});
  assert.throws(() => senderRequest({id: 'twelve_chars', country: 'AT'}));
  assert.throws(() => senderRequest({id: 'a b', country: 'AT'}));
  assert.throws(() => senderRequest({id: '', country: 'AT'}));
  assert.throws(() => senderRequest({id: 'Shop', country: 'US'}));
});

test('the send form builds SendTextMessage and asks for feedback only when chosen', () => {
  assert.deepEqual(sendRequest({destination: '+43 676 800442031', origin: 'pool-1', body: 'hi'}), {DestinationPhoneNumber: '+43676800442031', OriginationIdentity: 'pool-1', MessageBody: 'hi'});
  assert.deepEqual(sendRequest({destination: '43676800442031', origin: 'arn:x', body: ' hi ', feedback: true}), {DestinationPhoneNumber: '43676800442031', OriginationIdentity: 'arn:x', MessageBody: ' hi ', MessageFeedbackEnabled: true});
  assert.throws(() => sendRequest({destination: 'abc', origin: 'pool-1', body: 'hi'}));
  assert.throws(() => sendRequest({destination: '+0123', origin: 'pool-1', body: 'hi'}));
  assert.throws(() => sendRequest({destination: '+43676800442031', origin: '', body: 'hi'}));
  assert.throws(() => sendRequest({destination: '+43676800442031', origin: 'pool-1', body: ' \n'}));
});

test('origination choices list sender IDs by ARN and pools by ID', () => {
  assert.deepEqual(originOptions([{SenderIdArn: 'arn:s', SenderId: 'Shop', IsoCountryCode: 'AT'}], [{PoolId: 'pool-1'}]),
    [{value: 'arn:s', label: 'Shop (AT)'}, {value: 'pool-1', label: 'pool-1'}]);
});

test('a sink answer that is not a list of message records is an error, not an empty list', () => {
  assert.deepEqual(sinkRows({messages: []}), []);
  assert.equal(sinkRows({messages: [{messageId: 'm'}]}).length, 1);
  for (const bad of [{}, {messages: null}, {messages: [null]}, {messages: [{}]}, undefined]) assert.throws(() => sinkRows(bad));
});

test('status indicators distinguish success, failure, pending and the rest', () => {
  assert.deepEqual(['SUCCESSFUL', 'RECEIVED', 'ACTIVE', 'UNKNOWN', 'FAILED', 'QUEUED', 'PENDING', 'NOT_REQUESTED'].map(statusType),
    ['success', 'success', 'success', 'error', 'error', 'pending', 'pending', 'stopped']);
});

test('the delivery history shows each state and the event destinations that failed', () => {
  assert.equal(historyText({history: [{status: 'QUEUED', publications: [{eventDestination: 'log', status: 'FAILED', detail: 'no role'}, {eventDestination: 'topic', status: 'PUBLISHED', detail: 'id'}]}, {status: 'PENDING'}]}),
    'QUEUED (log: no role) → PENDING');
});

test('a success in one section does not hide the failure of another', () => {
  let state = {};
  state = sectionErrors(state, 'messages', 'HTTP 403');
  state = sectionErrors(state, 'action', '');
  state = sectionErrors(state, 'senders', undefined);
  assert.deepEqual(state, {messages: 'HTTP 403', action: '', senders: ''});
  state = sectionErrors(state, 'messages', '');
  assert.equal(state.messages, '');
  assert.throws(() => sectionErrors(state, 'other', 'x'));
});

function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => {resolve = res; reject = rej;});
  return {promise, resolve, reject};
}

test('a selection change aborts the earlier load, clears its detail, and drops a result that resolves last', async () => {
  const loads = {}, applied = [];
  const loader = selectionLoader((id, signal) => {loads[id] = {...deferred(), signal}; return loads[id].promise;}, state => applied.push(state));
  const first = loader.select('pool-a');
  assert.deepEqual(applied.at(-1), {id: 'pool-a', detail: null, error: ''});
  const second = loader.select('pool-b');
  assert.equal(loads['pool-a'].signal.aborted, true);
  assert.deepEqual(applied.at(-1), {id: 'pool-b', detail: null, error: ''});
  loads['pool-b'].resolve(['b-member']);
  await second;
  assert.deepEqual(applied.at(-1), {id: 'pool-b', detail: ['b-member'], error: ''});
  // The old selection's answer arrives last and must not replace the current detail.
  loads['pool-a'].resolve(['a-member']);
  await first;
  assert.deepEqual(applied.at(-1), {id: 'pool-b', detail: ['b-member'], error: ''});
  assert.equal(loader.selected(), 'pool-b');
  assert.equal(applied.some(state => state.detail?.[0] === 'a-member'), false);
});

test('a failed load of an older selection is dropped and the current one reports its own failure', async () => {
  const loads = {}, applied = [];
  const loader = selectionLoader(id => {loads[id] = deferred(); return loads[id].promise;}, state => applied.push(state));
  const first = loader.select('pool-a');
  const second = loader.select('pool-b');
  loads['pool-a'].reject(Error('old failure'));
  await first;
  assert.equal(applied.some(state => state.error === 'old failure'), false);
  loads['pool-b'].reject(Error('HTTP 500'));
  await second;
  assert.deepEqual(applied.at(-1), {id: 'pool-b', detail: null, error: 'HTTP 500'});
  // Clearing the selection clears the detail and starts no load.
  await loader.select('');
  assert.deepEqual(applied.at(-1), {id: null, detail: null, error: ''});
  assert.equal(loader.selected(), null);
});

test('an error of the shared request function shows the service message, not its JSON body', () => {
  assert.equal(failureText(Error('400: {"Message":"The pool has no identity.","Reason":"NO_ORIGINATION_IDENTITIES_FOUND","__type":"ConflictException"}')), 'The pool has no identity. (NO_ORIGINATION_IDENTITIES_FOUND)');
  assert.equal(failureText(Error('403: An authenticated team operator is required.')), '403: An authenticated team operator is required.');
  assert.equal(failureText(Error('500: {}')), 'HTTP 500');
  assert.equal(failureText(Error('The user aborted a request.')), 'The user aborted a request.');
  assert.equal(failureText(undefined), 'Request failed.');
});
