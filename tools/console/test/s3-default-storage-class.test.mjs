import assert from 'node:assert/strict';
import {test} from 'node:test';
import {defaultStorageClassBody,defaultStorageClassPath,savedDefaultStorageClass} from '../src/s3-default-storage-class.mjs';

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
