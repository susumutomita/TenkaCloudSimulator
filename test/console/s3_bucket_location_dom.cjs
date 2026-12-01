// Mount the selected bucket's stock Properties component with an explicitly
// pinned local native simulator. Only throwaway empty bucket metadata exists.
const assert = require('node:assert/strict');
const {spawn} = require('node:child_process');
const {createHash,randomBytes} = require('node:crypto');
const {createReadStream} = require('node:fs');
const {mkdtemp,rm,writeFile} = require('node:fs/promises');
const {createRequire} = require('node:module');
const {isAbsolute,join,resolve} = require('node:path');
const {tmpdir} = require('node:os');
const {test} = require('node:test');
const {setTimeout:delay} = require('node:timers/promises');
const {JSDOM,VirtualConsole} = require(process.env.JSDOM_MODULE || 'jsdom');
const consoleRoot=resolve(__dirname,'../../tools/console');
const {build}=createRequire(join(consoleRoot,'package.json'))('esbuild');

const east='fixtures-us-east',tokyo='fixtures.ap-japan',missing='fixtures-missing';
const owner='simulator-admin', denied='s3-location-fixture-reader';
const login='/_simulator/login', capPath='/_simulator/v1/capabilities', specPath='/_simulator/docs/openapi.json';
const ns='http://s3.amazonaws.com/doc/2006-03-01/';
const selected='/'+tokyo+'?location';
const title='Bucket location';
const loc=n=>'/'+n+'?location';
const bodyXML=(localName,value)=>'<'+localName+' xmlns="'+ns+'">'+value+'</'+localName+'>';

async function until(check,message){
  for(let end=Date.now()+6500;Date.now()<end;){
    const value=check();if(value)return value;await delay(15);
  }
  assert.fail(message);
}
async function checkedBinary(){
  const {SIMULATOR_BINARY:file,SIMULATOR_BINARY_SHA256:digest,SIMULATOR_NATIVE_REVISION:revision}=process.env;
  assert.ok(isAbsolute(file||'')&&/^[a-f0-9]{64}$/.test(digest||'')&&/^[a-f0-9]{40}$/.test(revision||''));
  const h=createHash('sha256');let tail='',clean=false,pin=false;
  for await(const chunk of createReadStream(file)){
    h.update(chunk);const data=tail+chunk.toString('latin1');
    clean||=data.includes('build\tvcs.modified=false\n');
    pin||=data.includes('build\tvcs.revision='+revision+'\n');tail=data.slice(-128);
  }
  assert.ok(clean&&pin);assert.equal(h.digest('hex'),digest);
  return file;
}

test('S3 Properties reads the selected bucket location and no fallback or object data', {timeout:60000},async(t)=>{
  const binary=await checkedBinary();
  const source=(await build({absWorkingDir:consoleRoot,bundle:true,platform:'browser',format:'iife',write:false,
    loader:{'.css':'empty'},define:{'process.env.NODE_ENV':'"production"'},stdin:{resolveDir:consoleRoot,loader:'jsx',contents:`
      import React from 'react';import {flushSync} from 'react-dom';import {createRoot} from 'react-dom/client';
      import {LocaleProvider} from './src/i18n.jsx';import View from './src/s3-settings.jsx';
      const root=createRoot(document.getElementById('root'));
      window.mount=(key,bucket,tab,request)=>flushSync(()=>root.render(
        <LocaleProvider key={key}><View bucket={bucket} tab={tab} request={request} onSaving={()=>{}}/></LocaleProvider>));
      window.unmount=()=>root.unmount();
    `}})).outputFiles[0].text;
  const dir=await mkdtemp(join(tmpdir(),'tcs-s3-saved-location-dom-'));
  const token=randomBytes(32).toString('hex'),tokenFile=join(dir,'fixture-token');
  const fixtureNames=[east,tokyo,missing];
  const dataPaths=new Set(fixtureNames.map(n=>'/'+n));
  const routes=new Set([login,capPath,specPath,...dataPaths]);
  const settings=new Set(['location','versioning','tagging','publicAccessBlock']);
  const owned=new Set(),calls=[],faults=[];
  let child,exit,origin,cookie,dom,hold,invalid;
  async function raw(path,{method='GET',headers,body,signal}={},session=cookie){
    const url=new URL(path,origin);
    assert.equal(url.href,origin+path);
    assert.ok(routes.has(url.pathname),'only fixture endpoints');
    if(url.search)assert.ok(dataPaths.has(url.pathname)&&settings.has(url.search.slice(1)),'one native metadata selector');
    const h=new Headers(headers);h.set('Origin',origin);if(session)h.set('Cookie',session);
    const bridge=new AbortController(),cancel=()=>bridge.abort();
    if(signal?.aborted)cancel();else signal?.addEventListener('abort',cancel,{once:true});
    try{return await fetch(url,{method,headers:h,body,redirect:path===login?'manual':'error',
      signal:AbortSignal.any([bridge.signal,AbortSignal.timeout(6500)])});}
    finally{signal?.removeEventListener('abort',cancel);}
  }
  async function start(){
    cookie=null;
    child=spawn(binary,['--listen','127.0.0.1:0','--state',join(dir,'fixture.sqlite'),'--token-file',tokenFile],
      {cwd:dir,env:{HOME:dir,TMPDIR:dir,PATH:'/nonexistent'},stdio:['ignore','pipe','ignore']});
    let stdout='',failure;
    child.stdout.on('data',chunk=>stdout=(stdout+chunk).slice(-8192));
    exit=new Promise(done=>{child.once('exit',done);child.once('error',e=>{failure=e;done(-1);});});
    origin=await until(()=>{if(failure)throw failure;assert.equal(child.exitCode,null);
      return /^AWS simulation endpoint (http:\/\/127\.0\.0\.1:[1-9][0-9]*)$/m.exec(stdout)?.[1];},'numeric listener');
    const r=await raw(login,{method:'POST',body:new URLSearchParams({token})},'');assert.equal(r.status,303);
    const [header]=r.headers.getSetCookie();assert.match(header,/; HttpOnly(?:;|$)/i);await r.arrayBuffer();
    cookie=header.split(';',1)[0];
  }
  async function stop(){
    if(!child?.pid)return;
    child.kill('SIGTERM');const timer=setTimeout(()=>child.kill('SIGKILL'),3500);
    try{assert.equal(await exit,0);}finally{clearTimeout(timer);child=null;}
  }
  async function native(path,{method='GET',actor=owner,body,status=200}={}){
    const response=await raw(path,{method,body,headers:{'X-Simulator-Principal':actor,'Content-Type':'application/xml'}});
    assert.equal(response.status,status,method+' '+path);
    return response.text();
  }
  function requestFor(actor){
    return async(path,opts={})=>{
      const method=opts.method??'GET';
      assert.equal(method,'GET');assert.equal(opts.body,undefined);
      assert.ok(dataPaths.has(path.split('?',1)[0])&&settings.has(path.split('?')[1]),'settings GET only');
      if(path.endsWith('?location'))assert.equal(opts.redirect,'error');
      const h=new Headers(opts.headers);
      assert.ok(!h.has('X-Simulator-Token')&&!h.has('Authorization')&&!h.has('X-Simulator-Principal'));
      h.set('X-Simulator-Principal',actor);
      const r=await raw(path,{...opts,headers:h});
      calls.push({path,status:r.status,actor,method,signal:opts.signal});
      if(!r.ok){const xml=new dom.window.DOMParser().parseFromString(await r.text(),'application/xml');
        throw Error((xml.querySelector('Code')?.textContent||r.status)+': fixture native error');}
      if(hold?.path===path&&!hold.arrived){
        const claim=hold;claim.arrived=true;claim.signal=opts.signal;
        await claim.pending;claim.released=true;
      }
      if(invalid&&path===selected){await r.arrayBuffer();return new Response(invalid,{status:200});}
      return r;
    };
  }
  function holdRead(path){
    const claim={path};claim.pending=new Promise(resolve=>{claim.release=resolve;});hold=claim;return claim;
  }

  try{
    await writeFile(tokenFile,token+'\n',{mode:0o600});await start();
    await native('/'+east,{method:'PUT'});owned.add(east);
    await native('/'+tokyo,{method:'PUT',body:bodyXML('CreateBucketConfiguration','<LocationConstraint>ap-northeast-1</LocationConstraint>')});
    owned.add(tokyo);
    await stop();await start();
    assert.match(await native(selected),/>ap-northeast-1<\/LocationConstraint>/);
    assert.match(await native(loc(east)),/<LocationConstraint[^>]*><\/LocationConstraint>/);
    assert.match(await native(selected,{actor:denied,status:403}),/<Code>AccessDenied<\/Code>/);
    assert.match(await native(loc(missing),{status:404}),/<Code>NoSuchBucket<\/Code>/);
    const auth=await raw(selected,{},'');assert.equal(auth.status,401);await auth.arrayBuffer();
    const cap=JSON.parse(await native(capPath));
    assert.ok(cap.operations.includes('GetBucketLocation'));
    const spec=JSON.parse(await native(specPath));
    assert.ok(spec.paths['/{bucket}'].get.parameters.some(p=>p.name==='location'));

    dom=new JSDOM('<div id="root"></div>',{url:origin+'/_simulator/console/',runScripts:'outside-only',pretendToBeVisual:true,
      virtualConsole:new VirtualConsole().on('jsdomError',e=>faults.push(e.message)).on('error',()=>faults.push('browser console error'))});
    const w=dom.window,d=w.document;
    Object.assign(w,{matchMedia:query=>({matches:false,media:query,addListener(){},removeListener(){},addEventListener(){},removeEventListener(){}}),
      ResizeObserver:class{observe(){} unobserve(){} disconnect(){}}});
    w.eval(source);
    const ownerRequest=requestFor(owner);
    const count=path=>calls.filter(c=>c.path===path).length;
    const pane=()=>d.querySelector('section[aria-label="'+title+'"]');
    const has=text=>d.body.textContent.includes(text);
    const scope='same-settings-instance';
    w.mount(scope,tokyo,'properties',ownerRequest);
    await until(()=>has('Bucket Versioning')&&has('Disabled')&&has('No tags'),'unchanged mounted versioning and tag reads');
    assert.ok(pane(),'selected S3 Properties needs native bucket location');
    await until(()=>pane().textContent.includes('ap-northeast-1'),'confirmed native saved region');
    assert.equal(count(selected),1);
    assert.equal(pane().querySelector('button,a,input,textarea'),null);
    const old=holdRead(loc(east));
    w.mount(scope,east,'properties',ownerRequest);
    await until(()=>old.arrived,'native default-region reply held');
    assert.equal(pane().textContent.includes('ap-northeast-1'),false,'previous bucket region hidden immediately');
    w.mount(scope,tokyo,'properties',ownerRequest);
    await until(()=>pane().textContent.includes('ap-northeast-1'),'new scope confirmed');
    assert.ok(old.signal.aborted,'old read retired');
    old.release();await until(()=>old.released,'retired reply arrived');hold=null;await delay(35);
    assert.equal(pane().textContent.includes('us-east-1'),false);

    const refusedStart=count(selected);
    w.mount(scope,tokyo,'properties',requestFor(denied));
    assert.equal(pane().textContent.includes('ap-northeast-1'),false,'old actor region hidden immediately');
    await until(()=>pane()?.textContent.includes('Bucket location could not be read.'),'native denial is unavailable');
    assert.equal(count(selected),refusedStart+1);
    assert.ok(calls.some(x=>x.path===selected&&x.actor===denied&&x.status===403));
    assert.ok(!pane().textContent.includes('us-east-1')&&!pane().textContent.includes('ap-northeast-1'));
    w.mount(scope,east,'properties',ownerRequest);
    await until(()=>pane().textContent.includes('us-east-1'),'valid native empty constraint maps to us-east-1');

    const locationCalls=()=>calls.filter(c=>c.path.endsWith('?location')).length;
    const prior=locationCalls();
    w.mount('permissions',tokyo,'permissions',ownerRequest);
    await until(()=>has('Block public access (bucket settings)')&&has('On'),'stock Permissions state remains');
    assert.equal(locationCalls(),prior);
    assert.equal(pane(),null);

    w.mount('missing',missing,'properties',ownerRequest);
    await until(()=>pane()?.textContent.includes('Bucket location could not be read.'),'native missing is unavailable');
    assert.ok(calls.some(x=>x.path===loc(missing)&&x.status===404));

    invalid=bodyXML('Error','<Message>not a location</Message>');
    w.mount('malformed',tokyo,'properties',ownerRequest);
    await until(()=>pane()?.textContent.includes('Bucket location could not be read.'),'unexpected XML is not inferred');
    assert.ok(!pane().textContent.includes('us-east-1'));
    invalid=null;
    w.localStorage.setItem('tenkacloud-simulator-locale','ja');
    w.mount('jp',tokyo,'properties',ownerRequest);
    await until(()=>d.querySelector('section[aria-label="バケットの場所"]')?.textContent.includes('ap-northeast-1'),'localized location detail');
    assert.deepEqual(faults,[]);
    t.diagnostic('Native after restart: location 200 with Tokyo/default, selected actor 403, missing 404, unsigned 401; no fallback, no object operation; Versioning, Tags and Permissions preserved.');
  }finally{
    if(hold?.release)hold.release();
    if(dom){try{dom.window.unmount?.();}finally{dom.window.close();}}
    try{
      if(child?.pid&&cookie)for(const name of owned)await native('/'+name,{method:'DELETE',status:204});
    }finally{try{await stop();}finally{await rm(dir,{recursive:true,force:true});}}
  }
});
