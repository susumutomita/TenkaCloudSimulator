import assert from 'node:assert/strict';
import {test} from 'node:test';
import {createHash} from 'node:crypto';
import {defaultStorageClassBody,defaultStorageClassPath,saveDefaultStorageClass,savedDefaultStorageClass}
  from '../src/s3-default-storage-class.mjs';

const ns='http://s3.amazonaws.com/doc/2006-03-01/';
const text=value=>({nodeType:3,textContent:value});
const field=(value,changes={})=>({nodeType:1,localName:'DefaultStorageClass',namespaceURI:ns,attributes:[],
  childNodes:value?[text(value)]:[],textContent:value,...changes});
const documentOf=(children,changes={})=>({documentElement:{localName:'DefaultStorageClassConfiguration',namespaceURI:ns,
  attributes:[{namespaceURI:'http://www.w3.org/2000/xmlns/'}],childNodes:children,...changes}});

test('the selected name is only a single local S3 default storage class path',()=>{
  assert.equal(defaultStorageClassPath('demo.ap-1'),'/demo.ap-1?default-storage-class');
  for(const bad of ['',null,'..','.test','foo/bar','foo?tagging','https://example.invalid','foo%2fbar','bucket\n']){
    assert.equal(defaultStorageClassPath(bad),null);
  }
});

test('successful native shapes name one of the two saved classes',()=>{
  assert.equal(savedDefaultStorageClass(documentOf([field('STANDARD')])),'STANDARD');
  assert.equal(savedDefaultStorageClass(documentOf([text('\n'),field('INTELLIGENT_TIERING'),text(' ')])),'INTELLIGENT_TIERING');
});

test('errors, foreign envelopes and unsupported values are never the default',()=>{
  for(const xml of [null,{},documentOf([]),documentOf([field('GLACIER')]),documentOf([field('standard')]),
    documentOf([field('STANDARD ')]),documentOf([field('')]),documentOf([field('STANDARD'),field('STANDARD')]),
    documentOf([field('STANDARD'),text('extra')]),documentOf([field('STANDARD',{localName:'StorageClass'})]),
    documentOf([field('STANDARD',{namespaceURI:null})]),documentOf([field('STANDARD',{attributes:[{}]})]),
    documentOf([field('STANDARD',{childNodes:[{nodeType:1}]})]),documentOf([field('STANDARD')],{localName:'Error'}),
    documentOf([field('STANDARD')],{namespaceURI:null}),{...documentOf([field('STANDARD')]),doctype:{}},
    documentOf([field('STANDARD')],{attributes:[{namespaceURI:'not an XML namespace'}]})]){
    assert.equal(savedDefaultStorageClass(xml),null);
  }
});

test('only saved classes produce a request body',()=>{
  assert.equal(defaultStorageClassBody('INTELLIGENT_TIERING'),
    '<DefaultStorageClassConfiguration xmlns="'+ns+'"><DefaultStorageClass>INTELLIGENT_TIERING</DefaultStorageClass></DefaultStorageClassConfiguration>');
  for(const bad of ['','GLACIER','standard',null,undefined,'STANDARD<x/>']){
    assert.equal(defaultStorageClassBody(bad),null);
  }
});

test('a save sends the checksummed class, then reports the class read back',async()=>{
  const path='/demo?default-storage-class';
  const calls=[];
  const request=async(...args)=>{calls.push(['request',...args]);};
  const read=value=>async(...args)=>{calls.push(['read',...args]);return value;};
  assert.deepEqual(await saveDefaultStorageClass(request,path,'INTELLIGENT_TIERING',read('INTELLIGENT_TIERING')),
    {saved:'INTELLIGENT_TIERING',matches:true});
  const body=defaultStorageClassBody('INTELLIGENT_TIERING');
  assert.deepEqual(calls,[
    ['request',path,{method:'PUT',body,headers:{'Content-Type':'application/xml',
      'x-amz-checksum-sha256':createHash('sha256').update(body).digest('base64')}}],
    ['read',request,path],
  ]);

  // A different class in the readback is returned as it is and is not a match.
  assert.deepEqual(await saveDefaultStorageClass(request,path,'INTELLIGENT_TIERING',read('STANDARD')),{saved:'STANDARD',matches:false});

  // A refused write is not read back, and a failed readback is not a result.
  calls.length=0;
  const refused=Error('AccessDenied: no');
  await assert.rejects(saveDefaultStorageClass(async()=>{throw refused;},path,'STANDARD',read('STANDARD')),refused);
  assert.deepEqual(calls,[]);
  const unread=Error('The saved default storage class could not be read.');
  await assert.rejects(saveDefaultStorageClass(request,path,'STANDARD',async()=>{throw unread;}),unread);

  // Nothing is sent for a missing path or a class the simulator does not save.
  calls.length=0;
  for (const [where,value] of [[null,'STANDARD'],[path,'GLACIER'],[path,'']]) {
    await assert.rejects(saveDefaultStorageClass(request,where,value,read('STANDARD')),{message:'Choose a default storage class.'});
  }
  assert.deepEqual(calls,[]);
});
