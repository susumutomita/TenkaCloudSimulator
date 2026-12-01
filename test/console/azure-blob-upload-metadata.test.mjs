import assert from 'node:assert/strict';
import test from 'node:test';
import {blobMetadataMaxFields, blobUploadMetadata} from '../../tools/console/src/azure-blob-upload-metadata.mjs';

const row = (name, value) => ({name, value});
test('put metadata preserves printable ASCII values and canonicalizes only field names', () => {
  assert.deepEqual(blobUploadMetadata([
    row('', ''), row('Release_1', 'v3.2 <nightly> & "reviewed"'), row('_Flag', ''),
  ]), {headers: {
    'x-ms-meta-release_1': 'v3.2 <nightly> & "reviewed"', 'x-ms-meta-_flag': '',
  }, error: ''});
  assert.deepEqual(blobUploadMetadata([]), {headers: {}, error: ''});
  assert.equal(blobUploadMetadata([row('A'.repeat(128), 'x')]).error, '');
  assert.equal(blobUploadMetadata([row('Env', 'a'), row('eNV', 'b')]).error, 'duplicate');
});
test('invalid or lossy metadata never becomes an HTTP header', () => {
  for (const name of ['', '1name', 'two-parts', 'a\n', 'A'.repeat(129), '名前']) {
    assert.deepEqual(blobUploadMetadata([row(name, 'value')]), {headers: null, error: 'name'});
  }
  for (const value of ['å', 'a\nb', 'a\tb', '\x7f']) {
    assert.deepEqual(blobUploadMetadata([row('valid', value)]), {headers: null, error: 'characters'});
  }
  for (const value of [' a', 'a ', ' ']) {
    assert.deepEqual(blobUploadMetadata([row('valid', value)]), {headers: null, error: 'spacing'});
  }
});
test('the field and native encoded-storage limits are exact', () => {
  const fields = Array.from({length: blobMetadataMaxFields}, (_, i) => row('f' + i, 'value'));
  assert.equal(Object.keys(blobUploadMetadata(fields).headers).length, 32);
  assert.deepEqual(blobUploadMetadata([...fields, row('overflow', '')]), {headers: null, error: 'size'});
  // One key named a needs eight bytes of punctuation/name beyond the value.
  for (const [character, bytes] of [['a', 1], ['<', 6], ['>', 6], ['&', 6], ['"', 2], ['\\', 2]]) {
    const atLimit = character.repeat((8192 - 8) / bytes);
    assert.equal(blobUploadMetadata([row('a', atLimit)]).error, '');
    assert.deepEqual(blobUploadMetadata([row('a', atLimit + 'a')]), {headers: null, error: 'size'});
  }
  const twoKeysAtLimit = [row('a', 'x'.repeat(4000)), row('b', 'Y'.repeat(4177))];
  assert.equal(blobUploadMetadata(twoKeysAtLimit).error, '');
  twoKeysAtLimit[1].value += 'Z';
  assert.deepEqual(blobUploadMetadata(twoKeysAtLimit), {headers: null, error: 'size'});
});
