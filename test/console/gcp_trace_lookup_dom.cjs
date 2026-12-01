// Opt-in focused check of the actual Trace Explorer component with pinned
// Cloudscape and an in-memory request adapter. It opens no network sockets;
// gcp_trace_console.py exercises the native wire against the real simulator.
const assert = require('node:assert/strict');
const {createRequire} = require('node:module');
const {join,resolve} = require('node:path');
const test = require('node:test');
const {setTimeout:delay} = require('node:timers/promises');
const {JSDOM,VirtualConsole} = require(process.env.JSDOM_MODULE || 'jsdom');
const root = resolve(__dirname,'../../tools/console');
const {build} = createRequire(join(root,'package.json'))('esbuild');
const endpoint = '/_simulator/providers/gcp/cloudtrace/v1';
const project = 'trace-fixture', peer = 'trace-peer';
const first = 'a'.repeat(32), second = 'b'.repeat(32), known = 'c'.repeat(32), missing = 'd'.repeat(32);
const opaque = 'later+/=';
const cap = id => ({project:id,endpoint,reference:'/_simulator/docs/gcp-trace.html',methods:['get','list'],views:['MINIMAL']});
const pathFor = (id, trace = '') => `${endpoint}/projects/${id}/traces${trace ? '/'+trace : ''}`;
const json = value => ({json: async () => value});
const result = (id, traceId, name) => json({projectId:id,traceId,spans:[{spanId:'18446744073709551615',name,
  startTime:'2026-11-28T11:55:00.123456789Z',endTime:'2026-11-28T11:55:00.123456799Z'}]});
async function until(read,message) {
  for(let end=Date.now()+2500;Date.now()<end;){const current=read();if(current)return current;await delay(15);}
  assert.fail(message);
}

test('Trace Explorer opens an exact known ID without listing it and retains the current list and its cursor', {timeout:30000}, async ()=>{
  const script=(await build({absWorkingDir:root,bundle:true,platform:'browser',format:'iife',write:false,
    loader:{'.css':'empty'},define:{'process.env.NODE_ENV':'"production"'},stdin:{resolveDir:root,contents:
      "import React from 'react';import {createRoot} from 'react-dom/client';import View from './src/gcp-trace.jsx';"
      +"import Shell from './src/gcp-console-shell.jsx';import {LocaleProvider} from './src/i18n.jsx';"
      +"const root=createRoot(document.getElementById('root'));window.mount=(key,request,capability)=>root.render("
      +"<LocaleProvider key={key}><Shell product='Trace'><View request={request} capability={capability}/></Shell></LocaleProvider>);"
      +"window.unmount=()=>root.unmount();",loader:'jsx'}})).outputFiles[0].text;
  const faults=[];
  const window=new JSDOM('<div id="root"></div>',{url:'http://127.0.0.1:1/_simulator/console/',runScripts:'outside-only',
    pretendToBeVisual:true,virtualConsole:new VirtualConsole().on('jsdomError',e=>faults.push(e.message)).on('error',e=>faults.push(e))}).window;
  const doc=window.document;
  const find=(selector,text)=>[...doc.querySelectorAll(selector)].find(el=>el.textContent.trim()===text);
  const button=text=>find('button',text);
  const action=text=>until(()=>{const el=button(text);return el&&!el.disabled&&el;},'active '+text);
  const head=text=>until(()=>find('h1',text),'heading '+text);
  const has=text=>doc.body.textContent.includes(text);
  const input=text=>until(()=>find('label',text)?.control,'labeled input '+text);
  const setter=Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype,'value').set;
  function type(control,value){setter.call(control,value);control.dispatchEvent(new window.Event('input',{bubbles:true}));}
  const calls=[];
  let delayed, pendingList, deny=false, listFailure=false;
  function adapter(currentProject){return async (path,opts)=>{
    assert.equal(opts.method,'GET');assert.equal(opts.redirect,'error');assert.equal(opts.body,undefined);
    const target=new URL(path,'http://127.0.0.1:1');
    assert.equal(target.origin,'http://127.0.0.1:1');
    const call={path:target.pathname,query:Object.fromEntries(target.searchParams),opts};calls.push(call);
    if(call.path===pathFor(currentProject)){
      assert.deepEqual(Object.keys(call.query).sort(),['endTime','pageSize','startTime','view',...(call.query.pageToken?['pageToken']:[])].sort());
      assert.equal(call.query.pageSize,'25');assert.equal(call.query.view,'MINIMAL');
      if(call.query.pageToken)assert.equal(call.query.pageToken,opaque);
      if(call.query.pageToken&&pendingList){
        const hold=pendingList;hold.arrived=true;
        await new Promise(release=>{hold.release=release;});
      }
      if(listFailure)throw Error('400: Trace list interval is invalid.');
      return json({traces:[{projectId:currentProject,traceId:call.query.pageToken?second:first}],...(call.query.pageToken?{}:{nextPageToken:opaque})});
    }
    assert.deepEqual(call.query,{},'lookup does not take the list interval or cursor');
    const id=call.path.slice(-32);
    assert.ok([first,known,missing].includes(id));assert.equal(call.path,pathFor(currentProject,id));
    if(id===missing)throw Error('404: The saved trace does not exist.');
    if(deny)throw Error('403: The local project owner is required.');
    if(delayed?.path===call.path&&!delayed.arrived){
      const hold=delayed;hold.arrived=true;hold.signal=opts.signal;
      await new Promise(release=>{hold.release=release;});
      return result(currentProject,id,'late retired observation');
    }
    return result(currentProject,id,currentProject===peer?'peer fixture observation':'saved native-shape observation');
  };}
  try{
    window.eval(script);window.mount(project,adapter(project),cap(project));
    await head('Trace explorer');await action(first);
    assert.deepEqual(calls.map(c=>c.path),[pathFor(project)]);
    const field=await input('Trace ID');
    for(const invalid of ['0'.repeat(32),'not-a-trace',known+'b']){
      type(field,invalid);(await action('Open trace')).click();
      await until(()=>has('Enter a nonzero trace ID with 32 hexadecimal characters.'),'field error');
      assert.equal(field.getAttribute('aria-invalid'),'true');
      assert.deepEqual(calls.map(c=>c.path),[pathFor(project)]);
      assert.ok(button(first)&&!find('h1','Trace details'));
    }
    type(field,known);pendingList={};
    (await action('Next page')).click();
    await until(()=>pendingList.arrived&&button('Open trace')?.disabled,'pending list disables direct open');
    field.form.dispatchEvent(new window.Event('submit',{bubbles:true,cancelable:true}));
    assert.deepEqual(calls.map(c=>c.path),[pathFor(project),pathFor(project)]);
    pendingList.release();pendingList=null;
    await action(second);
    const before=calls.length, pageQuery=calls.at(-1).query;
    assert.equal(pageQuery.pageToken,opaque);assert.equal(button('Next page').disabled,true);
    assert.ok(!button(known)&&!button(first));
    type(await input('Trace ID'),'  '+known.toUpperCase()+'  ');
    (await action('Open trace')).click();await head('Trace details');
    await until(()=>has('saved native-shape observation')&&has('18446744073709551615'),'exact saved direct detail');
    assert.equal(calls.length,before+1);assert.equal(calls.at(-1).path,pathFor(project,known));
    (await action('Refresh trace')).click();
    await until(()=>has('saved native-shape observation'),'refresh reuses selected direct trace');
    assert.equal(calls.length,before+2);assert.equal(calls.at(-1).path,pathFor(project,known));
    (await action('Back to traces')).click();await action(second);
    assert.equal(calls.length,before+2);assert.ok(!has('saved native-shape observation')&&button('Next page').disabled);
    assert.ok(find('h1','Trace explorer')&&has('Page 2'));

    delayed={path:pathFor(project,known)};
    (await action('Open trace')).click();await until(()=>delayed.arrived,'old direct request arrived');
    (await action('Back to traces')).click();await action(second);assert.ok(delayed.signal.aborted);
    type(await input('Trace ID'),missing);(await action('Open trace')).click();
    await until(()=>has('404: The saved trace does not exist.'),'missing native-style response');
    delayed.release();delayed=null;
    await delay(30);assert.ok(!has('late retired observation')&&has('404: The saved trace does not exist.'));
    (await action('Back to traces')).click();await action(second);
    assert.equal(calls.length,before+4);
    await action('Previous page');
    deny=true;type(await input('Trace ID'),known);(await action('Open trace')).click();
    await until(()=>has('403: The local project owner is required.'),'owner reader refusal');
    assert.ok(!has('saved native-shape observation'));
    (await action('Back to traces')).click();(await action('Previous page')).click();await action(first);
    const {pageToken,...sameRange}=pageQuery;assert.deepEqual(calls.at(-1).query,sameRange);

    deny=false;listFailure=true;
    (await action('Refresh traces')).click();
    await until(()=>has('400: Trace list interval is invalid.'),'list error');
    const afterListFailure=calls.length;
    type(await input('Trace ID'),known);(await action('Open trace')).click();
    await until(()=>has('saved native-shape observation'),'lookup remains usable after list failure');
    assert.ok(!has('400: Trace list interval is invalid.'));
    (await action('Back to traces')).click();
    await until(()=>has('400: Trace list interval is invalid.')&&has('No traces loaded.'),'back restores the list failure');
    assert.equal(calls.length,afterListFailure+1);
    listFailure=false;delayed={path:pathFor(project,known)};
    (await action('Open trace')).click();await until(()=>delayed.arrived,'old project direct request arrived');
    window.localStorage.setItem('tenkacloud-simulator-locale','ja');
    window.mount(peer,adapter(peer),cap(peer));
    const japanese=await input('トレース ID');assert.equal(japanese.value,'');
    assert.ok(delayed.signal.aborted);delayed.release();delayed=null;
    type(japanese,known);(await action('トレースを開く')).click();await head('トレースの詳細');
    await until(()=>has('peer fixture observation'),'new project detail');
    assert.ok(!has('late retired observation')&&!has('saved native-shape observation'));
    assert.equal(calls.at(-1).path,pathFor(peer,known));
    assert.deepEqual(faults,[]);
  }finally{
    pendingList?.release?.();delayed?.release?.();window.unmount();window.close();
  }
});
