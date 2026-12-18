import assert from 'node:assert/strict';
import {test} from 'node:test';
import {requestFailure} from '../src/request-failure.mjs';

test('a JSON body keeps its resourceType on the error', () => {
  const text = JSON.stringify({message: 'Cluster not found', resourceType: 'cluster'});
  const failure = requestFailure({status: 404, text, errorType: 'ResourceNotFoundException:http://x'});
  assert.equal(failure.message, '404: Cluster not found');
  assert.equal(failure.code, 'ResourceNotFoundException');
  assert.equal(failure.resourceType, 'cluster');
});

test('a JSON body without resourceType leaves it unset', () => {
  const failure = requestFailure({status: 400, text: JSON.stringify({error: {message: 'Bad'}})});
  assert.equal(failure.message, '400: Bad');
  assert.equal(failure.code, undefined);
  assert.equal('resourceType' in failure, false);
  assert.equal('resourceType' in requestFailure({status: 400, text: JSON.stringify({message: 'x', resourceType: 3})}), false);
});

test('a JSON body keeps a string reason on the error', () => {
  const text = JSON.stringify({message: 'Environment env-a is still initializing.', reason: 'other'});
  const failure = requestFailure({status: 400, text, errorType: 'ValidationException'});
  assert.equal(failure.code, 'ValidationException');
  assert.equal(failure.reason, 'other');
  assert.equal('reason' in requestFailure({status: 400, text: JSON.stringify({message: 'x'})}), false);
  assert.equal('reason' in requestFailure({status: 400, text: JSON.stringify({message: 'x', reason: 7})}), false);
  assert.equal('reason' in requestFailure({status: 502, text: 'upstream down'}), false);
});

test('a body that is not JSON uses the XML fields or the text', () => {
  const plain = requestFailure({status: 502, text: 'upstream down'});
  assert.equal(plain.message, '502: upstream down');
  assert.equal('resourceType' in plain, false);
  const xml = requestFailure({status: 403, text: '<Error/>', xmlCode: 'AccessDenied', xmlMessage: 'Denied'});
  assert.equal(xml.message, 'AccessDenied: Denied');
});
