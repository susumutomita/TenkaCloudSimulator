import assert from 'node:assert/strict';
import test from 'node:test';
import {KINESIS_DATA_STREAMS_PRODUCT, kinesisDataStreamsAlias, kinesisDataStreamsAvailable, kinesisDataStreamsClient,
  kinesisDataStreamsHref, kinesisDataStreamsNativeDescriptor, kinesisDataStreamsReadSequence, kinesisDataStreamsRoute} from '../src/kinesis-data-streams.mjs';

const east = 'us-east-1', west = 'us-west-2';
const origin = 'http://127.0.0.1:5300', principal = 'simulator-admin', account = '000000000000';
const descriptorPath = '/_simulator/v1/catalog/aws', media = 'application/x-amz-json-1.1';
const target = operation => `Kinesis_20131202.${operation}`;
const title = 'Amazon Kinesis Data Streams';
const member = (name, type, min, max) => ({name, type, min, max});
const arn = (region, name) => `arn:aws:kinesis:${region}:${account}:stream/${name}`;

// Mirrors the retained local descriptor projection, not real AWS endpoint
// discovery or a claim that the request mocks operate a native store.
function fixture(region = east) {
  const kinesis = {model:'kinesis', title, account, serviceId:'Kinesis', protocol:'json', jsonVersion:'1.1',
    apiVersion:'2013-12-02', signingName:'kinesis', iamPrefix:'kinesis', targetPrefix:'Kinesis_20131202',
    operations:['CreateStream','DecreaseStreamRetentionPeriod','DeleteStream','DescribeStreamSummary','IncreaseStreamRetentionPeriod',
      'ListStreams','ListTagsForResource','StartStreamEncryption','StopStreamEncryption','TagResource','UntagResource','UpdateStreamMode'],
    source:{package:'botocore', version:'1.41.6', file:'botocore/data/kinesis/2013-12-02/service-2.json',
      sha256:'2e9f91e8dc0c6e110dd2190744b408703572db7e5e806061661d7b10f6400d91'},
    resources:[{kind:'stream', limit:50, nameWire:'StreamName', arnWire:'StreamARN', operations:{
      list:{name:'ListStreams', method:'POST', uri:'/', items:'StreamSummaries', itemName:'StreamName', itemArn:'StreamARN',
        inputToken:'NextToken', outputToken:'NextToken', members:[member('ExclusiveStartStreamName','string',1,128),
          member('Limit','integer',1,10000),member('NextToken','string',1,1048576)]},
      read:{name:'DescribeStreamSummary', method:'POST', uri:'/', wrapper:'StreamDescriptionSummary', lookup:'StreamName', lookupKey:'name',
        members:[member('StreamARN','string',1,2048),member('StreamName','string',1,128)]},
    }}]};
  const video = {model:'kinesisvideo', title:'Amazon Kinesis Video Streams', serviceId:'Kinesis Video', protocol:'rest-json', operations:15};
  const firehose = {model:'firehose', title:'Amazon Data Firehose', serviceId:'Firehose', protocol:'json', operations:6};
  const catalog = {descriptors:descriptorPath, services:[video,{model:kinesis.model,title,serviceId:kinesis.serviceId,protocol:kinesis.protocol,
    operations:kinesis.operations.length},firehose]};
  const capabilities = {identitySelection:true, principal:'', regions:[east,west,'ap-northeast-1','eu-west-1'], services:{catalog}};
  return {capabilities, authenticationRequired:true, region, principal, origin, descriptor:{services:[video,kinesis,firehose]}, kinesis, catalog};
}
function row(region, name, StreamMode='PROVISIONED') {
  return {StreamName:name, StreamARN:arn(region,name), StreamModeDetails:{StreamMode}, StreamStatus:'ACTIVE', StreamCreationTimestamp:123};
}
function page(rows,next) {
  return {StreamNames:rows.map(x=>x.StreamName), StreamSummaries:rows, HasMoreStreams:next!==undefined, ...(next!==undefined&&{NextToken:next})};
}
function description(region,name) {
  return {StreamDescriptionSummary:{...row(region,name,'ON_DEMAND'), RetentionPeriodHours:72, EncryptionType:'KMS',
    EnhancedMonitoring:[{ShardLevelMetrics:[]}], OpenShardCount:4, KeyId:'alias/saved-metadata', ConsumerCount:0}};
}
const batch = (region, start, count) => Array.from({length:count},(_,i)=>row(region,'stream-'+String(i+start).padStart(2,'0')));
const resp = (value, type=media, status=200) => new Response(JSON.stringify(value), {status,headers:{'Content-Type':type}});
function deferred() { let resolve; const promise = new Promise(done=>{resolve=done;}); return {promise,resolve}; }
function mock(options, route) {
  const calls=[];
  const request = async (path,init) => {
    assert.equal(init.credentials,'same-origin');assert.equal(init.redirect,'error');assert.equal(init.cache,'no-store');
    assert.ok(init.signal instanceof AbortSignal);
    if (path===descriptorPath) {
      assert.equal(init.method,'GET');assert.equal(init.headers,undefined);assert.equal(init.body,undefined);
      calls.push('descriptor');return resp(options.descriptor,'application/json; charset=utf-8');
    }
    assert.equal(path,'/');assert.equal(init.method,'POST');
    assert.deepEqual(Object.keys(init.headers).sort(),['Content-Type','X-Amz-Target','X-Simulator-Region']);
    assert.equal(init.headers['Content-Type'],media);
    assert.equal(init.headers['X-Simulator-Region'],options.region);
    const operation = init.headers['X-Amz-Target'];
    assert.ok(['ListStreams','DescribeStreamSummary'].some(op=>operation===target(op)),'no other native operations');
    const input = JSON.parse(init.body);
    calls.push([operation,input]);
    return route(operation,input,init.signal);
  };
  const api=kinesisDataStreamsClient({...options,request});
  assert.ok(api);
  return {api,calls};
}

test('one Analytics product, closed exact aliases and an explicit regional route',()=>{
  assert.deepEqual(KINESIS_DATA_STREAMS_PRODUCT, {id:'kinesis',label:title,category:'analytics'});
  for(const alias of ['Kinesis','  Aｍazon Kinesis Data Streams  ','AWS Kinesis','Kinesis Data Stream','kds','キネシス','Kinesis データストリーム'])
    assert.equal(kinesisDataStreamsAlias(alias),true,alias);
  for(const alias of ['',null,'Streams','Data Firehose','Kinesis Firehose','Kinesis Video Streams','Kinesis Data Analytics','Kinesis runtime'])
    assert.equal(kinesisDataStreamsAlias(alias),false,alias);
  for(const region of fixture().capabilities.regions) {
    const hash=`#/kinesis?region=${region}`;
    assert.equal(kinesisDataStreamsHref(region),hash);assert.deepEqual(kinesisDataStreamsRoute(hash),{region});
  }
  assert.equal(kinesisDataStreamsHref('aws-global'),null);
  for(const hash of ['#/kinesis','#/kinesis?region=','#/kinesis?region=not-real','#/kinesis?region=us-east-1&region=us-east-1',
    '#/kinesis?region=us-west-2&stream=name','#/kinesis?region=us-west-2&','#/kinesis?region=%75s-west-2','#/kinesis/video-streams?region=us-east-1'])
    assert.equal(kinesisDataStreamsRoute(hash),null,hash);
  for(const hash of ['#/catalog?service=kinesis','#/firehose','#/kinesisvideo?region=us-east-1','#/home',42])
    assert.equal(kinesisDataStreamsRoute(hash),undefined,hash);
});

test('visibility requires advertised native model in a normal authenticated numeric-loopback owner context', ()=>{
  const admitted=f=>kinesisDataStreamsAvailable(f.capabilities,f.authenticationRequired,f.region,f.principal,f.origin);
  for(const local of [origin,'http://[::1]:5300','https://127.0.0.1']) assert.equal(admitted({...fixture(),origin:local}),true);
  const explicit=fixture();explicit.capabilities.principal=principal;assert.equal(admitted(explicit),true);
  for(const change of [
    f=>{f.authenticationRequired=false;}, f=>{f.origin='https://example.test';}, f=>{f.origin='http://localhost:5300';},
    f=>{f.origin='http://127.1:5300';}, f=>{f.origin='http://local@127.0.0.1:5300';}, f=>{f.origin='http://127.0.0.1:5300/';},
    f=>{f.principal='fixture-participant';}, f=>{f.capabilities.principal='fixture-participant';}, f=>{f.capabilities.identitySelection=false;},
    f=>{f.capabilities.consoleScope={region:east};}, f=>{f.region='us-east-2';f.capabilities.regions.push(f.region);},
    f=>{f.capabilities.regions=[west];}, f=>{f.catalog.descriptors='/other';}, f=>{f.catalog.services.splice(1,1);},
    f=>{f.catalog.services.push(f.catalog.services[1]);}, f=>{f.catalog.services[1].title='Kinesis';},
    f=>{f.catalog.services[1].serviceId='Firehose';}, f=>{f.catalog.services[1].operations=1;},
  ]) {
    const f=fixture();change(f);assert.equal(admitted(f),false,String(change));
    assert.equal(kinesisDataStreamsClient({...f,request(){assert.fail('unavailable must not request');}}),null);
  }
});

test('checks the exact pinned JSON 1.1 descriptor, distinct from sibling models', async ()=>{
  const f=fixture();assert.deepEqual(kinesisDataStreamsNativeDescriptor(f.descriptor,f.capabilities),{account});
  for(const change of [
    f=>{f.descriptor.services.push(f.kinesis);}, f=>{f.kinesis.model='firehose';}, f=>{f.kinesis.global=true;},
    f=>{f.kinesis.account='00000000000\n';}, f=>{f.kinesis.source.sha256='0'.repeat(64);}, f=>{f.kinesis.source.version='1.41.7';},
    f=>{f.kinesis.source.file='botocore/data/kinesisvideo/2017-09-30/service-2.json';}, f=>{f.kinesis.targetPrefix='Firehose_20150804';},
    f=>{f.kinesis.operations[3]='ListStreams';}, f=>{f.kinesis.operations.pop();}, f=>{f.kinesis.protocol='rest-json';},
    f=>{f.kinesis.resources.push(f.kinesis.resources[0]);}, f=>{f.kinesis.resources[0].limit=51;},
    f=>{f.kinesis.resources[0].operations.list.items='StreamInfoList';}, f=>{f.kinesis.resources[0].operations.list.inputToken='ExclusiveStartStreamName';},
    f=>{f.kinesis.resources[0].operations.list.fixed={Limit:1};}, f=>{f.kinesis.resources[0].operations.list.members[1].location='querystring';},
    f=>{f.kinesis.resources[0].operations.read.wrapper='StreamInfo';}, f=>{f.kinesis.resources[0].operations.read.lookupKey='arn';},
    f=>{f.kinesis.resources[0].operations.read.members[0].name='StreamName';},
  ]) {
    const rejected=fixture();change(rejected);assert.equal(kinesisDataStreamsNativeDescriptor(rejected.descriptor,rejected.capabilities),null,String(change));
    const {api,calls}=mock(rejected,()=>assert.fail('wrong descriptor must not call native API'));
    await assert.rejects(api.list(),/not available/);assert.deepEqual(calls,['descriptor']);
  }
});

test('records require the four native operations advertised together on the pinned regional descriptor',async()=>{
  const operations=['ListShards','GetShardIterator','GetRecords','PutRecord'];
  for(const missing of [null,...operations]) {
    const f=fixture();
    f.kinesis.operations.push(...operations.filter(name=>name!==missing));
    f.catalog.services[1].operations=f.kinesis.operations.length;
    const expected=missing===null?{records:true}:{};
    assert.deepEqual(kinesisDataStreamsNativeDescriptor(f.descriptor,f.capabilities),{account,...expected});
    const {api,calls}=mock(f,()=>resp(page([])));
    assert.deepEqual(await api.list(),{rows:[],truncated:false,...expected});
    assert.deepEqual(calls,['descriptor',[target('ListStreams'),{Limit:25}]]);
  }
});

test('uses the two native JSON operations with exact issued ARN and only saved projection', async ()=>{
  const options=fixture(west), name='Same.environment-1';
  const {api,calls}=mock(options,(operation,input)=>{
    if(operation===target('ListStreams')){assert.deepEqual(input,{Limit:25});return resp(page([row(west,name)]));}
    assert.deepEqual(input,{StreamARN:arn(west,name)});return resp(description(west,name),media+'; charset=utf-8');
  });
  const inventory=await api.list();
  assert.deepEqual(inventory,{rows:[{arn:arn(west,name),name,capacityMode:'PROVISIONED',createdAtSeconds:123}],truncated:false});
  assert.ok(Object.isFrozen(inventory) && Object.isFrozen(inventory.rows) && Object.isFrozen(inventory.rows[0]));
  await assert.rejects(api.open({...inventory.rows[0]}),/no longer current/);
  await assert.rejects(api.open({arn:arn(east,name),name}),/no longer current/);
  assert.deepEqual(calls,['descriptor',[target('ListStreams'),{Limit:25}]]);
  const detail=await api.open(inventory.rows[0]);assert.ok(Object.isFrozen(detail));
  assert.deepEqual(detail,{arn:arn(west,name),name,capacityMode:'ON_DEMAND',createdAtSeconds:123,retentionHours:72,encryptionType:'KMS'});
  assert.deepEqual(calls,['descriptor',[target('ListStreams'),{Limit:25}],[target('DescribeStreamSummary'),{StreamARN:arn(west,name)}]]);
  const next=await api.list();assert.equal(next.rows[0].arn,inventory.rows[0].arn);
  assert.notEqual(next.rows[0],inventory.rows[0]);await assert.rejects(api.open(inventory.rows[0]),/no longer current/);
  assert.equal(calls.filter(value=>value==='descriptor').length,1);
});

test('two bounded pages: 25+1 complete versus 25+25 with a remaining token',async()=>{
  for(const {second,truncated} of [{second:page(batch(east,25,1)),truncated:false},
    {second:page(batch(east,25,25)),truncated:false},{second:page(batch(east,25,25),'unconsumed-native-cursor'),truncated:true}]) {
    const {api,calls}=mock(fixture(),(operation,input)=>{
      assert.equal(operation,target('ListStreams'));
      return resp(input.NextToken?second:page(batch(east,0,25),'opaque-native-cursor'));
    });
    const inventory=await api.list();assert.equal(inventory.truncated,truncated);
    assert.equal(inventory.rows.length,25+second.StreamNames.length);
    assert.deepEqual(calls,['descriptor',[target('ListStreams'),{Limit:25}],
      [target('ListStreams'),{Limit:25,NextToken:'opaque-native-cursor'}]]);
  }
});

test('malformed or ambiguous inventories and wrong responses never admit a selection',async()=>{
  const first=batch(east,0,25), fresh=()=>page([row(east,'stored')]);
  const badInv=[page([row(west,'stored')]),page([row(east,'stored\n')]),page([row(east,'stored','new-mode')]),
    page([{...row(east,'stored'),StreamCreationTimestamp:'123'}]),
    page([row(east,'stored'),row(east,'stored')]),page(batch(east,0,26)),page([row(east,'stored')],'short'),
    {...fresh(),StreamNames:['wrong']},{...fresh(),StreamSummaries:null},{...fresh(),NextToken:'false-token'},
    {...fresh(),HasMoreStreams:true},{...fresh(),HasMoreStreams:'false'},page(first,'x'.repeat(4097))];
  for(const invalid of badInv) {
    const {api,calls}=mock(fixture(),()=>resp(invalid));await assert.rejects(api.list(),/Invalid Kinesis/);
    await assert.rejects(api.open({arn:arn(east,'stored'),name:'stored'}),/no longer current/);assert.equal(calls.length,2);
  }
  for(const badSecond of [page([first[0]]),page([]),page(batch(east,25,25),'repeat')]){
    const {api}=mock(fixture(),(_,input)=>resp(input.NextToken?badSecond:page(first,'repeat')));
    await assert.rejects(api.list(),/Invalid Kinesis/);
  }
  for(const [type,status] of [['application/json',200],[media,403]]) {
    const {api}=mock(fixture(),()=>resp(fresh(),type,status));await assert.rejects(api.list(),/Invalid Kinesis|read was refused/);
  }
  const {api}=mock(fixture(),()=>resp(page([])));assert.deepEqual(await api.list(),{rows:[],truncated:false});
});

test('wrong or damaged exact detail cannot render as the selected configuration',async()=>{
  for(const corrupt of [v=>delete v.StreamDescriptionSummary, v=>{v.StreamDescriptionSummary.StreamARN=arn(west,'stored');},
    v=>{v.StreamDescriptionSummary=row(east,'unrelated');}, v=>{v.StreamDescriptionSummary.StreamARN=v.StreamDescriptionSummary.StreamARN.replace(account,'111111111111');}, v=>{v.StreamDescriptionSummary.RetentionPeriodHours='72';},
    v=>{v.StreamDescriptionSummary.EncryptionType='unknown';}]) {
    const {api}=mock(fixture(),operation=>{
      if(operation===target('ListStreams'))return resp(page([row(east,'stored')]));
      const value=description(east,'stored');corrupt(value);return resp(value);
    });
    const {rows}=await api.list();await assert.rejects(api.open(rows[0]),/Invalid Kinesis/);
  }
  const {api}=mock(fixture(),operation=>{
    if(operation===target('ListStreams'))return resp(page([row(east,'stored')]));
    const value=description(east,'stored');value.StreamDescriptionSummary.StreamCreationTimestamp+=1;return resp(value);
  });
  const {rows}=await api.list();await assert.rejects(api.open(rows[0]),/no longer current/);
});

test('new inventory/detail generations and cancellation retire held responses',async()=>{
  const firstList=deferred(), arrivedList=deferred(), firstDetail=deferred(), arrivedDetail=deferred();
  let lists=0,details=0;
  const {api}=mock(fixture(),(operation,input)=>{
    if(operation===target('ListStreams')){
      if(!lists++){arrivedList.resolve();return firstList.promise;}
      return resp(page([row(east,'selected'),row(east,'replacement')]));
    }
    if(!details++){arrivedDetail.resolve();return firstDetail.promise;}
    const name=input.StreamARN.split('/')[1];return resp(description(east,name));
  });
  const prior=api.list();await arrivedList.promise;
  const {rows}=await api.list();firstList.resolve(resp(page([row(east,'old')])));
  await assert.rejects(prior,/no longer current/);
  const pending=api.open(rows[0]);await arrivedDetail.promise;
  assert.equal((await api.open(rows[1])).name,'replacement');firstDetail.resolve(resp(description(east,'selected')));
  await assert.rejects(pending,/no longer current/);

  const sequence=kinesisDataStreamsReadSequence();
  const holder=deferred(),arrived=deferred();
  const other=mock(fixture(west),operation=>{
    if(operation===target('ListStreams'))return resp(page([row(west,'west')]));
    arrived.resolve();return holder.promise;
  }).api;
  const westList=await other.list();const old=sequence.begin();
  const held=other.open(westList.rows[0],old.signal);await arrived.promise;
  const current=sequence.begin();assert.equal(old.active(),false);assert.equal(current.active(),true);
  holder.resolve(resp(description(west,'west')));await assert.rejects(held,{name:'AbortError'});
  sequence.cancel();assert.equal(current.active(),false);
});
