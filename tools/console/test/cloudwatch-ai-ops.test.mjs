import assert from 'node:assert/strict';
import {test} from 'node:test';
import {cloudWatchAIOpsAvailable, cloudWatchAIOpsClient, cloudWatchAIOpsLegacyCatalogRoute, cloudWatchAIOpsNativeDescriptor,
  cloudWatchAIOpsReadSequence, cloudWatchAIOpsRoute} from '../src/cloudwatch-ai-ops.mjs';

const path = '/_simulator/v1/catalog/aws', collection = '/investigationGroups';
const region = 'us-west-2', account = '000000000000';
const browser = {authenticationRequired:true, principal:'simulator-admin', origin:'http://127.0.0.1:8080'};
const entry = {model:'aiops', title:'Amazon CloudWatch investigations', serviceId:'AIOps', protocol:'rest-json', operations:11};
const capabilities = {regions:[region], principal:'', identitySelection:true, services:{catalog:{descriptors:path, services:[entry]}}};
const commands = ['ListInvestigationGroups', 'GetInvestigationGroup'];
const descriptor = {services:[{...entry, account, apiVersion:'2018-05-10', signingName:'aiops', iamPrefix:'aiops', operations:commands,
  source:{package:'botocore', version:'1.41.6', sha256:'b0dcb453c8443f0799c1e6c87719499268650d2ad9bd163c9757db298e9fe245'},
  resources:[{kind:'investigationGroup', arnWire:'arn', nameWire:'name', limit:1, operations:{
    list:{name:commands[0], method:'GET', uri:collection, items:'investigationGroups', itemArn:'arn', itemName:'name',
      inputToken:'nextToken', outputToken:'nextToken'},
    read:{name:commands[1], method:'GET', uri:collection+'/{identifier}', lookup:'identifier', lookupKey:'name',
      members:[{name:'identifier', location:'uri', locationName:'identifier', type:'string', required:true}]},
  }}],
}]};
const group = {name:'Configured West group', arn:`arn:aws:aiops:${region}:${account}:investigation-group/Qx4o3AV8mgWz12G8`};
const nativeGet = collection+'/'+encodeURIComponent(group.arn);
const reply = (value, status=200) => new Response(JSON.stringify(value), {status,headers:{'Content-Type':'application/json'}});
const signal = () => new AbortController().signal;

function client(backend) {
  const calls = [];
  const api = cloudWatchAIOpsClient({capabilities, region, ...browser, request:async (url, options) => {
    assert.equal(options.method, 'GET');assert.equal(options.body, undefined);
    assert.equal(options.redirect, 'error');assert.equal(options.credentials, 'same-origin');assert.equal(options.cache, 'no-store');
    assert.deepEqual(options.headers, url === path ? {} : {'X-Simulator-Service':'aiops', 'X-Simulator-Region':region});
    calls.push(url);
    if (url === path) return reply(descriptor);
    return backend(url);
  }});
  return {calls, api};
}

test('AI Operations discovery requires exact AIOps metadata and the signed-in, selected local owner', () => {
  assert.equal(cloudWatchAIOpsAvailable(capabilities, region, browser), true);
  for (const context of [{authenticationRequired:false}, {principal:'participant'}, {origin:'https://example.test'},
    {origin:'http://localhost:8080'}, {origin:'http://127.0.0.1.example.test:8080'}])
    assert.equal(cloudWatchAIOpsAvailable(capabilities, region, {...browser,...context}), false);
  for (const caps of [{...capabilities, principal:'participant'}, {...capabilities, identitySelection:false},
    {...capabilities, consoleScope:{parameterName:'/one'}}, {...capabilities, regions:{}},
    {...capabilities, regions:['us-east-1']}, {...capabilities, services:{catalog:{descriptors:path,services:[entry,entry]}}}])
    assert.equal(cloudWatchAIOpsAvailable(caps, region, browser), false);
  assert.equal(cloudWatchAIOpsClient({request:assert.fail, capabilities, region}), null);
});

test('only the reviewed regional native List and Get descriptor can back this child', () => {
  assert.deepEqual(cloudWatchAIOpsNativeDescriptor(descriptor), {account});
  for (const mutate of [d=>d.services[0].operations.pop(), d=>d.services[0].global=true,
    d=>d.services[0].source.sha256='different', d=>d.services[0].resources[0].limit=2,
    d=>d.services[0].resources[0].operations.read.method='POST', d=>d.services[0].resources[0].operations.list.uri='/other']) {
    const changed = structuredClone(descriptor); mutate(changed);
    assert.equal(cloudWatchAIOpsNativeDescriptor(changed), null);
  }
});

test('native list shape, exact selected ARN, saved settings and real empty inventory only', async () => {
  const empty = client(url => {assert.equal(url,collection);return reply({investigationGroups:[]});});
  assert.deepEqual(await empty.api.list(signal()), []);
  const configured = client(url => url===collection ? reply({investigationGroups:[group]}) : reply({...group,
    retentionInDays:14, isCloudTrailEventHistoryEnabled:false, encryptionConfiguration:{type:'AWS_OWNED_KEY'},
    roleArn:`arn:aws:iam::${account}:role/investigations`, crossAccountConfigurations:[{ignored:true}], investigationState:'RUNNING'}));
  const [listed] = await configured.api.list(signal());
  assert.deepEqual(listed, group);
  await assert.rejects(configured.api.open({...listed},signal()), {name:'AbortError'});
  assert.deepEqual(await configured.api.open(listed,signal()), {...group, retention:14, history:false,
    encryption:'AWS_OWNED_KEY', kmsKeyId:undefined, roleArn:`arn:aws:iam::${account}:role/investigations`});
  assert.deepEqual(configured.calls,[path,collection,nativeGet]);
});

test('reject partial, unrelated or switched native rows; do not turn a refusal into an empty list', async () => {
  for (const data of [{investigationGroups:[group],nextToken:'more'}, {investigationGroups:[group,group]},
    {investigationGroups:[{...group,arn:group.arn.replace(region,'us-east-1')}]}, {investigationGroups:[{...group,arn:group.arn.replace(account,'123456789012')}]},
    {investigationGroups:[{...group,arn:group.arn+'\n'}]}])
    await assert.rejects(client(()=>reply(data)).api.list(signal()), /Invalid AI Operations configuration/);
  await assert.rejects(client(()=>reply({message:'native denial'},403)).api.list(signal()), /403/);
  const swapped = client(url=>url===collection?reply({investigationGroups:[group]}):reply({...group,name:'replacement'}));
  await assert.rejects(swapped.api.open((await swapped.api.list(signal()))[0],signal()), /Invalid AI Operations configuration/);
});

test('retired and superseded reads cannot resurrect a previous selection', async () => {
  let completeDetail;
  const delayed = client(url => url === nativeGet ? new Promise(resolve=>{completeDetail=()=>resolve(reply(group));}) : reply({investigationGroups:[group]}));
  const sequence = cloudWatchAIOpsReadSequence(), listing = sequence.begin();
  const [prior] = await delayed.api.list(listing.signal);
  const detail=sequence.begin(), promise=delayed.api.open(prior,detail.signal);
  assert.equal(typeof completeDetail,'function');
  const refreshed=sequence.begin();await delayed.api.list(refreshed.signal);
  completeDetail();await assert.rejects(promise,{name:'AbortError'});
  await assert.rejects(delayed.api.open(prior,refreshed.signal),{name:'AbortError'});
  assert.equal(detail.current(),false);
  sequence.cancel();assert.equal(refreshed.current(),false);
  assert.deepEqual(delayed.calls,[path,collection,nativeGet,collection]);
});

test('the exact old AIOps catalog bookmark retains its explicit or default Region without capturing other models', () => {
  assert.deepEqual(cloudWatchAIOpsLegacyCatalogRoute('#/catalog?service=aiops&region=us-west-2'),{region:'us-west-2'});
  assert.deepEqual(cloudWatchAIOpsLegacyCatalogRoute('#/catalog?region=eu-west-1&service=aiops'),{region:'eu-west-1'});
  assert.deepEqual(cloudWatchAIOpsLegacyCatalogRoute('#/catalog?service=aiops'),{region:'us-east-1'});
  assert.deepEqual(cloudWatchAIOpsLegacyCatalogRoute('#/catalog?service=%61iops&region=us%2Dwest-2'),{region:'us-west-2'});
  for (const hash of ['#/catalog?region=global&service=aiops','#/catalog?service=aiops&region=',
    '#/catalog?service=account&service=aiops','#/catalog?service=aiops&service=aiops',
    '#/catalog?region=us-west-2&region=us-east-1&service=aiops','#/catalog?service=aiops&resource=unknown',
    '#/catalog/?service=aiops','#/catalog/groups?region=us-west-2&service=aiops'])
    assert.equal(cloudWatchAIOpsLegacyCatalogRoute(hash),null,hash);
  for(const hash of ['#/catalog','#/catalog?service=imagebuilder','#/cloudwatch-ai-operations?region=us-east-1',
    '#/catalog/?service=account','#/catalog?service=aiops-config','#/catalog?service=AIOps','#/catalog?pane=service%3Daiops',
    '#/catalogue?service=aiops','#/home?service=aiops'])
    assert.equal(cloudWatchAIOpsLegacyCatalogRoute(hash),undefined,hash);
});

test('the dedicated AIOps route accepts one canonical Region or an exact bare default alias', () => {
  const route='#/cloudwatch-ai-operations';
  assert.deepEqual(cloudWatchAIOpsRoute(route),{region:'us-east-1'});
  assert.deepEqual(cloudWatchAIOpsRoute(route+'/'),{region:'us-east-1'});
  for (const region of ['us-east-1','us-west-2','ap-northeast-1','eu-west-1'])
    assert.deepEqual(cloudWatchAIOpsRoute(route+'?region='+region),{region});
  for (const suffix of ['?region=us-west-2&region=us-east-1','?region=us-west-2&pane=configuration',
    '?region=us-central-1','?region=','?REGION=us-west-2','?region=us%2Dwest-2','?region=us-west-2&',
    '?','/?region=us-east-1','/groups?region=us-west-2'])
    assert.equal(cloudWatchAIOpsRoute(route+suffix),null,suffix);
  for (const hash of [undefined,'#/cloudwatch?region=us-west-2','#/aiops','#/catalog?region=us-west-2&service=aiops'])
    assert.equal(cloudWatchAIOpsRoute(hash),undefined,hash);
});
