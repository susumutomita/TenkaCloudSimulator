import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {createRequire} from 'node:module';
import {fileURLToPath} from 'node:url';
import {PAGE, documentPage, domainSummary, emptySchema, failureMessage, fieldSchema, indexFields, indexPath, searchBody, searchPath, validDomainName, validFieldName, validIndexName} from '../src/opensearch.mjs';

test('names are checked with the rules the service applies', () => {
  assert.equal(validDomainName('movies-1'), true);
  for (const bad of ['', 'ab', 'Movies', '1movies', 'a'.repeat(29)]) assert.equal(validDomainName(bad), false, bad);
  for (const good of ['a', 'films-2024_x', '.a', '...', '9', 'é', 'a'.repeat(255)]) assert.equal(validIndexName(good), true, good);
  for (const bad of ['', '.', '..', '_a', '-a', 'A', 'aB', 'a b', 'a,b', 'a:b', 'a"b', 'a+b', 'a/b', 'a*b', 'a\\b', 'a|b', 'a?b', 'a#b', 'a>b', 'a<b', 'a\u0000b', 'a\nb', 'a'.repeat(256)]) assert.equal(validIndexName(bad), false, JSON.stringify(bad));
  for (const good of ['a', 'Title_1-x', '9', 'a'.repeat(64)]) assert.equal(validFieldName(good), true, good);
  for (const bad of ['', '_id', '-a', 'a.b', 'a b', 'a'.repeat(65)]) assert.equal(validFieldName(bad), false, bad);
});

test('the domain summary uses only the path of a local endpoint', () => {
  assert.deepEqual(domainSummary({DomainStatus: {DomainName: 'movies', EngineVersion: 'OpenSearch_2.19', Endpoint: 'http://127.0.0.1:4510/_opensearch/us-east-1/movies/3'}}),
    {name: 'movies', version: 'OpenSearch_2.19', endpoint: 'http://127.0.0.1:4510/_opensearch/us-east-1/movies/3', path: '/_opensearch/us-east-1/movies/3'});
  assert.deepEqual(domainSummary({DomainStatus: {DomainName: 'old'}}), {name: 'old', version: null, endpoint: null, path: null});
  assert.deepEqual(domainSummary({DomainStatus: {DomainName: 'x', Endpoint: 'search-x.us-east-1.es.amazonaws.com'}}).path, null);
  assert.deepEqual(domainSummary({DomainStatus: {DomainName: 'x', Endpoint: 'http://127.0.0.1:1/elsewhere'}}).endpoint, null);
  assert.equal(domainSummary({}), null);
});

test('index fields, requests and document pages are built from what the service defines', () => {
  assert.deepEqual(indexFields({IndexSchema: {mappings: {properties: {title: {type: 'text'}, genre: {type: 'keyword'}}}}}), [{name: 'genre', type: 'keyword'}, {name: 'title', type: 'text'}]);
  assert.deepEqual(indexFields({IndexSchema: {mappings: {}}}), []);
  assert.deepEqual(fieldSchema('genre', true), {mappings: {properties: {genre: {type: 'keyword'}}}});
  assert.deepEqual(fieldSchema('title', false), {mappings: {properties: {title: {type: 'text'}}}});
  assert.deepEqual(emptySchema(), {mappings: {properties: {}}});
  assert.equal(indexPath('movies'), '/2021-01-01/opensearch/domain/movies/index');
  assert.equal(indexPath('movies', 'a%b'), '/2021-01-01/opensearch/domain/movies/index/a%25b');
  assert.equal(searchPath('/_opensearch/us-east-1/movies/3', 'é'), '/_opensearch/us-east-1/movies/3/%C3%A9/_search');
  assert.deepEqual(JSON.parse(searchBody(20)), {query: {match_all: {}}, from: 20, size: PAGE});
  const hit = id => ({_index: 'films', _id: id, _score: 1.0, _source: {title: 'T' + id}});
  assert.deepEqual(documentPage({hits: {total: {value: 21, relation: 'eq'}, hits: [hit('a')]}}, 10),
    {from: 10, total: 21, rows: [{id: 'a', source: '{"title":"Ta"}'}], previous: true, next: true});
  assert.deepEqual(documentPage({hits: {total: {value: 20}, hits: []}}, 10), {from: 10, total: 20, rows: [], previous: true, next: false});
  assert.equal(documentPage({hits: {total: {value: 0}, hits: []}}, 0).previous, false);
  for (const bad of [{}, {hits: {hits: []}}, {hits: {total: {value: '1'}, hits: []}}, {hits: {total: {value: 1}}}]) assert.throws(() => documentPage(bad, 0));
});

test('failures show the message of each error body, and an empty or malformed body shows the status', () => {
  assert.equal(failureMessage(409, '{"message":"The index films does not exist in domain movies."}', 'ResourceNotFoundException'), 'ResourceNotFoundException: The index films does not exist in domain movies.');
  assert.equal(failureMessage(403, '{"Message":"IAM evaluation: explicit-deny"}'), 'IAM evaluation: explicit-deny');
  assert.equal(failureMessage(404, '{"error":{"root_cause":[],"type":"index_not_found_exception","reason":"no such index [x]"},"status":404}'), 'index_not_found_exception: no such index [x]');
  assert.equal(failureMessage(204, ''), 'HTTP 204');
  assert.equal(failureMessage(502, '<html>'), 'HTTP 502');
  assert.equal(failureMessage(500, '{"message":""}'), 'HTTP 500');
  assert.equal(failureMessage(500, 'null'), 'HTTP 500');
});

// The panel is compiled from its JSX and driven through a small hooks stub that
// keeps state between renders and turns elements into plain trees, so clicks
// and input changes run the panel's own handlers. It is not a browser test.
async function panel(request) {
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const source = readFileSync(fileURLToPath(new URL('../src/opensearch.jsx', import.meta.url)), 'utf8');
  const code = transformSync(source, {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/opensearch.mjs');
  const slots = [];
  let slot = 0;
  const react = {
    createElement: (type, props, ...children) => ({type, props: {...props, children: children.flat()}}),
    Fragment: 'fragment',
    useState(initial) {
      const at = slot++;
      if (!(at in slots)) slots[at] = initial;
      return [slots[at], next => { slots[at] = typeof next === 'function' ? next(slots[at]) : next; }];
    },
    useRef(initial) {
      const at = slot++;
      if (!(at in slots)) slots[at] = {current: initial};
      return slots[at];
    },
    useEffect() {},
  };
  const module = {exports: {}};
  Function('require', 'module', 'exports', code)(name => {
    if (name === 'react') return react;
    if (name === './i18n.jsx') return {useLocale: () => ({t: english => english})};
    if (name === './opensearch.mjs') return helpers;
    assert.match(name, /^@cloudscape-design\/components\/[a-z-]+$/);
    return {__esModule: true, default: name.split('/').pop()};
  }, module, module.exports);
  const render = () => { slot = 0; return module.exports.default({region: 'us-east-1', request}); };
  const find = (node, match, out = []) => {
    if (Array.isArray(node)) node.forEach(item => find(item, match, out));
    else if (node && typeof node === 'object') {
      if (match(node)) out.push(node);
      for (const key of ['children', 'header', 'empty']) find(node.props?.[key], match, out);
    }
    return out;
  };
  const label = node => node.props.children.filter(item => typeof item === 'string').join('');
  const settle = async () => { for (let i = 0; i < 8; i++) await new Promise(resolve => setTimeout(resolve, 0)); };
  const button = name => find(render(), node => node.type === 'button').find(node => label(node) === name);
  return {
    settle,
    text: () => JSON.stringify(render()),
    alerts: () => find(render(), node => node.type === 'alert').map(node => node.props.type + ': ' + node.props.children.join('')),
    tables: () => find(render(), node => node.type === 'table').map(table => table.props.items),
    enabled: name => { const found = button(name); return Boolean(found) && !found.props.disabled; },
    async type(index, value) {
      find(render(), node => node.type === 'input')[index].props.onChange({detail: {value}});
      await settle();
    },
    async check(value) {
      find(render(), node => node.type === 'checkbox')[0].props.onChange({detail: {checked: value}});
      await settle();
    },
    press(name) {
      const found = button(name);
      assert.ok(found && !found.props.disabled, name);
      found.props.onClick();
    },
    async click(name) { this.press(name); await settle(); },
  };
}

// service is a small stand-in for the simulator: domains with indexes and documents.
function service(state, sent, hold = {}) {
  const reply = (status, body, type) => ({ok: status < 300, status, headers: {get: name => name === 'X-Amzn-ErrorType' ? type ?? null : null}, text: async () => body === undefined ? '' : JSON.stringify(body)});
  return async (path, init) => {
    sent.push(init.method + ' ' + path + (init.body ? ' ' + init.body : ''));
    assert.equal(init.headers['X-Simulator-Service'], 'es');
    assert.equal(init.headers['X-Simulator-Region'], 'us-east-1');
    if (hold[path]) await hold[path];
    let match = /^\/2021-01-01\/opensearch\/domain\/([^/]+)$/.exec(path);
    if (match) {
      const domain = state[match[1]];
      if (!domain) return reply(409, {message: 'The domain ' + match[1] + ' does not exist.'}, 'ResourceNotFoundException');
      return reply(200, {DomainStatus: {DomainName: match[1], EngineVersion: 'OpenSearch_2.19', ...(domain.seq ? {Endpoint: 'http://127.0.0.1:4510/_opensearch/us-east-1/' + match[1] + '/' + domain.seq} : {})}});
    }
    match = /^\/2021-01-01\/opensearch\/domain\/([^/]+)\/index(?:\/([^/]+))?$/.exec(path);
    if (match) {
      const indexes = state[match[1]].indexes;
      const name = match[2] ?? JSON.parse(init.body).IndexName;
      if (init.method === 'POST') {
        if (indexes[name]) return reply(409, {message: 'The index ' + name + ' already exists.'}, 'ResourceAlreadyExistsException');
        indexes[name] = {fields: {}, docs: []};
        return reply(200, {Status: 'CREATED'});
      }
      if (!indexes[name]) return reply(409, {message: 'The index ' + name + ' does not exist.'}, 'ResourceNotFoundException');
      if (init.method === 'DELETE') { delete indexes[name]; return reply(200, {Status: 'DELETED'}); }
      if (init.method === 'PUT') {
        for (const [key, value] of Object.entries(JSON.parse(init.body).IndexSchema.mappings.properties)) indexes[name].fields[key] = value;
        return reply(200, {Status: 'UPDATED'});
      }
      return reply(200, {IndexSchema: {mappings: {properties: indexes[name].fields}}});
    }
    match = /^\/_opensearch\/us-east-1\/([^/]+)\/(\d+)\/([^/]+)\/_search$/.exec(path);
    const domain = state[match[1]];
    if (state.searchFails) return state.searchFails === 204 ? reply(204) : reply(403, {Message: 'IAM evaluation: explicit-deny'});
    if (String(domain.seq) !== match[2] || !domain.indexes[match[3]]) return reply(404, {error: {type: 'index_not_found_exception', reason: 'no such index [' + match[3] + ']'}, status: 404});
    const {from, size} = JSON.parse(init.body);
    const all = domain.indexes[match[3]].docs;
    return reply(200, {timed_out: false, hits: {total: {value: all.length, relation: 'eq'}, max_score: 1.0, hits: all.slice(from, from + size).map(id => ({_index: match[3], _id: id, _score: 1.0, _source: {title: 'T ' + id}}))}});
  };
}

const many = n => Array.from({length: n}, (_, i) => 'd' + String(i).padStart(2, '0'));

test('the panel lists the documents the endpoint returns and pages through all of them', async () => {
  const state = {movies: {seq: 3, indexes: {films: {fields: {title: {type: 'text'}}, docs: many(25)}}}};
  const sent = [];
  const ui = await panel(service(state, sent));
  await ui.type(0, 'movies');
  await ui.click('Load domain');
  assert.deepEqual(sent.splice(0), ['GET /2021-01-01/opensearch/domain/movies']);
  assert.match(ui.text(), /http:\/\/127\.0\.0\.1:4510\/_opensearch\/us-east-1\/movies\/3/);
  await ui.type(1, 'films');
  await ui.click('Load index');
  assert.deepEqual(sent.splice(0), ['GET /2021-01-01/opensearch/domain/movies/index/films', 'POST /_opensearch/us-east-1/movies/3/films/_search {"query":{"match_all":{}},"from":0,"size":10}']);
  let [fields, docs] = ui.tables();
  assert.deepEqual(fields, [{name: 'title', type: 'text'}]);
  assert.deepEqual(docs.map(row => row.id), many(25).slice(0, 10));
  assert.equal(docs[0].source, '{"title":"T d00"}');
  assert.match(ui.text(), /"Documents"," \(",25,"\)"/);
  assert.equal(ui.enabled('Previous'), false);
  await ui.click('Next');
  assert.deepEqual(ui.tables()[1].map(row => row.id), many(25).slice(10, 20));
  await ui.click('Next');
  assert.deepEqual(ui.tables()[1].map(row => row.id), many(25).slice(20));
  assert.equal(ui.enabled('Next'), false);
  await ui.click('Previous');
  assert.deepEqual(ui.tables()[1].map(row => row.id), many(25).slice(10, 20));
  assert.deepEqual(sent.splice(0).map(line => JSON.parse(line.split(' ')[2]).from), [10, 20, 10]);
  state.movies.indexes.films.docs = ['only'];
  await ui.click('Refresh');
  assert.deepEqual(ui.tables()[1], []);
  assert.match(ui.text(), /"Documents"," \(",1,"\)"/);
});

test('index changes go to the loaded domain and index after the inputs are edited', async () => {
  const state = {movies: {seq: 3, indexes: {}}, books: {seq: 4, indexes: {films: {fields: {}, docs: ['b']}}}};
  const sent = [];
  const ui = await panel(service(state, sent));
  await ui.type(0, 'movies');
  await ui.click('Load domain');
  await ui.type(1, 'films');
  await ui.click('Create index');
  assert.deepEqual(ui.alerts(), ['success: Index created.']);
  await ui.type(0, 'books');
  await ui.type(1, 'other');
  await ui.type(2, 'genre');
  await ui.check(true);
  await ui.click('Add field');
  assert.deepEqual(state.movies.indexes.films.fields, {genre: {type: 'keyword'}});
  assert.deepEqual(state.books.indexes.films.fields, {});
  assert.deepEqual(ui.tables()[0], [{name: 'genre', type: 'keyword'}]);
  assert.deepEqual(ui.tables()[1], []);
  await ui.click('Delete index');
  assert.deepEqual(Object.keys(state.movies.indexes), []);
  assert.deepEqual(Object.keys(state.books.indexes), ['films']);
  assert.deepEqual(ui.alerts(), ['success: Index deleted with its documents.']);
  assert.equal(ui.tables().length, 0);
  assert.ok(sent.every(line => !line.includes('books') && !line.includes('other')), sent.join('\n'));
});

test('each section keeps its own error, and a later success elsewhere does not hide it', async () => {
  const state = {movies: {seq: 3, indexes: {films: {fields: {title: {type: 'text'}}, docs: ['a']}}}, searchFails: 403};
  const sent = [];
  const ui = await panel(service(state, sent));
  await ui.type(0, 'nothing');
  await ui.click('Load domain');
  assert.deepEqual(ui.alerts(), ['error: ResourceNotFoundException: The domain nothing does not exist.']);
  await ui.type(0, 'movies');
  await ui.click('Load domain');
  assert.deepEqual(ui.alerts(), []);
  // The index loads although its documents are refused: the index stays shown
  // with the document error beside it.
  await ui.type(1, 'films');
  await ui.click('Load index');
  assert.deepEqual(ui.alerts(), ['error: IAM evaluation: explicit-deny']);
  assert.deepEqual(ui.tables(), [[{name: 'title', type: 'text'}]]);
  // A successful field change reloads the index; the document error is the
  // current one of that reload and the success does not replace it.
  await ui.type(2, 'genre');
  await ui.click('Add field');
  assert.deepEqual(ui.alerts(), ['success: Field added.', 'error: IAM evaluation: explicit-deny']);
  // An index error does not clear the document error either.
  await ui.type(1, 'absent');
  state.searchFails = 0;
  await ui.click('Load index');
  assert.deepEqual(ui.alerts(), ['error: ResourceNotFoundException: The index absent does not exist.']);
  assert.equal(ui.tables().length, 0);
  // A response without a body is reported as an error, not as an empty list.
  state.searchFails = 204;
  await ui.type(1, 'films');
  await ui.click('Load index');
  assert.deepEqual(ui.alerts(), ['error: Unexpected search response']);
  assert.equal(ui.tables().length, 1);
});

test('nothing can be started while a request is in flight, so a late response is never shown under another selection', async () => {
  const state = {movies: {seq: 3, indexes: {films: {fields: {title: {type: 'text'}}, docs: ['m']}}}, books: {seq: 4, indexes: {films: {fields: {isbn: {type: 'keyword'}}, docs: ['b']}}}};
  let release;
  const hold = {'/2021-01-01/opensearch/domain/movies/index/films': new Promise(resolve => { release = resolve; })};
  const sent = [];
  const ui = await panel(service(state, sent, hold));
  await ui.type(0, 'movies');
  await ui.click('Load domain');
  await ui.type(1, 'films');
  ui.press('Load index');
  await ui.settle();
  // While the index of movies is loading, no other load or change can start.
  for (const name of ['Load domain', 'Load index', 'Create index']) assert.equal(ui.enabled(name), false, name);
  sent.splice(0);
  release();
  await ui.settle();
  assert.deepEqual(sent, ['POST /_opensearch/us-east-1/movies/3/films/_search {"query":{"match_all":{}},"from":0,"size":10}']);
  assert.deepEqual(ui.tables(), [[{name: 'title', type: 'text'}], [{id: 'm', source: '{"title":"T m"}'}]]);
  // Loading another domain clears the index and documents of the previous one.
  await ui.type(0, 'books');
  await ui.click('Load domain');
  assert.equal(ui.tables().length, 0);
  assert.doesNotMatch(ui.text(), /Loaded index/);
  await ui.click('Load index');
  assert.deepEqual(ui.tables(), [[{name: 'isbn', type: 'keyword'}], [{id: 'b', source: '{"title":"T b"}'}]]);
});

test('a domain without an endpoint shows its index and no document list', async () => {
  const state = {old: {indexes: {films: {fields: {}, docs: []}}}};
  const sent = [];
  const ui = await panel(service(state, sent));
  await ui.type(0, 'old');
  await ui.click('Load domain');
  assert.match(ui.text(), /reports no endpoint/);
  await ui.type(1, 'films');
  await ui.click('Load index');
  assert.deepEqual(ui.tables(), [[]]);
  assert.deepEqual(sent, ['GET /2021-01-01/opensearch/domain/old', 'GET /2021-01-01/opensearch/domain/old/index/films']);
});
