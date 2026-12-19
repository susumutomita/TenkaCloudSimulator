import assert from 'node:assert/strict';
import test from 'node:test';
import {POLLY_MAX_CONTENT, lexiconCanSave, lexiconContentLength, lexiconError, lexiconModified,
  lexiconNameValid, lexiconPath, lexiconRow, lexiconRows} from '../src/polly-lexicons.mjs';

test('lexicon names follow the official pattern', () => {
  for (const name of ['a', 'W3C', 'a'.repeat(20)]) assert.equal(lexiconNameValid(name), true);
  for (const name of ['', 'a'.repeat(21), 'a-b', 'a b', 'é', undefined]) assert.equal(lexiconNameValid(name), false);
  assert.equal(lexiconPath('W3C'), '/v1/lexicons/W3C');
  assert.throws(() => lexiconPath('../x'));
});

test('content is counted in code points and bounded at 40,000', () => {
  assert.equal(lexiconContentLength('a😀'), 2);
  assert.equal(lexiconContentLength(undefined), 0);
  assert.equal(lexiconCanSave('W3C', 'x'.repeat(POLLY_MAX_CONTENT)), true);
  assert.equal(lexiconCanSave('W3C', '😀'.repeat(POLLY_MAX_CONTENT)), true);
  assert.equal(lexiconCanSave('W3C', 'x'.repeat(POLLY_MAX_CONTENT + 1)), false);
  assert.equal(lexiconCanSave('W3C', ''), false);
  assert.equal(lexiconCanSave('bad name', 'x'), false);
});

test('rows report only what the service returned', () => {
  const modified = Date.UTC(2026, 10, 6, 12) / 1000;
  const attributes = {Alphabet: 'ipa', LanguageCode: 'en-US', LexemesCount: 2, Size: 310, LastModified: modified,
    LexiconArn: 'arn:aws:polly:us-east-1:000000000000:lexicon/W3C'};
  const expected = {name: 'W3C', alphabet: 'ipa', language: 'en-US', lexemes: 2, size: 310,
    modified: '2026-11-06T12:00:00.000Z', arn: attributes.LexiconArn};
  assert.deepEqual(lexiconRow({Name: 'W3C', Attributes: attributes}), expected);
  assert.deepEqual(lexiconRow({Lexicon: {Name: 'W3C'}, LexiconAttributes: attributes}), expected);
  assert.deepEqual(lexiconRows({Lexicons: [{Name: 'W3C', Attributes: attributes}]}), [expected]);
  assert.deepEqual(lexiconRows({}), []);
  assert.deepEqual(lexiconRow({Name: 'x'}), {name: 'x', alphabet: '', language: '', lexemes: null, size: null, modified: '', arn: ''});
  assert.equal(lexiconModified('1'), '');
});

test('errors prefer the service message', () => {
  assert.equal(lexiconError({message: 'No such lexicon'}, 404), 'No such lexicon');
  assert.equal(lexiconError({}, 500), 'HTTP 500');
  assert.equal(lexiconError(null, 502), 'HTTP 502');
});
