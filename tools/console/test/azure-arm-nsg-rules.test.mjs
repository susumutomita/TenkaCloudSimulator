import assert from 'node:assert/strict';
import {test} from 'node:test';
import {
  NETWORK_SECURITY_GROUP, networkSecurityGroupInScope, networkSecurityGroupMatches, savedNetworkSecurityRules,
} from '../src/azure-arm-nsg-rules.mjs';

const sub = '00000000-0000-4000-8000-000000000001';
const id = group => '/subscriptions/' + sub + '/resourceGroups/' + group + '/providers/' + NETWORK_SECURITY_GROUP + '/Shared';
const target = {id:id('Current'), name:'Shared', type:NETWORK_SECURITY_GROUP};
const rule = (direction, name, priority, fields={}) => ({
  id:target.id + '/securityRules/' + name, name,
  properties:{direction, priority, protocol:'Tcp', access:'Allow', ...fields},
});
const document = rules => ({...target, properties:{securityRules:rules}});

test('NSG scope requires the current subscription, resource group, native type, name and exact ID', () => {
  const peer = {...target, id:id('Other')};
  assert.equal(networkSecurityGroupInScope(target, sub, ''), true);
  assert.equal(networkSecurityGroupInScope(target, sub, 'Current'), true);
  assert.equal(networkSecurityGroupInScope(peer, sub, 'Current'), false);
  assert.equal(networkSecurityGroupMatches(document([]), target, sub, 'Current'), true);
  assert.equal(networkSecurityGroupMatches(document([]), peer, sub, ''), false);
  assert.equal(networkSecurityGroupMatches(document([]), target, 'other-subscription', ''), false);
  assert.equal(networkSecurityGroupMatches({...document([]), type:'Microsoft.Network/virtualNetworks'}, target, sub, ''), false);
  assert.equal(networkSecurityGroupMatches({...document([]), name:'Another'}, target, sub, ''), false);
  for (const wrong of [undefined, '/subscriptions/'+sub+'/resourceGroups/Current', target.id+'/securityRules/test']) {
    assert.equal(networkSecurityGroupInScope({...target,id:wrong}, sub, 'Current'), false);
  }
});

test('saved custom rules preserve optional scalar and plural fields and sort each direction independently', () => {
  const supplied = [
    rule('Inbound','Later',350,{sourceAddressPrefixes:['10.10.0.0/24','10.20.0.0/24']}),
    rule('Outbound','Egress',100,{protocol:'*',access:'Deny',destinationPortRanges:['443','8000-8010']}),
    rule('Inbound','First',100,{sourceAddressPrefix:'VirtualNetwork',sourcePortRange:'*',destinationAddressPrefix:'*',
      destinationPortRange:'80',destinationPortRanges:['443','10000-10002']}),
  ];
  const input = {...target, properties:{securityRules:supplied, defaultSecurityRules:[
    rule('Inbound','DefaultOnly',100),
  ], effectiveSecurityRules:[rule('Outbound','EffectiveOnly',100)]}};
  assert.deepEqual(savedNetworkSecurityRules(input), {Inbound:[
    {name:'First',priority:100,protocol:'Tcp',action:'Allow',source:['VirtualNetwork'],sourcePorts:['*'],
      destination:['*'],destinationPorts:['80','443','10000-10002']},
    {name:'Later',priority:350,protocol:'Tcp',action:'Allow',source:['10.10.0.0/24','10.20.0.0/24'],
      sourcePorts:[],destination:[],destinationPorts:[]},
  ],Outbound:[
    {name:'Egress',priority:100,protocol:'*',action:'Deny',source:[],sourcePorts:[],
      destination:[],destinationPorts:['443','8000-8010']},
  ]});
  assert.deepEqual(supplied.map(r => r.name), ['Later','Egress','First']);
});

test('omitted or empty native custom rule arrays are empty, not failed or default-derived', () => {
  const expected = {Inbound:[],Outbound:[]};
  assert.deepEqual(savedNetworkSecurityRules(document([])), expected);
  assert.deepEqual(savedNetworkSecurityRules({...target,properties:{provisioningState:'Succeeded'}}), expected);
});

test('malformed complete or mixed documents never become a partial or empty rules table', () => {
  const intact = rule('Inbound','Okay',120);
  const malformed = [
    null, {}, {name:'NoProperties'},
    {...rule('Inbound','BadId',130),id:id('Other')+'/securityRules/BadId'},
    rule(['Inbound'],'WrongShape',130), rule('Other','Direction',130),
    rule('Inbound','TooLow',99), rule('Inbound','TooHigh',4097), rule('Inbound','Float',150.5),
    rule('Inbound','UnknownAction',140,{access:'Audit'}),
    rule('Inbound','UnknownProtocol',140,{protocol:'HTTP'}),
    rule('Inbound','BadSingular',140,{sourceAddressPrefix:27}),
    rule('Inbound','BadPlural',140,{sourcePortRanges:[null]}),
    rule('Inbound','okAY',140), rule('Inbound','SamePriority',120),
  ];
  for (const row of malformed) assert.equal(savedNetworkSecurityRules(document([intact,row])), null);
  for (const field of [null, {}, 1, '']) assert.equal(savedNetworkSecurityRules(document(field)), null);
  assert.equal(savedNetworkSecurityRules({...target,properties:null}), null);
});
