import assert from 'node:assert/strict';
import {test} from 'node:test';
import {bucketLocationPath,savedBucketRegion} from '../src/s3-bucket-location.mjs';

const ns='http://s3.amazonaws.com/doc/2006-03-01/';
const element=(textContent,changes={})=>({documentElement:{localName:'LocationConstraint',namespaceURI:ns,
  attributes:[{namespaceURI:'http://www.w3.org/2000/xmlns/'}],childNodes:textContent?[{nodeType:3}]:[],textContent,...changes}});

test('the selected name is only a single local S3 metadata path',()=>{
  assert.equal(bucketLocationPath('demo.ap-1'),'/demo.ap-1?location');
  for(const bad of ['',null,'..','.test','foo/bar','foo?tagging','https://example.invalid','foo%2fbar','bucket\n']){
    assert.equal(bucketLocationPath(bad),null);
  }
});

test('successful native shapes include an empty us-east-1 constraint',()=>{
  assert.equal(savedBucketRegion(element('')),'us-east-1');
  for (const value of ['us-west-2','ap-northeast-1','eu-west-1']){
    assert.equal(savedBucketRegion(element(value)),value);
  }
});

test('absence, foreign envelopes and unsupported region values are not the default',()=>{
  for(const xml of [null,{},element('',{localName:'Error'}),element('',{namespaceURI:null}),
    {...element(''),doctype:{}},element('',{attributes:[{namespaceURI:'not an XML namespace'}]}),
    element('',{childNodes:[{nodeType:1}]}),element(' '),element('ap-northeast-1\n'),
    element('EU'),element('fictional-region-1')]){
    assert.equal(savedBucketRegion(xml),null);
  }
});
