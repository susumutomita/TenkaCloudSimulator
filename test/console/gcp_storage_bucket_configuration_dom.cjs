// Mount the actual Cloud Storage view. This controlled in-memory transport
// checks interaction and stale-result behavior only, not DOM layout or cloud I/O.
const assert = require('node:assert/strict');
const {createRequire} = require('node:module');
const path = require('node:path');
const {test} = require('node:test');
const {JSDOM} = require(process.env.JSDOM_MODULE || 'jsdom');
const consoleDir = path.resolve(__dirname, '../../tools/console');
const {build} = createRequire(path.join(consoleDir, 'package.json'))('esbuild');
const collection = '/_simulator/providers/gcp/storage/v1/b';
const project = 'team-one';
const projectNumber = '100000000001';
const record = (name, location, number = projectNumber) => ({kind: 'storage#bucket', id: name, name,
  projectNumber: number, location, storageClass: 'STANDARD', metageneration: '1',
  timeCreated: '2026-12-01T05:06:07.123Z', updated: '2026-12-01T05:06:07.123Z'});
const alpha = record('sample-alpha', 'US');
const beta = record('sample-beta', 'EU');
const pause = () => new Promise(resolve => setTimeout(resolve, 8));
async function until(check, label) {
  for (let i = 0; i < 250; i++) { const item = check(); if (item) return item; await pause(); }
  assert.fail(label);
}
const response = (value, ok = true) => ({ok, json: async () => value});

async function compiled() {
  const {outputFiles} = await build({absWorkingDir: consoleDir, bundle: true, platform:'browser', format:'iife', write:false,
    loader:{'.css':'empty'}, define:{'process.env.NODE_ENV':'"production"'},
    stdin:{resolveDir: consoleDir, contents:`import React from 'react';import {createRoot} from 'react-dom/client';
      import {LocaleProvider,useLocale} from './src/i18n.jsx';import Storage from './src/gcp-storage.jsx';
      function Locale(){const {setLocale}=useLocale();return React.createElement('button',{onClick:()=>setLocale('ja')},'日本語');}
      const root=createRoot(document.getElementById('root'));
      const original=(path,options)=>window.nativeRead(path,options);
      const alternate=(path,options)=>window.otherRead(path,options);
      window.mountStorage=(project,wrong=false)=>root.render(React.createElement(LocaleProvider,null,
        React.createElement(Locale),React.createElement(Storage,{project,request:wrong?alternate:original})));
      window.unmountStorage=()=>root.unmount();`
    }});
  return outputFiles[0].text;
}

test('Objects remains default; keyboard activates Configuration explicitly, with bounded retry and locale-independent data', async () => {
  const {window:w} = new JSDOM('<main id="root"></main>', {url:'http://127.0.0.1/', runScripts:'outside-only', pretendToBeVisual:true});
  const d=w.document, calls=[];
  const button=name=>[...d.querySelectorAll('button')].find(node=>node.textContent.trim()===name && !node.closest('[hidden]'));
  const click=async name=>(await until(()=>button(name),name)).click();
  const tab=name=>[...d.querySelectorAll('[role=tab]')].find(node=>node.textContent.trim()===name);
  const config=()=>d.querySelector('section[role=tabpanel]:not([hidden])');
  let reply=()=>response(alpha), pendingSignal, release;
  try {
    w.nativeRead=async(raw, options)=>{
      const url=new URL(raw,w.location.href);
      assert.equal(url.origin,w.location.origin);
      assert.equal(options.method || 'GET','GET'); assert.ok(!('body' in options));
      calls.push(url.pathname);
      if(url.pathname===collection){assert.equal(url.searchParams.get('project'),project); return response({items:[alpha,beta]});}
      if(url.pathname===collection+'/'+alpha.name+'/o')return response({items:[{name:'visible-object',size:'16',contentType:'text/plain',generation:'1'}]});
      if(url.pathname===collection+'/'+beta.name+'/o')return response({items:[]});
      assert.equal(url.search,''); assert.equal(options.redirect,'error');
      assert.ok(url.pathname===collection+'/'+alpha.name||url.pathname===collection+'/'+beta.name);
      pendingSignal=options.signal;
      return url.pathname.endsWith('/'+alpha.name)?reply():response(beta);
    };
    w.eval(await compiled());w.mountStorage(project);
    await click(alpha.name);await until(()=>button('visible-object'),'default objects');
    assert.equal(tab('Objects').getAttribute('aria-selected'),'true');
    assert.deepEqual(calls,[collection,collection+'/'+alpha.name+'/o']);
    const objects=tab('Objects'); objects.focus();
    objects.dispatchEvent(new w.KeyboardEvent('keydown',{key:'ArrowRight',bubbles:true,cancelable:true}));
    assert.equal(d.activeElement,tab('Configuration'));
    assert.equal(tab('Configuration').getAttribute('aria-selected'),'false');
    assert.equal(calls.length,2); // Walking tabs does not request anything.
    await click('Configuration');
    await until(()=>config()?.querySelector('dd'),'live configuration');
    assert.equal(config().id,tab('Configuration').getAttribute('aria-controls'));
    assert.equal(config().getAttribute('aria-labelledby'),tab('Configuration').id);
    assert.equal(tab('Configuration').getAttribute('aria-selected'),'true');
    assert.equal(button('visible-object'),undefined);
    assert.match(config().textContent,/100000000001/);
    assert.match(config().textContent,/2026-12-01T05:06:07.123Z/);
    assert.match(config().textContent,/STANDARD/);
    assert.doesNotMatch(config().textContent,/Storage class.*Edit|Enable retention/);
    reply=()=>response({...alpha, name:'different-bucket'});
    await click('Refresh configuration');await until(()=>config()?.querySelector('[role=alert]'),'mismatched read refused');
    assert.equal(config().querySelector('dl'),null);
    assert.match(config().textContent,/invalid metadata/);
    reply=()=>response(alpha,false);
    await click('Refresh configuration');await until(()=>config()?.textContent.includes('Check access'),'denial refused');
    assert.equal(config().querySelector('dl'),null);
    reply=()=>response(alpha);
    await click('Refresh configuration');await until(()=>config()?.querySelector('dd'),'recovered');
    const callsAfterRetry=calls.length;
    await click('日本語');await until(()=>tab('構成'),'localized tabs');
    assert.match(config().textContent,/プロジェクト番号/);
    assert.equal(calls.length,callsAfterRetry);
    await click('オブジェクト');assert.ok(button('visible-object'));
    assert.equal(calls.length,callsAfterRetry); // Same Objects page, no reset/refetch.
    reply=()=>new Promise(resolve=>{release=()=>resolve(response({...alpha, location:'US-WEST1'}));});
    await click('構成');await until(()=>release,'waiting read started');
    assert.equal(pendingSignal.aborted,false);
    await click('バケット一覧に戻る');assert.equal(pendingSignal.aborted,true);
    await click(beta.name);await click('構成');await until(()=>config()?.querySelector('dd'),'new bucket details');
    release();await pause();
    assert.match(config().textContent,/sample-beta/);assert.doesNotMatch(config().textContent,/sample-alpha|US-WEST1/);
  } finally {release?.();w.unmountStorage?.();w.close();}
});

test('project and authenticated transport changes invalidate old configuration before any new read', async () => {
  const {window:w}=new JSDOM('<main id="root"></main>', {url:'http://127.0.0.1/',runScripts:'outside-only',pretendToBeVisual:true});
  const d=w.document, calls=[];
  const button=name=>[...d.querySelectorAll('button')].find(node=>node.textContent.trim()===name && !node.closest('[hidden]'));
  const click=async name=>(await until(()=>button(name), name)).click();
  let aborted, release;
  try {
    w.nativeRead=async (raw,opts)=>{
      const url=new URL(raw,w.location.href);
      if(url.pathname===collection)return response({items:[alpha]});
      if(url.pathname.endsWith('/o'))return response({items:[]});
      assert.equal(url.pathname,`${collection}/${alpha.name}`);
      aborted=opts.signal;
      return new Promise(resolve=>{release=()=>resolve(response(alpha));});
    };
    w.otherRead=async (raw,opts)=>{
      const url=new URL(raw,w.location.href);calls.push([url.pathname,url.searchParams.get('project')]);
      assert.equal(url.pathname,collection,'old detail must not dispatch with new authority');
      return response({items:[record('new-scope-bucket','US-EAST1','200000000001')]});
    };
    w.eval(await compiled());w.mountStorage(project);
    await click(alpha.name);await click('Configuration');
    await until(()=>release,'prior-scope request started');
    w.mountStorage('team-other',true);
    await until(()=>button('new-scope-bucket'),'new project list');
    assert.equal(aborted.aborted,true);release();await pause();
    assert.equal(button('Configuration'),undefined);
    assert.doesNotMatch(d.body.textContent,/sample-alpha|100000000001/);
    assert.deepEqual(calls,[[collection,'team-other']]);
  } finally {release?.();w.unmountStorage?.();w.close();}
});
