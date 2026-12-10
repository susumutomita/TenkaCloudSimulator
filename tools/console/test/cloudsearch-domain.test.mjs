import test from 'node:test';
import assert from 'node:assert/strict';
import {actionBody, domainSummary, failureMessage, indexFieldRows, indexedFieldNames, parseXml, validDomainName, validFieldName} from '../src/cloudsearch-domain.mjs';

const wrap = (action, inner) => `<?xml version="1.0" encoding="UTF-8"?>\n<${action}Response xmlns="x"><${action}Result>${inner}</${action}Result></${action}Response>`;
const field = (name, ret, state, pending) => `<member><Options><IndexFieldName>${name}</IndexFieldName><IndexFieldType>text</IndexFieldType><TextOptions><ReturnEnabled>${ret}</ReturnEnabled></TextOptions></Options><Status><State>${state}</State><PendingDeletion>${pending}</PendingDeletion><UpdateVersion>2</UpdateVersion></Status></member>`;

test('index fields are read from DescribeIndexFields, including a field pending deletion', () => {
  const xml = wrap('DescribeIndexFields', `<IndexFields>${field('title', 'true', 'Active', 'false')}${field('plot', 'false', 'RequiresIndexDocuments', 'true')}</IndexFields>`);
  assert.deepEqual(indexFieldRows(xml), [
    {name: 'title', type: 'text', returnEnabled: true, state: 'Active', pendingDeletion: false, version: 2},
    {name: 'plot', type: 'text', returnEnabled: false, state: 'RequiresIndexDocuments', pendingDeletion: true, version: 2}]);
  assert.deepEqual(indexFieldRows(wrap('DescribeIndexFields', '<IndexFields/>')), []);
});

test('the domain summary reports pending changes and endpoints only when present', () => {
  const status = (inner, name = 'movies') => wrap('DescribeDomains', `<DomainStatusList><member><DomainName>${name}</DomainName>${inner}</member></DomainStatusList>`);
  assert.deepEqual(domainSummary(status('<RequiresIndexDocuments>true</RequiresIndexDocuments>'), 'movies'),
    {requiresIndexDocuments: true, docEndpoint: null, searchEndpoint: null});
  const deployed = status('<RequiresIndexDocuments>false</RequiresIndexDocuments><DocService><Endpoint>http://127.0.0.1:1/a?x=1&amp;y=2</Endpoint></DocService><SearchService><Endpoint>http://127.0.0.1:1/b</Endpoint></SearchService>');
  assert.deepEqual(domainSummary(deployed, 'movies'), {requiresIndexDocuments: false, docEndpoint: 'http://127.0.0.1:1/a?x=1&y=2', searchEndpoint: 'http://127.0.0.1:1/b'});
  assert.equal(domainSummary(deployed, 'other'), null);
});

test('IndexDocuments lists the deployed field names, and none when nothing changed', () => {
  assert.deepEqual(indexedFieldNames(wrap('IndexDocuments', '<FieldNames><member>plot</member><member>title</member></FieldNames>')), ['plot', 'title']);
  assert.deepEqual(indexedFieldNames(wrap('IndexDocuments', '<FieldNames></FieldNames>')), []);
});

test('failures show the service message, and an empty or malformed body shows the status', () => {
  assert.equal(failureMessage(409, '<ErrorResponse><Error><Type>Sender</Type><Code>ResourceNotFound</Code><Message>The search domain does not exist.</Message></Error></ErrorResponse>'),
    'ResourceNotFound: The search domain does not exist.');
  assert.equal(failureMessage(204, ''), 'HTTP 204');
  assert.equal(failureMessage(502, '<html>'), 'HTTP 502');
});

test('XML that is not exactly one element is refused', () => {
  for (const bad of ['', '<a></a><b></b>', '</a>', '<a>', '<1/>']) assert.throws(() => parseXml(bad), bad);
  assert.equal(parseXml('<a>x &lt; y</a>').text, 'x < y');
});

test('requests are form encoded and names are checked before sending', () => {
  assert.equal(actionBody('DefineIndexField', {DomainName: 'movies'}), 'Action=DefineIndexField&Version=2013-01-01&DomainName=movies');
  assert.equal(validDomainName('movies'), true);
  for (const bad of ['', 'ab', 'Movies', '1movies', 'a'.repeat(29)]) assert.equal(validDomainName(bad), false, bad);
  assert.equal(validFieldName('title_1'), true);
  for (const bad of ['', 'ti', 'Title', 'score', '_title', 'title*', 'a'.repeat(65)]) assert.equal(validFieldName(bad), false, bad);
});
