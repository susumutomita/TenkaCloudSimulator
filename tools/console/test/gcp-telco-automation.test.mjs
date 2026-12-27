import assert from 'node:assert/strict';
import test from 'node:test';
import {maxFileBytes, telcoCapabilitiesForPrincipal, telcoClient, telcoScope, validBlueprintId} from '../src/gcp-telco-automation.mjs';

const scope = {
  endpoint:'/_simulator/providers/gcp/telcoautomation/v1', reference:'/_simulator/docs/gcp-telco-automation.html',
  project:'project-one', regions:['us-central1','europe-west1'], cluster:'lab', source:'local-example',
};
const parent = 'projects/project-one/locations/us-central1/orchestrationClusters/lab/blueprints';
const collection = scope.endpoint + '/' + parent;
const library = {name:'projects/project-one/locations/us-central1/publicBlueprints/local-example', displayName:'Local example'};
const draft = {name:parent + '/edge', sourceBlueprint:scope.source, approvalState:'DRAFT'};
const proposed = {...draft, approvalState:'PROPOSED'};
const approved = {...draft, approvalState:'APPROVED', revisionId:'1'};
const history = {...approved, name:draft.name + '@1'};
const file = {path:'config.yaml', content:'site: 東京\n'};
const full = row => ({...row, files:[{...file, editable:true}]});
const signal = new AbortController().signal;

test('Telco Automation needs the local library and the selected identity’s current capability', () => {
  assert.equal(telcoScope(scope), scope);
  for (const patch of [{endpoint:'https://example.org'}, {reference:'//external'}, {project:'project/one'}, {cluster:'../other'},
    {source:'other'}, {regions:[]}, {regions:['us-central1','us-central1']}, {regions:['global']}]) {
    assert.equal(telcoScope({...scope, ...patch}), null);
  }
  const session = {gcpTelcoAutomation:scope, other:true};
  const discovered = {epoch:2, principal:'owner', telco:scope};
  assert.equal(telcoCapabilitiesForPrincipal(session, 0, 'owner'), session);
  assert.deepEqual(telcoCapabilitiesForPrincipal(session, 2, 'owner', discovered), session);
  for (const [epoch, name] of [[2, 'other'], [3, 'owner']]) {
    assert.deepEqual(telcoCapabilitiesForPrincipal(session, epoch, name, discovered), {other:true, gcpTelcoAutomation:undefined});
  }
});

test('import, save, propose, reject, approve, read a revision and delete use the scoped v1 routes', async () => {
  const calls = [];
  const replies = [{blueprints:[]}, library, draft, full(draft), draft, proposed, draft, proposed, approved,
    {blueprints:[approved]}, {blueprints:[history]}, full(history), {}];
  const api = telcoClient(async (path, options) => {
    assert.equal(options.signal, signal);
    assert.equal(options.redirect, 'error');
    if (options.body) assert.equal(options.headers['Content-Type'], 'application/json');
    calls.push([options.method, path, ...(options.body ? [JSON.parse(options.body)] : [])]);
    return Response.json(replies.shift());
  }, scope, 'us-central1');
  assert.deepEqual(await api.list(signal), []);
  assert.equal(await api.source(signal), 'Local example');
  assert.equal(await api.change('create', 'edge', signal, {displayName:'Site A'}), 'DRAFT');
  assert.equal((await api.get('edge', signal)).content, file.content);
  assert.equal(await api.change('save', 'edge', signal, {content:file.content}), 'DRAFT');
  for (const action of ['propose', 'reject', 'propose', 'approve']) await api.change(action, 'edge', signal);
  assert.equal((await api.list(signal))[0].id, 'edge');
  assert.equal((await api.list(signal, 'edge'))[0].id, '1');
  assert.equal((await api.get('edge', signal, '1')).content, file.content);
  await api.change('delete', 'edge', signal);
  const path = collection + '/edge';
  assert.deepEqual(calls, [
    ['GET', collection + '?pageSize=100'], ['GET', scope.endpoint + '/' + library.name],
    ['POST', collection + '?blueprintId=edge', {sourceBlueprint:'local-example', displayName:'Site A'}],
    ['GET', path + '?view=BLUEPRINT_VIEW_FULL'], ['PATCH', path + '?updateMask=files', {files:[file]}],
    ['POST', path + ':propose', {}], ['POST', path + ':reject', {}], ['POST', path + ':propose', {}],
    ['POST', path + ':approve', {}], ['GET', collection + '?pageSize=100'],
    ['GET', path + ':listRevisions?pageSize=100'], ['GET', path + '@1?view=BLUEPRINT_VIEW_FULL'], ['DELETE', path],
  ]);
});

test('invalid targets and oversized files never send requests', async () => {
  let calls = 0;
  const request = () => { calls++; };
  assert.throws(() => telcoClient(request, scope, 'other-location'));
  const api = telcoClient(request, scope, 'us-central1');
  assert.ok(validBlueprintId('a'));
  assert.ok(validBlueprintId('a'.repeat(62) + '0'));
  for (const id of ['', 'a'.repeat(64), 'edge@1', 'edge:approve', 'edge?', '../edge', 'Edge', '0edge', 'edge-', ['edge']]) {
    await assert.rejects(api.change('delete', id, signal));
  }
  await assert.rejects(api.get('edge', signal, '1?'));
  await assert.rejects(api.change('deploy', 'edge', signal));
  await assert.rejects(api.change('save', 'edge', signal, {content:'🌐'.repeat(maxFileBytes / 4) + 'a'}));
  assert.equal(calls, 0);
});

test('ignore interrupted requests, incomplete pages and mismatched or malformed acknowledgements', async () => {
  const client = data => telcoClient(async () => Response.json(data), scope, 'us-central1');
  for (const data of [{}, {blueprints:[], nextPageToken:'next'}, {blueprints:[draft,draft]},
    {blueprints:[{...draft, name:draft.name.replace('us-central1','europe-west1')}]},
    {blueprints:[{...draft, sourceBlueprint:'another'}]}, {blueprints:[{...draft, approvalState:'OTHER'}]}]) {
    await assert.rejects(client(data).list(signal));
  }
  await assert.rejects(client({blueprints:[approved]}).list(signal, 'edge'));
  await assert.rejects(client(full(history)).get('edge', signal, '2'));
  await assert.rejects(client(draft).get('edge', signal));
  await assert.rejects(client(approved).change('reject', 'edge', signal));
  await assert.rejects(client({...draft, name:parent + '/other'}).change('create', 'edge', signal));
  await assert.rejects(client(draft).change('delete', 'edge', signal));
  const pending = new AbortController();
  const stale = telcoClient(async () => {
    pending.abort();
    return Response.json(full(draft));
  }, scope, 'us-central1');
  await assert.rejects(stale.get('edge', pending.signal), {name:'AbortError'});
});
