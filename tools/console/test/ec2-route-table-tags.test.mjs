import assert from 'node:assert/strict';
import test from 'node:test';
import {changeRouteTableTag,loadRouteTableTagSnapshot,routeTableTagFailure,routeTableTagTarget,routeTableTagsAvailable}
  from '../src/ec2-route-table-tags.mjs';

const ns='http://ec2.amazonaws.com/doc/2016-11-15/';
const region='us-east-1';
const vpc={id:'vpc-'+'2'.repeat(17),managedBy:'ec2',cidr:'10.0.0.0/16'};
const table={id:'rtb-'+'1'.repeat(17),vpc:vpc.id};
const target=Object.freeze({id:table.id,vpc:vpc.id,managedBy:'ec2'});
const nd=(localName,body=[])=>{
  const children=Array.isArray(body)?body:[];
  return {localName,namespaceURI:ns,nodeType:1,children,
    childNodes:Array.isArray(body)?children:[{nodeType:3,textContent:body}],textContent:typeof body==='string'?body:''};
};
const item=fields=>nd('item',Object.entries(fields).map(([k,v])=>nd(k,v)));
const tagSet=record=>Object.entries(record).map(([key,value])=>item({key,value}));
const local=item({destinationCidrBlock:'10.0.0.0/16',gatewayId:'local',origin:'CreateRouteTable',state:'active'});
const row=(record,{main=false,vpcId=vpc.id}={})=>item({routeTableId:table.id,vpcId,ownerId:'000000000000',routeSet:[local],
  associationSet:main?[item({routeTableAssociationId:'rtbassoc-'+'3'.repeat(17),routeTableId:table.id,main:'true'})]:[],
  tagSet:tagSet(record)});
const doc=(action,children)=>({documentElement:nd(action+'Response',[nd('requestId','fixture-id'),...children])});
const state=(record={},options)=>doc('DescribeRouteTables',[nd('routeTableSet',[row(record,options)])]);
const ok=action=>doc(action,[nd('return','true')]);
// The module's own refusal; the fixture's refusal of an unexpected request
// has a different message and does not satisfy it.
const unverified=error=>error?.message==='Could not verify the saved tags for this route table.'&&
  routeTableTagFailure(error)==='unconfirmed';
// A request beyond the queued replies is recorded before it is refused, so a
// comparison of the sent actions also catches it.
function transport(...responses) {
  const calls=[];
  return {calls,request:async(path,options)=>{
    calls.push([path,options]);
    assert.ok(responses.length,'never send an additional request');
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
const describe={Action:'DescribeRouteTables',Version:'2016-11-15','RouteTableId.1':table.id};
const write=(Action,key,value)=>({Action,Version:'2016-11-15','ResourceId.1':table.id,'Tag.1.Key':key,'Tag.1.Value':value});
const operations=['DescribeVpcs','DescribeSubnets','DescribeRouteTables','CreateRouteTable','DeleteRouteTable','AssociateRouteTable',
  'DisassociateRouteTable','CreateTags','DeleteTags'];
const cap=extra=>({services:{ec2:{console:true,operations,routeTableReadback:'DescribeRouteTables',
  routeTableLifecycle:['DescribeRouteTables','CreateRouteTable','DeleteRouteTable'],
  routeTableAssociationLifecycle:['DescribeRouteTables','DescribeSubnets','AssociateRouteTable','DisassociateRouteTable'],
  routeTableTagMutationProfile:'single-native-custom-route-table',...extra}}});

test('route table tags are offered only with the native custom-table profile and both tag actions',()=>{
  assert.equal(routeTableTagsAvailable(cap(),true),true);
  assert.equal(routeTableTagsAvailable(cap({routeTableTagMutationProfile:'single-native-internet-gateway'}),true),false);
  assert.equal(routeTableTagsAvailable(cap({operations:operations.filter(id=>id!=='DeleteTags')}),true),false);
  assert.equal(routeTableTagsAvailable(cap(),false),false);
});

test('only a custom table read under a confirmed EC2-managed VPC becomes an editable target',()=>{
  assert.deepEqual(routeTableTagTarget(table,vpc,'no'),target);
  assert.equal(routeTableTagTarget(table,vpc,'yes'),null);
  assert.equal(routeTableTagTarget(table,vpc,'unknown'),null);
  assert.equal(routeTableTagTarget(table,{...vpc,managedBy:'cloudformation'},'no'),null);
  assert.equal(routeTableTagTarget(table,{...vpc,id:'vpc-'+'9'.repeat(17)},'no'),null);
  assert.equal(routeTableTagTarget({...table,mainAssociation:{id:'rtbassoc-'+'3'.repeat(17)}},vpc,'no'),null);
});

test('an upsert reads, sends one exact CreateTags and confirms the saved tag and the untouched others',async()=>{
  const wire=transport(state({Keep:'same'}),state({Keep:'same'}),ok('CreateTags'),state({Keep:'same',Name:'研修 & <public>'}));
  const snapshot=await loadRouteTableTagSnapshot(wire.request,region,target,wire.options);
  assert.deepEqual(snapshot.tags,[{key:'Keep',value:'same'}]);
  const saved=await changeRouteTableTag(wire.request,region,target,snapshot,{kind:'upsert',key:'Name',value:'研修 & <public>'},wire.options);
  assert.deepEqual(saved.tags,[{key:'Keep',value:'same'},{key:'Name',value:'研修 & <public>'}]);
  assert.deepEqual(actions(wire.calls),[describe,describe,write('CreateTags','Name','研修 & <public>'),describe]);
});

test('a removal names the last observed exact value, including an empty one',async()=>{
  const wire=transport(state({Name:''}),state({Name:''}),ok('DeleteTags'),state({}));
  const snapshot=await loadRouteTableTagSnapshot(wire.request,region,target,wire.options);
  const saved=await changeRouteTableTag(wire.request,region,target,snapshot,{kind:'remove',key:'Name'},wire.options);
  assert.deepEqual(saved.tags,[]);
  assert.deepEqual(actions(wire.calls),[describe,describe,write('DeleteTags','Name','')]
    .concat([describe]));
});

test('a stale value, a table that became main or moved VPC, and an unchanged upsert send no tag write',async()=>{
  for (const fresh of [state({Name:'newer'}),state({},{main:true}),state({},{vpcId:'vpc-'+'9'.repeat(17)})]) {
    const wire=transport(state({}),fresh);
    const snapshot=await loadRouteTableTagSnapshot(wire.request,region,target,wire.options);
    await assert.rejects(changeRouteTableTag(wire.request,region,target,snapshot,{kind:'upsert',key:'Name',value:'x'},wire.options),unverified);
    assert.deepEqual(actions(wire.calls),[describe,describe]);
  }
  const same=transport(state({Name:'x'}),state({Name:'x'}));
  const snapshot=await loadRouteTableTagSnapshot(same.request,region,target,same.options);
  assert.deepEqual((await changeRouteTableTag(same.request,region,target,snapshot,{kind:'upsert',key:'Name',value:'x'},same.options)).tags,
    [{key:'Name',value:'x'}]);
  assert.deepEqual(actions(same.calls),[describe,describe]);
});

test('the 51st tag, reserved keys and a snapshot from another scope are refused before any write',async()=>{
  const full=Object.fromEntries(Array.from({length:50},(_,i)=>['k'+i,'v']));
  const wire=transport(state(full),state(full));
  const snapshot=await loadRouteTableTagSnapshot(wire.request,region,target,wire.options);
  await assert.rejects(changeRouteTableTag(wire.request,region,target,snapshot,{kind:'upsert',key:'extra',value:''},wire.options),
    error=>routeTableTagFailure(error)==='tag-limit');
  assert.deepEqual(actions(wire.calls),[describe,describe]);
  await assert.rejects(changeRouteTableTag(wire.request,region,target,snapshot,{kind:'upsert',key:'aws:x',value:''},wire.options),unverified);
  await assert.rejects(changeRouteTableTag(()=>assert.fail('a snapshot crossed transports'),region,target,snapshot,
    {kind:'upsert',key:'k',value:''},wire.options),unverified);
  await assert.rejects(changeRouteTableTag(wire.request,'us-west-2',target,snapshot,{kind:'upsert',key:'k',value:''},wire.options),unverified);
  assert.deepEqual(actions(wire.calls),[describe,describe]);
});

test('a refused or unconfirmed write is never shown as saved',async()=>{
  const denied=transport(state({}),state({}));
  let refuseWrites=false;
  const request=async(path,options)=>{
    if (refuseWrites&&new URLSearchParams(options.body).get('Action')==='CreateTags') throw Error('UnauthorizedOperation: denied');
    return denied.request(path,options);
  };
  const snapshot=await loadRouteTableTagSnapshot(request,region,target,denied.options);
  refuseWrites=true;
  await assert.rejects(changeRouteTableTag(request,region,target,snapshot,{kind:'upsert',key:'Name',value:'x'},denied.options),
    error=>routeTableTagFailure(error)==='denied');
  assert.deepEqual(actions(denied.calls),[describe,describe]);
  const lost=transport(state({}),state({}),ok('CreateTags'),state({}));
  const prior=await loadRouteTableTagSnapshot(lost.request,region,target,lost.options);
  await assert.rejects(changeRouteTableTag(lost.request,region,target,prior,{kind:'upsert',key:'Name',value:'x'},lost.options),unverified);
  assert.deepEqual(actions(lost.calls),[describe,describe,write('CreateTags','Name','x'),describe]);
});
