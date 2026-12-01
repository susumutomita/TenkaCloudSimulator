import assert from 'node:assert/strict';
import {test} from 'node:test';
import {COSMOS_ACCOUNT_TYPE, cosmosAccountInScope, cosmosAccountMatches, savedCosmosRegions} from '../src/azure-arm-cosmos-regions.mjs';

const subscription='00000000-0000-4000-8000-000000000001';
const prefix='/subscriptions/'+subscription+'/resourceGroups/';
const account=(group,name)=>({type:COSMOS_ACCOUNT_TYPE,name,id:prefix+group+'/providers/'+COSMOS_ACCOUNT_TYPE+'/'+name});
const selected=account('App-One','cosmos-saved'), peer=account('App-Two','cosmos-peer');
const location=(locationName,options={})=>({locationName,...options});
const detail=locations=>({...selected,properties:{locations}});

test('the existing read is constrained to the selected ARM account, group and subscription',()=>{
  assert.equal(cosmosAccountInScope(selected,subscription,''),true);
  assert.equal(cosmosAccountMatches(selected,selected,subscription,'App-One'),true);
  assert.equal(cosmosAccountInScope(peer,subscription,'App-One'),false);
  assert.equal(cosmosAccountMatches(peer,selected,subscription,'App-One'),false);
  assert.equal(cosmosAccountMatches(selected,selected,'other','App-One'),false);
  assert.equal(cosmosAccountMatches({...selected,name:'other'},selected,subscription,'App-One'),false);
  assert.equal(cosmosAccountMatches({...selected,type:'Microsoft.DocumentDB/other'},selected,subscription,'App-One'),false);
  assert.equal(cosmosAccountInScope({...selected,id:selected.id+'/child'},subscription,'App-One'),false);
});

test('numeric priority, saved region spelling and zone setting are projected without effective semantics',()=>{
  const locations=[
    location('Japan East',{failoverPriority:2,isZoneRedundant:true}),
    location('East US',{failoverPriority:0}),
    location('westus2',{failoverPriority:1,isZoneRedundant:false}),
  ];
  const input={...selected,properties:{locations,
    readLocations:[location('not provided in declaration')],
    writeLocations:[location('not provided in declaration')],
    failoverPolicies:[{locationName:'untruthful'}], enableMultipleWriteLocations:true}};
  assert.deepEqual(savedCosmosRegions(input),[
    {region:'East US',priority:0,zoneRedundant:null},
    {region:'westus2',priority:1,zoneRedundant:false},
    {region:'Japan East',priority:2,zoneRedundant:true},
  ]);
  assert.deepEqual(locations.map(x=>x.failoverPriority),[2,0,1]);
});

test('a declaration with no priority or zone setting stays Not set, never an effective zero or false',()=>{
  assert.deepEqual(savedCosmosRegions(detail([location('Southeast Asİa')])),[
    {region:'Southeast Asİa',priority:null,zoneRedundant:null},
  ]);
  assert.deepEqual(savedCosmosRegions(detail([location('  East US  '),location('Japan East',{failoverPriority:1})])),[
    {region:'Japan East',priority:1,zoneRedundant:null},
    {region:'  East US  ',priority:null,zoneRedundant:null},
  ]);
});

test('malformed current configurations do not render an empty or partial list',()=>{
  const baseline=location('East US',{failoverPriority:0});
  for(const locations of [
    undefined,null,{},[],[null],['eastus'],[{}],[location('  ')],[location(7)],
    [location('eastus',{failoverPriority:'0'})],[location('eastus',{failoverPriority:null})],
    [location('eastus',{failoverPriority:0.5})],[location('eastus',{failoverPriority:-1})],
    [location('eastus',{failoverPriority:1})],[location('eastus',{isZoneRedundant:'true'})],
    [location('eastus',{isZoneRedundant:null})],[baseline,location('East US',{failoverPriority:1})],
    [baseline,location('Japan East',{failoverPriority:0})],
  ]) assert.equal(savedCosmosRegions(detail(locations)),null);
  assert.equal(savedCosmosRegions({...selected,properties:null}),null);
});
