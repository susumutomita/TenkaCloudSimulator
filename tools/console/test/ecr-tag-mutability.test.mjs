import assert from 'node:assert/strict';
import test from 'node:test';
import {ecrTagMutabilityAvailable, ecrTagMutabilityClient, ecrTagMutabilityDescriptor,
  ecrTagMutabilityFailure, ecrTagMutabilityModes, ecrTagMutabilityRepository} from '../src/ecr-tag-mutability.mjs';

const east = 'us-east-1', west = 'us-west-2', registryId = '000000000000', admin = 'simulator-admin';
const describe = 'AmazonEC2ContainerRegistry_V20150921.DescribeRepositories';
const descriptorPath = '/_simulator/v1/catalog/aws', privatePath = '/_simulator/v1/ecr/tag-mutability';
const mediaType = 'application/x-amz-json-1.1', jsonType = 'application/json';
const name = 'first/stock-repo', date = 1764560000.127;
const a = etag('A'), b = etag('E'), c = etag('I'), d = etag('M');
const normal = {
  region:east, principal:admin, authenticationRequired:true, origin:'http://127.0.0.1:40121',
  capabilities:{principal:admin, identitySelection:true, regions:[east,west],
    services:{catalog:{descriptors:descriptorPath,ecrTagMutabilityProfile:'conditional-v1',
      services:[{model:'ecr',serviceId:'ECR',protocol:'json',operations:8}]}}},
};
const descriptor = {services:[{model:'ecr', serviceId:'ECR', protocol:'json', jsonVersion:'1.1', apiVersion:'2015-09-21',
  targetPrefix:'AmazonEC2ContainerRegistry_V20150921', signingName:'ecr', iamPrefix:'ecr', account:registryId, accountMembers:['registryId'],
  operations:['CreateRepository','DescribeRepositories','PutImageTagMutability','PutImageScanningConfiguration'],
  source:{package:'botocore', version:'1.41.6', sha256:'6d0949a8353d74260494d22b105d0a852e5de43504f0793cd41997993bc7727f'},
  resources:[{kind:'repository',nameWire:'repositoryName',arnWire:'repositoryArn',limit:100,
    operations:{list:{name:'DescribeRepositories', method:'POST', uri:'/', items:'repositories', itemName:'repositoryName', itemArn:'repositoryArn',
      names:'repositoryNames', inputToken:'nextToken', outputToken:'nextToken',
      members:[{name:'maxResults',type:'integer',min:1,max:1000},{name:'nextToken',type:'string'},
        {name:'registryId',type:'string',pattern:'[0-9]{12}'},{name:'repositoryNames',type:'list',element:'string',min:1,max:100}]},
    update:{name:'PutImageScanningConfiguration'}}}],
}]};
const arn = region => `arn:aws:ecr:${region}:${registryId}:repository/${name}`;
const repo = (region=east, imageTagMutability='MUTABLE', changes={}) => ({
  createdAt:date, registryId, repositoryName:name, repositoryArn:arn(region),
  imageTagMutability, imageScanningConfiguration:{scanOnPush:true}, encryptionConfiguration:{encryptionType:'AES256'},
  ...changes,
});
const listed = row => ({repositories:[row]});
function etag(letter) { return '"ecr-tm-v1.' + letter.repeat(43) + '"'; }
const response = (body, type=mediaType, status=200, headers={}) =>
  new Response(JSON.stringify(body),{status,headers:{'Content-Type':type,...headers}});
const receipt = (region, mode, overrides={}) => ({region,registryId,repositoryName:name,repositoryArn:arn(region),imageTagMutability:mode,...overrides});
const privateResponse = (mode, tag, region=east, overrides={}, headers={}) =>
  response(receipt(region,mode,overrides),jsonType,200,{'Cache-Control':'no-store',...(tag==null?{}:{ETag:tag}),...headers});
const refused = (status, code) => response({code,message:'internal detail must not be shown'},jsonType,status,{'Cache-Control':'no-store'});
const read = out => ({op:describe,out});
const setting = out => ({op:'GET',out});
const write = (mode, tag, out) => ({op:'PUT',mode,tag,out});
const expect = code => error => ecrTagMutabilityFailure(error) === code && !error.message.includes('internal detail');
const signal = () => new AbortController().signal;
function defer() {
  let release;
  const promise = new Promise(resolve => {release=resolve;});
  return {promise,release};
}

function harness({region=east, repository=repo(region), plan=[], model=descriptor, ...changes}={}) {
  const calls = [];
  const transport = (isPrivate) => async (path, init) => {
    const headers = new Headers(init.headers);
    const data = init.body === undefined ? undefined : JSON.parse(init.body);
    assert.equal(init.credentials,'same-origin');
    assert.equal(init.mode,'same-origin');
    assert.equal(init.redirect,'error');
    assert.ok(init.signal instanceof AbortSignal && !init.signal.aborted);
    for (const key of ['Authorization','X-Simulator-Principal','Origin']) assert.equal(headers.has(key),false,key);
    if (!isPrivate && path===descriptorPath) {
      calls.push('descriptor');
      assert.equal(init.method,'GET');
      assert.equal(init.body,undefined);
      return response(model,jsonType);
    }
    const op = isPrivate ? init.method : headers.get('X-Amz-Target');
    calls.push(op);
    assert.ok(plan.length,'unexpected repeat, fallback or unrelated operation');
    const next = plan.shift();
    assert.equal(op,next.op);
    if (isPrivate) {
      const url = new URL(path,normal.origin);
      assert.ok(path.startsWith(privatePath+'?'));
      assert.equal(url.origin,normal.origin);
      assert.deepEqual([...url.searchParams],[['region',region],['registryId',registryId],['repositoryName',name],['repositoryArn',arn(region)]]);
      assert.equal(init.cache,'no-store');
      assert.equal(headers.has('X-Amz-Target'),false);
      assert.equal(headers.has('X-Simulator-Region'),false);
      if (op==='GET') {
        assert.equal(init.body,undefined);
        assert.equal(headers.has('If-Match'),false);
      } else {
        assert.equal(op,'PUT');
        assert.deepEqual([...headers], [['content-type',jsonType], ['if-match',next.tag]]);
        assert.equal(init.body,JSON.stringify({imageTagMutability:next.mode}));
      }
    } else {
      assert.equal(path,'/');
      assert.equal(init.method,'POST');
      assert.equal(op,describe,'UI must never send the unconditional native Put');
      assert.equal(headers.get('Content-Type'),mediaType);
      assert.equal(headers.get('X-Simulator-Region'),region);
      assert.equal(headers.has('If-Match'),false);
      assert.deepEqual(data,{registryId,repositoryNames:[name]});
    }
    return typeof next.out === 'function' ? next.out() : next.out instanceof Response ? next.out : response(next.out);
  };
  const api = ecrTagMutabilityClient({...normal,region,repository,request:transport(false),settingsRequest:transport(true),...changes});
  return {api,calls,plan};
}
const opened = mode => [read(listed(repo())),setting(privateResponse(mode,a)),read(listed(repo(east,mode)))];
async function open(h) { return h.api.openEdit(await h.api.read(signal()),signal()); }

test('a private settings transport and exact mounted owner profile augment the existing native admission', () => {
  assert.equal(ecrTagMutabilityAvailable(normal),true);
  assert.equal(ecrTagMutabilityDescriptor(descriptor),registryId);
  assert.deepEqual(ecrTagMutabilityModes,['MUTABLE','IMMUTABLE']);
  for (const options of [
    {authenticationRequired:false},{principal:'participant'},{region:'me-central-1'},
    {capabilities:{...normal.capabilities,principal:'participant'}},
    {capabilities:{...normal.capabilities,consoleScope:{region:east}}},
    {capabilities:{...normal.capabilities,identitySelection:false}},
    {capabilities:{...normal.capabilities,regions:[west]}},
    {origin:'https://example.com'},{origin:'http://localhost:40121'},{origin:'http://127.0.0.1:40121/not-an-origin'},
    {origin:'http://127.0.0.1'},{origin:'http://127.0.0.1:443'},
    ...[true,'conditional-v2',undefined].map(profile=>({capabilities:{...normal.capabilities,services:{catalog:{
      ...normal.capabilities.services.catalog,ecrTagMutabilityProfile:profile,
    }}}})),
  ]) assert.equal(ecrTagMutabilityAvailable({...normal,...options}),false);
  assert.equal(harness({settingsRequest:undefined}).api,null);
  assert.equal(harness({request:undefined}).api,null);
  for (const mutate of [
    m=>m.services.push(m.services[0]),
    m=>{m.services[0].operations=['DescribeRepositories','PutImageScanningConfiguration'];},
    m=>{m.services[0].source.sha256='unknown';},
    m=>{m.services[0].resources[0].operations.list.names='other';},
    m=>{m.services[0].resources[0].operations.list.members[3].location='uri';},
    m=>{m.services[0].global=true;},
  ]) {
    const m = structuredClone(descriptor);
    mutate(m);
    assert.equal(ecrTagMutabilityDescriptor(m),null);
  }
  for (const row of [repo(west), repo(east,'MUTABLE',{registryId:'invalid'}), repo(east,'MUTABLE',{createdAt:'1764560000'}),
    repo(east,'MUTABLE',{repositoryName:name+'\n',repositoryArn:arn(east)+'\n'}),
    repo(east,'MUTABLE',{repositoryName:'first//stock-repo'}), {repositoryName:name}, null]) {
    assert.equal(ecrTagMutabilityRepository(row,east),null);
    assert.equal(harness({repository:row}).api,null);
  }
});

test('Edit reads the versioned receipt and correct native row, then PUTs only the mode once and verifies Describe', async () => {
  const initially = listed(repo(west));
  const h = harness({region:west, plan:[read(initially),setting(privateResponse('MUTABLE',a,west)),read(initially),
    write('IMMUTABLE',a,privateResponse('IMMUTABLE',b,west)),read(listed(repo(west,'IMMUTABLE')))]});
  const displayed = await h.api.read(signal());
  assert.deepEqual(h.calls,['descriptor',describe]);
  await assert.rejects(h.api.save(displayed,'IMMUTABLE',signal()),expect('stale'));
  const selected = await h.api.openEdit(displayed,signal());
  assert.equal(selected.mode,'MUTABLE');
  assert.notEqual(selected,displayed);
  assert.ok(selected.editable && Object.isFrozen(selected));
  assert.equal(Object.hasOwn(selected,'etag'),false);
  await assert.rejects(h.api.save(displayed,'IMMUTABLE',signal()),expect('stale'));
  await assert.rejects(h.api.save({...selected},'IMMUTABLE',signal()),expect('stale'));
  await assert.rejects(h.api.save(selected,'MUTABLE_WITH_EXCLUSION',signal()),expect('unsupported'));
  await assert.rejects(h.api.save(selected,'MUTABLE',signal()),expect('unchanged'));
  const verified = await h.api.save(selected,'IMMUTABLE',signal());
  assert.deepEqual(verified,{...selected,mode:'IMMUTABLE'});
  assert.deepEqual(h.calls,['descriptor',describe,'GET',describe,'PUT',describe]);
  assert.equal(h.plan.length,0);
  await assert.rejects(h.api.save(selected,'IMMUTABLE',signal()),expect('stale'));
});

test('opening an edit renders the freshly selected version, not an older displayed mode', async () => {
  const h = harness({plan:[...opened('IMMUTABLE'),
    write('MUTABLE',a,privateResponse('MUTABLE',b)),read(listed(repo()))]});
  const selected = await open(h);
  assert.equal(selected.mode,'IMMUTABLE');
  assert.equal((await h.api.save(selected,'MUTABLE',signal())).mode,'MUTABLE');
  assert.equal(h.plan.length,0);
});

test('exclusions are readable but unsupported for either native or private edit', async () => {
  for (const row of [repo(east,'IMMUTABLE_WITH_EXCLUSION',{imageTagMutabilityExclusionFilters:[{filterType:'WILDCARD',filter:'latest'}]}),
    repo(east,'MUTABLE',{imageTagMutabilityExclusionFilters:[]}), repo(east,'MUTABLE_WITH_EXCLUSION')]) {
    const h = harness({plan:[read(listed(row))]});
    const before = await h.api.read(signal());
    assert.equal(before.mode,row.imageTagMutability);
    assert.equal(before.editable,false);
    await assert.rejects(h.api.openEdit(before,signal()),expect('unsupported'));
    await assert.rejects(h.api.save(before,'IMMUTABLE',signal()),expect('stale'));
    assert.deepEqual(h.calls,['descriptor',describe]);
  }
  const denied = harness({plan:[read(listed(repo())),setting(refused(409,'ReadOnlySetting'))]});
  await assert.rejects(open(denied),expect('read-only'));
  assert.deepEqual(denied.calls,['descriptor',describe,'GET']);
});

test('mismatched native generation or mode during selection never yields an editable revision', async () => {
  for (const row of [repo(east,'IMMUTABLE'), repo(east,'MUTABLE',{createdAt:date+0.001}),
    repo(east,'MUTABLE',{imageTagMutabilityExclusionFilters:[{filterType:'WILDCARD',filter:'keep-*'}]})]) {
    const h = harness({plan:[read(listed(repo())),setting(privateResponse('MUTABLE',a)),read(listed(row))]});
    const before = await h.api.read(signal());
    await assert.rejects(h.api.openEdit(before,signal()),expect('changed'));
    await assert.rejects(h.api.save(before,'IMMUTABLE',signal()),expect('stale'));
    assert.deepEqual(h.calls,['descriptor',describe,'GET',describe]);
  }
});

test('malformed or foreign conditional selection receipts fail closed before enabling Edit', async () => {
  for (const out of [
    privateResponse('MUTABLE',null), privateResponse('MUTABLE','W/'+a), privateResponse('MUTABLE',a+', '+b),
    privateResponse('MUTABLE','"ecr-tm-v1.'+'x'.repeat(43)+'"'),
    privateResponse('MUTABLE',a,east,{},{'Cache-Control':'max-age=5'}),
    privateResponse('MUTABLE',a,west), privateResponse('IMMUTABLE_WITH_EXCLUSION',a),
    privateResponse('MUTABLE',a,east,{registryId:'123456789012'}), privateResponse('MUTABLE',a,east,{repositoryName:'other/name'}),
    privateResponse('MUTABLE',a,east,{repositoryArn:arn(west)}), privateResponse('MUTABLE',a,east,{extraField:true}),
    response(receipt(east,'MUTABLE'),mediaType,200,{ETag:a,'Cache-Control':'no-store'}),
  ]) {
    const h = harness({plan:[read(listed(repo())),setting(out)]});
    const before = await h.api.read(signal());
    await assert.rejects(h.api.openEdit(before,signal()),expect('invalid-response'));
    await assert.rejects(h.api.save(before,'IMMUTABLE',signal()),expect('stale'));
    assert.deepEqual(h.calls,['descriptor',describe,'GET']);
  }
  const foreign = structuredClone(descriptor);
  foreign.services[0].account = '123456789012';
  const noScope = harness({model:foreign});
  await assert.rejects(noScope.api.read(signal()),expect('unavailable'));
  assert.deepEqual(noScope.calls,['descriptor']);
});

test('a normal independent change refuses the old edit; only a deliberate fresh Edit selects a new ETag', async () => {
  const nowImmutable = listed(repo(east,'IMMUTABLE'));
  const h = harness({plan:[...opened('MUTABLE'),write('IMMUTABLE',a,refused(412,'StaleRevision')),
    read(nowImmutable),setting(privateResponse('IMMUTABLE',c)),read(nowImmutable),
    write('MUTABLE',c,privateResponse('MUTABLE',d)),read(listed(repo()))]});
  const stale = await open(h);
  await assert.rejects(h.api.save(stale,'IMMUTABLE',signal()),expect('stale-selection'));
  assert.deepEqual(h.calls,['descriptor',describe,'GET',describe,'PUT']);
  await assert.rejects(h.api.save(stale,'IMMUTABLE',signal()),expect('stale'));
  await assert.rejects(h.api.openEdit(stale,signal()),expect('stale'));
  assert.deepEqual(h.calls,['descriptor',describe,'GET',describe,'PUT']);
  const selected = await open(h);
  assert.equal(selected.mode,'IMMUTABLE');
  assert.equal((await h.api.save(selected,'MUTABLE',signal())).mode,'MUTABLE');
  assert.deepEqual(h.calls,['descriptor',describe,'GET',describe,'PUT',describe,'GET',describe,'PUT',describe]);
  assert.equal(h.plan.length,0);
});

test('discard clears the selected revision; opening again requires a new private GET', async () => {
  const immutable = listed(repo(east,'IMMUTABLE'));
  const h = harness({plan:[...opened('MUTABLE'),setting(privateResponse('IMMUTABLE',c)),read(immutable),
    write('MUTABLE',c,privateResponse('MUTABLE',d)),read(listed(repo()))]});
  const selected = await open(h);
  h.api.discard(selected);
  await assert.rejects(h.api.save(selected,'IMMUTABLE',signal()),expect('stale'));
  assert.deepEqual(h.calls,['descriptor',describe,'GET',describe]);
  const reopened = await h.api.openEdit(selected,signal());
  assert.equal(reopened.mode,'IMMUTABLE');
  await assert.rejects(h.api.save(selected,'MUTABLE',signal()),expect('stale'));
  assert.equal((await h.api.save(reopened,'MUTABLE',signal())).mode,'MUTABLE');
  assert.equal(h.plan.length,0);
});

test('native/private denials stay distinct; malformed or ambiguous writes cannot be replayed or called saved', async () => {
  for (const [out,problem] of [
    [refused(403,'AccessDenied'),'denied'],
    [refused(404,'RepositoryNotFound'),'missing'],
    [refused(409,'ReadOnlySetting'),'read-only'],
    [refused(428,'RevisionRequired'),'stale-selection'],
    [refused(400,'InvalidSelection'),'refused'],
    [refused(500,'StorageUnavailable'),'unconfirmed'],
    [refused(412,'UnexpectedRefusal'),'unconfirmed'],
    [privateResponse('IMMUTABLE',a),'unconfirmed'],
    [privateResponse('MUTABLE',b),'unconfirmed'],
    [privateResponse('IMMUTABLE',b,east,{repositoryName:'other/name'}),'unconfirmed'],
    [()=>{throw Error('network response missing')},'unconfirmed'],
  ]) {
    const h = harness({plan:[...opened('MUTABLE'),write('IMMUTABLE',a,out)]});
    const selected = await open(h);
    await assert.rejects(h.api.save(selected,'IMMUTABLE',signal()),expect(problem));
    await assert.rejects(h.api.save(selected,'IMMUTABLE',signal()),expect('stale'));
    assert.deepEqual(h.calls,['descriptor',describe,'GET',describe,'PUT']);
  }
  for (const row of [repo(),repo(east,'IMMUTABLE',{createdAt:date+1}),repo(west,'IMMUTABLE'),
    repo(east,'IMMUTABLE',{imageTagMutabilityExclusionFilters:[]})]) {
    const h = harness({plan:[...opened('MUTABLE'),write('IMMUTABLE',a,privateResponse('IMMUTABLE',b)),read(listed(row))]});
    const selected = await open(h);
    await assert.rejects(h.api.save(selected,'IMMUTABLE',signal()),expect('unconfirmed'));
    assert.deepEqual(h.calls,['descriptor',describe,'GET',describe,'PUT',describe]);
  }
});

test('retired private reads and pending writes cannot act on or publish into a new Region/actor selection', async () => {
  for (const where of ['GET','PUT']) {
    const sent = defer(), wait = defer();
    const delayed = () => {sent.release();return wait.promise;};
    const h = harness({plan:where==='GET'?[read(listed(repo())),setting(delayed)]:[...opened('MUTABLE'),write('IMMUTABLE',a,delayed)]});
    const initial = await h.api.read(signal());
    const selected = where==='PUT'?await h.api.openEdit(initial,signal()):null;
    const pending = where==='GET'?h.api.openEdit(initial,signal()):h.api.save(selected,'IMMUTABLE',signal());
    await sent.promise;
    if (where==='PUT') await assert.rejects(h.api.save(selected,'IMMUTABLE',signal()),expect('busy'));
    h.api.retire();
    const next = harness({region:west,plan:[read(listed(repo(west)))]});
    assert.equal((await next.api.read(signal())).repositoryArn,arn(west));
    wait.release(where==='GET'?privateResponse('MUTABLE',a):privateResponse('IMMUTABLE',b));
    await assert.rejects(pending,expect('stale'));
    assert.deepEqual(h.calls,where==='GET'?['descriptor',describe,'GET']:['descriptor',describe,'GET',describe,'PUT']);
    assert.equal(h.plan.length,0);
  }
});

test('a late response cannot revive a cancelled private selection', async () => {
  const dispatched = defer(), waited = defer(), cancelled = new AbortController();
  const h = harness({plan:[read(listed(repo())),setting(()=>{dispatched.release();return waited.promise;})]});
  const shown = await h.api.read(signal());
  const pending = h.api.openEdit(shown,cancelled.signal);
  await dispatched.promise;
  cancelled.abort();
  waited.release(privateResponse('MUTABLE',a));
  await assert.rejects(pending,{name:'AbortError'});
  await assert.rejects(h.api.save(shown,'IMMUTABLE',signal()),expect('stale'));
  assert.deepEqual(h.calls,['descriptor',describe,'GET']);
});
