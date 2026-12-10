import assert from 'node:assert/strict';
import test from 'node:test';
import {changeInternetGatewayTag,internetGatewayTagFailure,loadInternetGatewayTagSnapshot}
  from '../src/ec2-internet-gateways.mjs';
import {internetGatewayPageOperations} from '../src/ec2-internet-gateway-console.mjs';

const ns='http://ec2.amazonaws.com/doc/2016-11-15/';
const region='us-east-1';
const gateway={id:'igw-'+'1'.repeat(17),managedBy:'ec2',vpc:'vpc-'+'2'.repeat(17)};
const nd=(localName,body=[])=>{
  const children=Array.isArray(body)?body:[];
  return {localName,namespaceURI:ns,nodeType:1,children,
    childNodes:Array.isArray(body)?children:[{nodeType:3,textContent:body}],textContent:typeof body==='string'?body:''};
};
const item=fields=>nd('item',Object.entries(fields).map(([k,v])=>nd(k,v)));
const tags=record=>Object.entries(record).map(([key,value])=>item({key,value}));
const row=(target,record,{managedBy=target.managedBy,vpc=target.vpc}={})=>item({internetGatewayId:target.id,ownerId:'000000000000',
  attachmentSet:vpc?[item({vpcId:vpc,state:'available'})]:[],tagSet:tags(record),simulatorManagedBy:managedBy});
const doc=(action,children)=>({documentElement:nd(action+'Response',[nd('requestId','fixture-id'),...children])});
const described=(...rows)=>doc('DescribeInternetGateways',[nd('internetGatewaySet',rows)]);
const state=(record={},options)=>described(row(gateway,record,options));
const ok=action=>doc(action,[nd('return','true')]);
function transport(...responses) {
  const calls=[];
  return {calls,responses,request:async(path,options)=>{
    assert.ok(responses.length,'never send an additional request');
    calls.push([path,options]);
    return new Response('wire',{status:200,headers:{'Content-Type':'text/xml'}});
  },options:{parse:()=>responses.shift()}};
}
function actions(calls) {
  return calls.map(([path,options])=>{
    assert.equal(path,'/');assert.equal(options.method,'POST');assert.equal(options.redirect,'error');
    assert.equal(options.credentials,'same-origin');assert.equal(options.headers['X-Simulator-Service'],'ec2');
    assert.equal(options.headers['X-Simulator-Region'],region);
    assert.ok(!Object.hasOwn(options.headers,'X-Simulator-Principal'));
    return Object.fromEntries(options.body);
  });
}
const describe={Action:'DescribeInternetGateways',Version:'2016-11-15','InternetGatewayId.1':gateway.id};
const write=(Action,key,value)=>({Action,Version:'2016-11-15','ResourceId.1':gateway.id,'Tag.1.Key':key,'Tag.1.Value':value});

test('the gateway tag editor is advertised only with the native profile and both tag actions',()=>{
  const operations=['DescribeVpcs','DescribeInternetGateways','CreateInternetGateway','DeleteInternetGateway','AttachInternetGateway',
    'DetachInternetGateway','CreateTags','DeleteTags'];
  const ec2={console:true,operations,internetGatewayPageLimit:100,internetGatewayTagMutationProfile:'single-native-internet-gateway',
    internetGatewayLifecycle:operations.filter(op=>op.includes('InternetGateway'))};
  const cap=(overrides={})=>({services:{ec2:{...ec2,...overrides}}});
  assert.equal(internetGatewayPageOperations(cap(),true).tags,true);
  assert.equal(internetGatewayPageOperations(cap(),false).tags,false);
  assert.equal(internetGatewayPageOperations({...cap(),consoleScope:{kind:'instance'}},true).tags,false);
  assert.equal(internetGatewayPageOperations(cap({internetGatewayTagMutationProfile:'single-native-vpc'}),true).tags,false);
  for (const missing of ['CreateTags','DeleteTags','DescribeInternetGateways']) {
    assert.equal(internetGatewayPageOperations(cap({operations:operations.filter(op=>op!==missing)}),true).tags,false,missing);
  }
});

test('one exact gateway readback keeps ordered tags and its attachment, never a partial or foreign row',async()=>{
  const wire=transport(state({Name:'edge',Empty:''}));
  const snapshot=await loadInternetGatewayTagSnapshot(wire.request,region,gateway,wire.options);
  assert.deepEqual(snapshot,{id:gateway.id,managedBy:'ec2',vpc:gateway.vpc,tags:[{key:'Name',value:'edge'},{key:'Empty',value:''}]});
  assert.ok(Object.isFrozen(snapshot)&&Object.isFrozen(snapshot.tags)&&snapshot.tags.every(Object.isFrozen));
  assert.deepEqual(actions(wire.calls),[describe]);
  const other={...gateway,id:'igw-'+'3'.repeat(17)};
  for (const reply of [
    described(),described(row(gateway,{}),row(other,{})),described(row(other,{})),
    state({},{managedBy:'cloudformation'}),state({},{vpc:''}),state({},{vpc:'vpc-'+'4'.repeat(17)}),
    described(item({internetGatewayId:gateway.id,ownerId:'000000000000',attachmentSet:[],
      tagSet:[item({key:'Name',value:'a'}),item({key:'Name',value:'b'})],simulatorManagedBy:'ec2'})),
    doc('DescribeInternetGateways',[nd('internetGatewaySet',[row(gateway,{})]),nd('nextToken','A'.repeat(48))]),
    {...state(),doctype:{}},
  ]) {
    const bad=transport(reply);
    await assert.rejects(loadInternetGatewayTagSnapshot(bad.request,region,gateway,bad.options),/Could not (?:verify|confirm)/);
  }
  for (const target of [{...gateway,managedBy:'cloudformation'},{...gateway,id:'igw-1'},{...gateway,vpc:'vpc-x'},null]) {
    await assert.rejects(loadInternetGatewayTagSnapshot(()=>assert.fail('invalid target crossed transport'),region,target),/Could not verify/);
  }
  await assert.rejects(loadInternetGatewayTagSnapshot(()=>assert.fail('invalid region crossed transport'),region+'\n',gateway),/Could not verify/);
});

// Snapshots are bound to the transport that read them: load through one
// fixture transport, then queue the change replies on that same transport.
async function bound(record,options) {
  const wire=transport(state(record,options));
  const snapshot=await loadInternetGatewayTagSnapshot(wire.request,region,gateway,wire.options);
  wire.calls.length=0;
  return {wire,snapshot,queue:(...replies)=>wire.responses.push(...replies)};
}

test('set and delete send one exact write between a fresh read and a durable readback',async()=>{
  const set=await bound({Name:'edge'});
  set.queue(state({Name:'edge'}),ok('CreateTags'),state({Name:'edge',Team:'ネットワーク'}));
  const after=await changeInternetGatewayTag(set.wire.request,region,gateway,set.snapshot,{kind:'upsert',key:'Team',value:'ネットワーク'},set.wire.options);
  assert.deepEqual(after.tags,[{key:'Name',value:'edge'},{key:'Team',value:'ネットワーク'}]);
  assert.deepEqual(actions(set.wire.calls),[describe,write('CreateTags','Team','ネットワーク'),describe]);
  const removal=await bound({Name:'edge',Team:''});
  removal.queue(state({Name:'edge',Team:''}),ok('DeleteTags'),state({Name:'edge'}));
  const removed=await changeInternetGatewayTag(removal.wire.request,region,gateway,removal.snapshot,{kind:'remove',key:'Team'},removal.wire.options);
  assert.deepEqual(removed.tags,[{key:'Name',value:'edge'}]);
  // The last observed exact value, even an empty one, guards the delete.
  assert.deepEqual(actions(removal.wire.calls),[describe,write('DeleteTags','Team',''),describe]);
  const same=await bound({Name:'edge'});
  same.queue(state({Name:'edge'}));
  const unchanged=await changeInternetGatewayTag(same.wire.request,region,gateway,same.snapshot,{kind:'upsert',key:'Name',value:'edge'},same.wire.options);
  assert.deepEqual(unchanged.tags,[{key:'Name',value:'edge'}]);
  assert.deepEqual(actions(same.wire.calls),[describe]);
  // A follow-up change may use the snapshot returned by the previous one.
  set.wire.calls.length=0;
  set.queue(state({Name:'edge',Team:'ネットワーク'}),ok('CreateTags'),state({Name:'core',Team:'ネットワーク'}));
  assert.deepEqual((await changeInternetGatewayTag(set.wire.request,region,gateway,after,{kind:'upsert',key:'Name',value:'core'},set.wire.options)).tags,
    [{key:'Name',value:'core'},{key:'Team',value:'ネットワーク'}]);
});

test('stale, unbound, unsafe or unconfirmed changes fail closed without claiming success',async()=>{
  const {wire,snapshot}=await bound({Name:'edge'});
  const change={kind:'upsert',key:'Name',value:'core'};
  for (const [label,copy,target,request,next] of [
    ['copied snapshot',{...snapshot},gateway,wire.request,change],
    ['other attachment',snapshot,{...gateway,vpc:''},wire.request,change],
    ['other transport',snapshot,gateway,async()=>assert.fail('another transport'),change],
    ['reserved key',snapshot,gateway,wire.request,{kind:'upsert',key:'aws:Name',value:'x'}],
    ['lone surrogate',snapshot,gateway,wire.request,{kind:'upsert',key:'Name',value:'\ud800'}],
    ['long value',snapshot,gateway,wire.request,{kind:'upsert',key:'Name',value:'x'.repeat(257)}],
    ['absent key',snapshot,gateway,wire.request,{kind:'remove',key:'Missing'}],
    ['delete with value',snapshot,gateway,wire.request,{kind:'remove',key:'Name',value:'edge'}],
  ]) await assert.rejects(changeInternetGatewayTag(request,region,target,copy,next,wire.options),/Could not verify/,label);
  assert.equal(wire.calls.length,0,'a refused change sent a request');
  const replies={
    changed:[{Name:'edge'},[state({Name:'other'})]],
    detached:[{Name:'edge'},[state({Name:'edge'},{vpc:''})]],
    refused:[{Name:'edge'},[state({Name:'edge'}),doc('CreateTags',[nd('return','false')])]],
    lost:[{Name:'edge'},[state({Name:'edge'}),ok('CreateTags'),state({Name:'edge'})]],
    sideEffect:[{Name:'edge',Team:'a'},[state({Name:'edge',Team:'a'}),ok('CreateTags'),state({Name:'core'})]],
    moved:[{Name:'edge'},[state({Name:'edge'}),ok('CreateTags'),state({Name:'core'},{vpc:''})]],
  };
  for (const [name,[record,responses]] of Object.entries(replies)) {
    const fixture=await bound(record);
    fixture.queue(...responses);
    await assert.rejects(changeInternetGatewayTag(fixture.wire.request,region,gateway,fixture.snapshot,change,fixture.wire.options),
      /Could not (?:verify|confirm)/,name);
    assert.equal(fixture.wire.responses.length,0,name+' left replies unread');
  }
  const full={};
  for (let i=0;i<50;i++) full['k'+String(i).padStart(2,'0')]='v';
  const crowded=await bound(full);
  crowded.queue(state(full));
  const error=await changeInternetGatewayTag(crowded.wire.request,region,gateway,crowded.snapshot,{kind:'upsert',key:'New',value:'v'},crowded.wire.options)
    .catch(error=>error);
  assert.equal(internetGatewayTagFailure(error),'tag-limit');
  assert.deepEqual(actions(crowded.wire.calls),[describe]);
});

test('only stable failure categories reach the panel, never server text',()=>{
  assert.equal(internetGatewayTagFailure(new Error('403: Internet gateway request failed.')),'denied');
  assert.equal(internetGatewayTagFailure(new Error('UnauthorizedOperation: denied by policy')),'denied');
  assert.equal(internetGatewayTagFailure(new Error('Sign in to continue.')),'denied');
  for (const message of ['UnsupportedOperation: stack owned','InvalidInternetGatewayID.NotFound: gone','<script>','']) {
    assert.equal(internetGatewayTagFailure(new Error(message)),'unconfirmed',message);
  }
  assert.equal(internetGatewayTagFailure(undefined),'unconfirmed');
});
