import assert from 'node:assert/strict';
import {test} from 'node:test';
import {normalizeFavorites, toggleFavorite} from '../src/console-favorites.mjs';
import {providerForService, serviceAvailable, serviceDescriptor, serviceFromHash, servicesForProvider} from '../src/console-navigation.mjs';
import {kinesisDataStreamsHref, kinesisDataStreamsRoute} from '../src/kinesis-data-streams.mjs';

const east='us-east-1', west='us-west-2';
const product='Amazon Kinesis Data Streams';
const browser={authenticationRequired:true,principal:'simulator-admin',origin:'http://127.0.0.1:4566'};
const caps={identitySelection:true,principal:'',regions:[east,west],services:{catalog:{descriptors:'/_simulator/v1/catalog/aws',services:[
  {model:'kinesis',title:product,serviceId:'Kinesis',protocol:'json',operations:12},
  {model:'kinesisvideo',title:'Amazon Kinesis Video Streams',serviceId:'Kinesis Video',protocol:'rest-json',operations:15},
  {model:'firehose',title:'Amazon Data Firehose',serviceId:'Firehose',protocol:'json',operations:6},
]}}};
const found=(query='', override={}, capabilities=caps, region=west, provider='aws') => servicesForProvider(provider,capabilities,query,region,{...browser,...override});

test('one Kinesis product opens the selected Region from menu, exact aliases and favorite identities',()=>{
  assert.deepEqual(found().map(({id})=>id),['catalog','kinesis']);
  assert.deepEqual(serviceDescriptor('kinesis'),{id:'kinesis',label:product,category:'analytics',provider:'aws'});
  assert.equal(providerForService('kinesis'),'aws');
  for (const query of ['Kinesis','Amazon Kinesis Data Streams','ＫＤＳ','キネシス'])
    assert.deepEqual(found(query).map(({id,category,href})=>[id,category,href]),[['kinesis','analytics',kinesisDataStreamsHref(west)]],query);
  assert.deepEqual(found('Kinesis',{},caps,east).map(({href})=>href),[kinesisDataStreamsHref(east)]);
  assert.deepEqual(found('Kinesis',{},caps,west,'gcp'),[]);
  assert.deepEqual(normalizeFavorites(['kinesis','kinesis','kinesisvideo','firehose','catalog']),['kinesis','catalog']);
  assert.deepEqual(toggleFavorite(['catalog'],'kinesis'),['catalog','kinesis']);
  assert.equal(serviceAvailable('kinesis',caps),false,'the generic capability gate cannot mount this operator view');
});

test('do not relabel Firehose, Video, the generic picker or inadmissible discovery',()=>{
  for (const query of ['Kinesis Video Streams','Amazon Data Firehose','Service catalog'])
    assert.deepEqual(found(query).map(s=>s.id),['catalog'],query);
  for(const actor of [{authenticationRequired:false},{principal:'fixture-participant'},{origin:'https://example.test'}]) {
    assert.deepEqual(found('',actor).map(s=>s.id),['catalog']);
    assert.deepEqual(found('Kinesis',actor).map(s=>s.id),['catalog']);
  }
  assert.deepEqual(found('Kinesis',{},caps,'us-east-2').map(s=>s.id),['catalog']);
  const noModel=structuredClone(caps);noModel.services.catalog.services.shift();
  assert.deepEqual(found('',{},noModel).map(s=>s.id),['catalog']);
  const handoff={...caps,consoleScope:{parameterName:'/exercise/public',region:west}};
  assert.deepEqual(found('',{},handoff),[]);
});

test('the primary parser admits only strict Kinesis intent and keeps named neighboring routes',()=>{
  for(const region of [east,west])assert.equal(serviceFromHash(kinesisDataStreamsHref(region)),'kinesis');
  for(const hash of ['#/kinesis','#/kinesis?region=us-west-2&region=us-east-1','#/kinesis?region=us-west-2&x=1',
    '#/kinesis?region=us-east-2','#/kinesis/?region=us-west-2','#/kinesis/other?region=us-west-2']){
    assert.equal(kinesisDataStreamsRoute(hash),null,hash);assert.equal(serviceFromHash(hash),null,hash);
  }
  for(const [hash,id] of [['#/catalog?region=us-west-2&service=kinesis','catalog'],['#/catalog?service=kinesisvideo','catalog'],
    ['#/catalog?service=firehose','catalog'],['#/cloudtrail?region=us-west-2','cloudtrail'],['#/imagebuilder?region=us-west-2','imagebuilder'],
    ['#/cloudwatch-ai-operations?region=us-west-2','aiops'],['#/ssm-appconfig?region=us-west-2','ssm-appconfig'],['#/vpc','vpc']]) {
    assert.equal(kinesisDataStreamsRoute(hash),undefined,hash);assert.equal(serviceFromHash(hash),id,hash);
  }
});
