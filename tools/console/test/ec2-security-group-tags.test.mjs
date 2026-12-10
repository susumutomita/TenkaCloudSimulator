import assert from 'node:assert/strict';
import test from 'node:test';
import {changeSecurityGroupTag,loadSecurityGroupTagSnapshot,securityGroupTagFailure,securityGroupTagTarget,securityGroupTagsAvailable}
  from '../src/ec2-security-group-tags.mjs';

const ns='http://ec2.amazonaws.com/doc/2016-11-15/';
const region='us-east-1';
const vpc={id:'vpc-'+'2'.repeat(17),managedBy:'ec2',cidr:'10.0.0.0/16'};
const group={id:'sg-'+'1'.repeat(17),vpc:vpc.id,name:'web',description:'Web tier'};
const target=Object.freeze({id:group.id,vpc:vpc.id,cidr:vpc.cidr,managedBy:'ec2',rulesEnabled:true});
const nd=(localName,body=[])=>{
  const children=Array.isArray(body)?body:[];
  return {localName,namespaceURI:ns,nodeType:1,children,
    childNodes:Array.isArray(body)?children:[{nodeType:3,textContent:body}],textContent:typeof body==='string'?body:''};
};
const item=fields=>nd('item',Object.entries(fields).map(([k,v])=>nd(k,v)));
const tagSet=record=>Object.entries(record).map(([key,value])=>item({key,value}));
const rule=(port,cidr)=>item({ipProtocol:'tcp',fromPort:String(port),toPort:String(port),ipRanges:[item({cidrIp:cidr})]});
const row=(record,{vpcId=vpc.id,description=group.description,ingress=[rule(443,'10.0.1.0/24')]}={})=>item({
  ownerId:'000000000000',groupId:group.id,groupName:group.name,groupDescription:description,vpcId,ipPermissions:ingress,
  ipPermissionsEgress:[],tagSet:tagSet(record),simulatorSecurityGroupMode:'detached-config-only'});
const doc=(action,children)=>({documentElement:nd(action+'Response',[nd('requestId','fixture-id'),...children])});
const state=(record={},options)=>doc('DescribeSecurityGroups',[nd('securityGroupInfo',[row(record,options)])]);
const empty=()=>doc('DescribeSecurityGroups',[nd('securityGroupInfo',[])]);
const ok=action=>doc(action,[nd('return','true')]);
const refusal=code=>({documentElement:nd('Response',[nd('Errors',[nd('Error',[nd('Code',code),nd('Message','refused')])]),nd('RequestID','fixture-id')])});
// Responses are queued as {status?, document}; the parser hands back the
// document of the response just received. A request beyond the queue is
// recorded before it is refused, so a call count also catches it.
function wire(...queue) {
  const calls=[], sent=[];
  return {calls,request:async(path,options)=>{
    calls.push([path,options]);
    assert.ok(queue.length,'never send an additional request');
    const next=queue.shift();
    sent.push(next.document);
    return new Response('wire',{status:next.status??200,headers:{'Content-Type':'text/xml'}});
  },options:{parse:()=>sent.shift()}};
}
const reply=(document,status=200)=>({document,status});
// The module's own refusal; the fixture's refusal of an unexpected request
// has a different message and does not satisfy it.
const unverified=error=>error?.message==='Could not verify the saved tags for this security group.'&&
  securityGroupTagFailure(error)==='unconfirmed';
function actions(calls) {
  return calls.map(([path,options])=>{
    assert.equal(path,'/');assert.equal(options.method,'POST');assert.equal(options.redirect,'error');
    assert.equal(options.headers['X-Simulator-Service'],'ec2');assert.equal(options.headers['X-Simulator-Region'],region);
    assert.ok(!Object.hasOwn(options.headers,'X-Simulator-Principal'));
    return Object.fromEntries(options.body);
  });
}
const describe={Action:'DescribeSecurityGroups',Version:'2016-11-15','Filter.1.Name':'vpc-id','Filter.1.Value.1':vpc.id};
const write=(Action,key,value)=>({Action,Version:'2016-11-15','ResourceId.1':group.id,'Tag.1.Key':key,'Tag.1.Value':value});
const operations=['DescribeVpcs','DescribeSecurityGroups','CreateSecurityGroup','DeleteSecurityGroup','CreateTags','DeleteTags'];
const cap=extra=>({services:{ec2:{console:true,operations,securityGroupReadback:'DescribeSecurityGroups',
  detachedConfigurationOnly:['native security groups'],describeSelectors:{DescribeSecurityGroups:['vpc-id']},
  securityGroupTagMutationProfile:'single-native-security-group',...extra}}});

test('security group tags are offered only with the native group profile and both tag actions',()=>{
  assert.equal(securityGroupTagsAvailable(cap(),true),true);
  assert.equal(securityGroupTagsAvailable(cap({securityGroupTagMutationProfile:'single-native-custom-route-table'}),true),false);
  assert.equal(securityGroupTagsAvailable(cap({operations:operations.filter(id=>id!=='CreateTags')}),true),false);
  assert.equal(securityGroupTagsAvailable(cap(),false),false);
  assert.equal(securityGroupTagsAvailable({...cap(),consoleScope:{instance:'i-00000000'}},true),false);
});

test('only a group read under an EC2-managed VPC becomes an editable target',()=>{
  assert.deepEqual(securityGroupTagTarget(group,vpc,true),target);
  assert.equal(securityGroupTagTarget(group,{...vpc,managedBy:'cloudformation'},true),null);
  assert.equal(securityGroupTagTarget({...group,vpc:'vpc-'+'3'.repeat(17)},vpc,true),null);
  assert.equal(securityGroupTagTarget({...group,id:'sg-1234'},vpc,true),null);
  assert.equal(securityGroupTagTarget(group,vpc,undefined),null);
});

test('an upsert reads, sends one exact CreateTags and confirms the tag, the other tags and the rules',async()=>{
  const io=wire(reply(state({Team:'a'})),reply(state({Team:'a'})),reply(ok('CreateTags')),reply(state({Team:'a',Name:'web'})));
  const snapshot=await loadSecurityGroupTagSnapshot(io.request,region,target,io.options);
  assert.deepEqual(snapshot.tags,[{key:'Team',value:'a'}]);
  const saved=await changeSecurityGroupTag(io.request,region,target,snapshot,{kind:'upsert',key:'Name',value:'web'},io.options);
  assert.deepEqual(saved.tags,[{key:'Team',value:'a'},{key:'Name',value:'web'}]);
  assert.deepEqual(actions(io.calls),[describe,describe,write('CreateTags','Name','web'),describe]);
  assert.equal(io.calls[2][1].credentials,'same-origin');
});

test('a removal names the last observed exact value, including an empty one',async()=>{
  const io=wire(reply(state({Name:''})),reply(state({Name:''})),reply(ok('DeleteTags')),reply(state({})));
  const snapshot=await loadSecurityGroupTagSnapshot(io.request,region,target,io.options);
  const saved=await changeSecurityGroupTag(io.request,region,target,snapshot,{kind:'remove',key:'Name'},io.options);
  assert.deepEqual(saved.tags,[]);
  assert.deepEqual(actions(io.calls)[2],write('DeleteTags','Name',''));
});

test('a stale value, a vanished group and an unchanged upsert send no tag write',async()=>{
  let io=wire(reply(state({Name:'a'})),reply(state({Name:'b'})));
  let snapshot=await loadSecurityGroupTagSnapshot(io.request,region,target,io.options);
  await assert.rejects(changeSecurityGroupTag(io.request,region,target,snapshot,{kind:'upsert',key:'Name',value:'c'},io.options),unverified);
  assert.deepEqual(actions(io.calls),[describe,describe]);
  // No tag to compare: only the missing group itself can refuse this one.
  io=wire(reply(state({})),reply(empty()));
  snapshot=await loadSecurityGroupTagSnapshot(io.request,region,target,io.options);
  await assert.rejects(changeSecurityGroupTag(io.request,region,target,snapshot,{kind:'upsert',key:'Name',value:'c'},io.options),unverified);
  assert.deepEqual(actions(io.calls),[describe,describe]);
  io=wire(reply(state({Name:'a'})),reply(state({Name:'a'})));
  snapshot=await loadSecurityGroupTagSnapshot(io.request,region,target,io.options);
  const same=await changeSecurityGroupTag(io.request,region,target,snapshot,{kind:'upsert',key:'Name',value:'a'},io.options);
  assert.deepEqual(same.tags,[{key:'Name',value:'a'}]);
  assert.deepEqual(actions(io.calls),[describe,describe]);
});

test('the 51st tag, reserved keys and a snapshot from another scope are refused before any write',async()=>{
  const full=Object.fromEntries(Array.from({length:50},(_,i)=>['k'+i,'v']));
  let io=wire(reply(state(full)),reply(state(full)));
  let snapshot=await loadSecurityGroupTagSnapshot(io.request,region,target,io.options);
  await assert.rejects(changeSecurityGroupTag(io.request,region,target,snapshot,{kind:'upsert',key:'extra',value:'x'},io.options),
    error=>securityGroupTagFailure(error)==='tag-limit');
  assert.deepEqual(actions(io.calls),[describe,describe]);
  io=wire(reply(state({})));
  snapshot=await loadSecurityGroupTagSnapshot(io.request,region,target,io.options);
  await assert.rejects(changeSecurityGroupTag(io.request,region,target,snapshot,{kind:'upsert',key:'aws:x',value:'x'},io.options),unverified);
  await assert.rejects(changeSecurityGroupTag(io.request,'us-west-2',target,snapshot,{kind:'upsert',key:'Name',value:'x'},io.options),
    unverified);
  await assert.rejects(changeSecurityGroupTag(io.request,region,{...target,rulesEnabled:false},snapshot,
    {kind:'upsert',key:'Name',value:'x'},io.options),unverified);
  assert.deepEqual(actions(io.calls),[describe]);
});

test('a refused, unconfirmed or rule-changing write is never shown as saved',async()=>{
  let io=wire(reply(state({})),reply(state({})),reply(refusal('UnauthorizedOperation'),403));
  let snapshot=await loadSecurityGroupTagSnapshot(io.request,region,target,io.options);
  await assert.rejects(changeSecurityGroupTag(io.request,region,target,snapshot,{kind:'upsert',key:'Name',value:'x'},io.options),
    error=>securityGroupTagFailure(error)==='denied');
  // A refused write is not followed by a readback or a second attempt.
  const sent=[describe,describe,write('CreateTags','Name','x')];
  assert.deepEqual(actions(io.calls),sent);
  io=wire(reply(state({})),reply(state({})),reply(ok('CreateTags')),reply(state({})));
  snapshot=await loadSecurityGroupTagSnapshot(io.request,region,target,io.options);
  await assert.rejects(changeSecurityGroupTag(io.request,region,target,snapshot,{kind:'upsert',key:'Name',value:'x'},io.options),unverified);
  assert.deepEqual(actions(io.calls),[...sent,describe]);
  io=wire(reply(state({})),reply(state({})),reply(ok('CreateTags')),reply(state({Name:'x'},{ingress:[]})));
  snapshot=await loadSecurityGroupTagSnapshot(io.request,region,target,io.options);
  await assert.rejects(changeSecurityGroupTag(io.request,region,target,snapshot,{kind:'upsert',key:'Name',value:'x'},io.options),unverified);
  assert.deepEqual(actions(io.calls),[...sent,describe]);
  // An acknowledgement for a different action is not accepted as this write's receipt.
  io=wire(reply(state({})),reply(state({})),reply(ok('DeleteTags')));
  snapshot=await loadSecurityGroupTagSnapshot(io.request,region,target,io.options);
  await assert.rejects(changeSecurityGroupTag(io.request,region,target,snapshot,{kind:'upsert',key:'Name',value:'x'},io.options),unverified);
  assert.deepEqual(actions(io.calls),sent);
});
