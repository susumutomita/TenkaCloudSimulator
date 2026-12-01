// Mounted real Blob view; the transport below is an in-memory XML fixture.
// Run with the Console's installed dependencies and JSDOM_MODULE=/path/to/jsdom.
const assert = require('node:assert/strict');
const path = require('node:path');
const test = require('node:test');
const {createRequire} = require('node:module');
const {JSDOM} = require(process.env.JSDOM_MODULE || 'jsdom');
const root = path.resolve(__dirname,'../../tools/console');
const {build} = createRequire(path.join(root,'package.json'))('esbuild');
const pause = () => new Promise(resolve=>setTimeout(resolve,10));
async function until(check, label) {
  const end=Date.now()+4500;
  do { if(check()) return; await pause(); } while(Date.now()<end);
  assert.fail(label);
}
const escape = s => s.replaceAll('&','&amp;').replaceAll('<','&lt;').replaceAll('>','&gt;');
function listing(rows, marker, blobs) {
  const tag=blobs?'Blob':'Container';
  return '<EnumerationResults><'+tag+'s>'+rows.map(s=>'<'+tag+'><Name>'+escape(s)+'</Name><Properties><Etag>etag</Etag></Properties></'+tag+'>').join('')+'</'+tag+'s><NextMarker>'+escape(marker)+'</NextMarker></EnumerationResults>';
}

test('search finds off-page names natively; continuation, scope switches, refusals and clearing preserve the right list', async () => {
  const compiled=await build({absWorkingDir:root,bundle:true,platform:'browser',format:'iife',write:false,
    loader:{'.css':'empty'},define:{'process.env.NODE_ENV':'"production"'},
    stdin:{resolveDir:root,contents:`import React from 'react';import {createRoot} from 'react-dom/client';
      import View from './src/azure-blob.jsx';
      createRoot(document.getElementById('root')).render(React.createElement(View,{account:'storage1',request:window.localRequest}));`}});
  const dom=new JSDOM('<div id="root"></div>',{url:'http://127.0.0.1/',runScripts:'outside-only',pretendToBeVisual:true});
  const w=dom.window, d=w.document, calls=[];
  const pathBase='/_simulator/providers/azure/storage1', prefix='X+/実 &', marker='opaque+/=&';
  const containers=[...Array.from({length:100},(_,i)=>'account-'+String(i).padStart(3,'0')), 'target-container'];
  const blobs=[...Array.from({length:100},(_,i)=>'A'+i),...Array.from({length:101},(_,i)=>prefix+String(i).padStart(3,'0'))];
  const button = label => [...d.querySelectorAll('button')].find(b=>b.textContent.trim()===label);
  const input = () => d.querySelector('form[role=search] input[type=search]');
  const rows = () => [...d.querySelectorAll('tbody tr .azure-row-link')].map(e=>e.textContent);
  const write = (s, field=input()) => {
    Object.getOwnPropertyDescriptor(w.HTMLInputElement.prototype,'value').set.call(field,s);
    field.dispatchEvent(new w.Event('input',{bubbles:true}));
  };
  let pending;
  async function act(expected,action) {
    const start=calls.length;
    let release;
    pending=new Promise(resolve=>{release=resolve;});
    try {
      action();
      await until(()=>calls.length>start && d.querySelector('table')?.getAttribute('aria-busy')==='true','new list request is busy');
    } finally { release(); pending=undefined; }
    await until(()=>d.querySelector('table')?.getAttribute('aria-busy')==='false','new list request settled');
    assert.deepEqual(calls.slice(start),[expected]);
  }
  const query = (label='', cursor='', isBlob=false)=>[isBlob?'target-container':'',label,cursor];
  try {
    w.TextDecoder=TextDecoder;
    w.localRequest=async(raw,{headers})=>{
      assert.equal(headers['x-ms-version'],'2023-11-03');
      const url=new URL(raw,w.location.href), p=url.searchParams;
      const isBlob=url.pathname===pathBase+'/target-container', cursor=p.get('marker')||'', label=p.get('prefix')||'';
      assert.equal(url.origin,w.location.origin); assert.equal(url.pathname,isBlob?pathBase+'/target-container':pathBase);
      assert.equal(p.get('comp'),'list'); assert.equal(p.get('restype'),isBlob?'container':null); assert.equal(p.get('maxresults'),'100');
      calls.push(query(label,cursor,isBlob));
      if(pending) await pending;
      if(label==='deny') return new Response(null,{status:403});
      assert.ok(cursor==='' || (isBlob&&label===prefix&&cursor===marker),'marker must belong to this prefix');
      const all=(isBlob?blobs:containers).filter(name=>name.startsWith(label));
      const start=cursor?100:0;
      return new Response(listing(all.slice(start,start+100),all.length>start+100?marker:'',isBlob));
    };
    w.eval(compiled.outputFiles[0].text);
    await until(()=>rows().length===100,'initial native list');
    assert.ok(!rows().includes('target-container'));
    assert.ok(input(),'native prefix search must be available');
    await act(query('target'),()=>{write('target');button('Search').click();});
    assert.deepEqual(rows(),['target-container']);
    await act(query('','',true),()=>d.querySelector('tbody a').click());
    assert.equal(input().value,''); assert.ok(rows().every(s=>s.startsWith('A')));
    await act(query(prefix,'',true),()=>{write(prefix);button('Search').click();});
    assert.equal(rows().length,100);assert.ok(rows().every(s=>s.startsWith(prefix)));
    assert.equal(d.querySelector('.azure-result-count strong').textContent,prefix);
    const count=calls.length, pageFilter=d.querySelector('.azure-page-filter');
    pageFilter.querySelector('summary').click();
    write('009',pageFilter.querySelector('input'));
    await until(()=>rows().length===1,'page substring filter');
    assert.equal(calls.length,count); assert.deepEqual(rows(),[prefix+'009']);
    await act(query(prefix,'',true),()=>button('↻ Refresh').click());
    await act(query(prefix,marker,true),()=>button('Next page').click());
    assert.deepEqual(rows(),[prefix+'100']);
    await act(query(prefix,'',true),()=>button('First page').click());
    await act(query('deny','',true),()=>{write('deny');button('Search').click();});
    assert.ok(d.querySelector('[role=alert]').textContent.includes('Access denied'));
    assert.equal(rows().length,100); assert.ok(rows().every(s=>s.startsWith(prefix)));
    assert.equal(d.querySelector('.azure-result-count strong').textContent,prefix);
    await act(query(prefix,marker,true),()=>button('Next page').click());
    await act(query('missing','',true),()=>{write('missing');button('Search').click();});
    assert.deepEqual(rows(),[]);assert.match(d.querySelector('.azure-empty').textContent,/prefix/);
    await act(query('','',true),()=>button('Clear search').click());
    assert.equal(input().value,'');assert.equal(rows().length,100);assert.ok(rows().every(s=>s.startsWith('A')));
  } finally { w.close(); }
});
