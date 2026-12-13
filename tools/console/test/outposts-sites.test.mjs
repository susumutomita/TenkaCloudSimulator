import test from 'node:test';
import assert from 'node:assert/strict';
import {addressBody, addressPath, errorMessage, formValues, missingRequired, readBody, validSiteId} from '../src/outposts-sites.mjs';

test('site identifiers follow the official os-<17 hex> form, as an ID or an ARN', () => {
  assert.equal(validSiteId(' os-0123456789abcdef0 '), true);
  assert.equal(validSiteId('arn:aws:outposts:us-east-1:000000000000:site/os-0123456789abcdef0'), true);
  for (const bad of ['', 'os-xyz', 'op-0123456789abcdef0', 'os-0123456789ABCDEF0', 'arn:aws:outposts:us-east-1:000000000000:outpost/os-0123456789abcdef0']) assert.equal(validSiteId(bad), false, bad);
});

test('the address path encodes an ARN and adds the type only for a read', () => {
  assert.equal(addressPath('os-0123456789abcdef0', 'SHIPPING_ADDRESS'), '/sites/os-0123456789abcdef0/address?AddressType=SHIPPING_ADDRESS');
  assert.equal(addressPath('arn:aws:outposts:us-east-1:000000000000:site/os-0123456789abcdef0'),
    '/sites/arn%3Aaws%3Aoutposts%3Aus-east-1%3A000000000000%3Asite%2Fos-0123456789abcdef0/address');
});

test('required members are reported until filled and blank optional members are not sent', () => {
  assert.deepEqual(missingRequired({}), ['ContactName', 'ContactPhoneNumber', 'AddressLine1', 'City', 'StateOrRegion', 'PostalCode', 'CountryCode']);
  const values = {ContactName: 'Ops', ContactPhoneNumber: '1', AddressLine1: 'a', AddressLine2: '  ', City: 'Tokyo', StateOrRegion: 'Tokyo', PostalCode: '1', CountryCode: 'JP'};
  assert.deepEqual(missingRequired(values), []);
  assert.deepEqual(addressBody('OPERATING_ADDRESS', values), {AddressType: 'OPERATING_ADDRESS', Address: {ContactName: 'Ops', ContactPhoneNumber: '1', AddressLine1: 'a', City: 'Tokyo', StateOrRegion: 'Tokyo', PostalCode: '1', CountryCode: 'JP'}});
});

test('an empty or 204 body is an empty answer and an error body supplies its message', () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody('  \n'), {});
  assert.deepEqual(readBody(undefined), {});
  assert.deepEqual(readBody('{"AddressType":"OPERATING_ADDRESS"}'), {AddressType: 'OPERATING_ADDRESS'});
  assert.equal(errorMessage(404, {Message: 'The site has no stored SHIPPING_ADDRESS.'}), 'The site has no stored SHIPPING_ADDRESS.');
  assert.equal(errorMessage(500, {}), 'HTTP 500');
  // A body that is not JSON reports the status, not a parser message.
  const html = readBody('<html>Bad Gateway</html>');
  assert.equal(errorMessage(502, html), 'HTTP 502');
  assert.equal(errorMessage(200, readBody('"text"')), 'HTTP 200');
  assert.deepEqual(formValues(undefined), {});
  assert.deepEqual(formValues({City: 'Tokyo', Extra: 'x'}), {City: 'Tokyo'});
});
