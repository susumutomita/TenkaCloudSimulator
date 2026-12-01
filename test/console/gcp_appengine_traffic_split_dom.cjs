// Focused real local Admin API/SQLite console regression. No app request is served.
const assert = require('node:assert/strict');
const test = require('node:test');
const {spawn} = require('node:child_process');
const {randomBytes, createHash} = require('node:crypto');
const {mkdtemp, readFile, rm, writeFile} = require('node:fs/promises');
const {join, resolve, isAbsolute} = require('node:path');
const {tmpdir} = require('node:os');
const {createRequire} = require('node:module');
const {setTimeout: delay} = require('node:timers/promises');
const {JSDOM, VirtualConsole} = require(process.env.JSDOM_MODULE || 'jsdom');
const tools = resolve(__dirname, '../../tools/console');
const {build} = createRequire(join(tools,'package.json'))('esbuild');
const sha = bytes => createHash('sha256').update(bytes).digest('hex');
const prefix = '/_simulator/providers/gcp/', endpoint = prefix + 'appengine/';
const project = 'tenkacloud-local', app = endpoint + 'v1/apps/' + project;
const versions = '/versions', services = app + '/services';
const conflictingLabels = ['method', 'title', 'help'];
const defaults = services + '/default', peer = services + '/api';
const bucket = 'appengine-split-fixture', object = 'main.py', objectURL = 'https://storage.googleapis.com/' + bucket + '/' + object;
const caps = '/_simulator/v1/capabilities', login = '/_simulator/login', access = '/_simulator/v1/access';
const principal = 'appengine-split-peer';
const source = Buffer.from('def app(environ, start_response):\n    start_response("200 OK", [])\n    return [b"fixture"]\n');
const patchBody = (shardBy, allocations) => ({split:{shardBy,allocations}});
async function until(read, message) {
  for (const end=Date.now()+6000; Date.now()<end;) { const value=read(); if(value)return value; await delay(20); }
  assert.fail(message);
}

test('App Engine split is an exact saved service configuration, not an optimistic update or a replay', {timeout:40000}, async () => {
  const binary=process.env.SIMULATOR_BINARY;
  assert.ok(isAbsolute(binary || '') && /^[0-9a-f]{64}$/.test(process.env.SIMULATOR_BINARY_SHA256 || ''));
  assert.equal(sha(await readFile(binary)),process.env.SIMULATOR_BINARY_SHA256);
  const bundle=(await build({absWorkingDir:tools,bundle:true,format:'iife',platform:'browser',write:false,
    define:{'process.env.NODE_ENV':'"production"'},loader:{'.css':'empty'},stdin:{resolveDir:tools,
      contents:"import React from 'react';import {createRoot} from 'react-dom/client';import View from './src/gcp-appengine.jsx';"
        +"const app=createRoot(document.getElementById('root'));window.mount=(key,request,capability)=>"
        +"app.render(React.createElement(View,{key,request,appEngine:capability}));window.unmount=()=>app.unmount();"}})).outputFiles[0].text;
  const dir=await mkdtemp(join(tmpdir(),'appengine-traffic-split-'));
  const token=randomBytes(32).toString('hex'), tokenFile=join(dir,'fixture-token');
  let proc, exit, origin, ownerCookie, peerCookie, window, unhold;
  async function stop() {
    if (!proc?.pid) return;
    if (proc.exitCode===null&&proc.signalCode===null) proc.kill('SIGTERM');
    const alarm=setTimeout(()=>proc.kill('SIGKILL'),3000);
    try { assert.equal(await exit,0); } finally { clearTimeout(alarm); proc=null; }
  }
  async function raw(path, {method='GET',body,headers={},signal}={}, auth=ownerCookie) {
    const target=new URL(path,origin);
    assert.equal(target.origin,origin);
    assert.ok(!target.hash&&!target.username&&!target.password);
    assert.ok([caps,login,access,prefix+'storage/v1/b',prefix+'upload/storage/v1/b/'+bucket+'/o',endpoint+'v1/apps',
      app,services,defaults,peer,defaults+versions,defaults+versions+'/v2',peer+versions,app+'/firewall/ingressRules'].includes(target.pathname),target.pathname);
    const h=new Headers(headers);
    h.set('Origin',origin); if(auth) h.set('Cookie',auth);
    const controller=new AbortController(), abort=()=>controller.abort();
    if(signal?.aborted)abort(); else signal?.addEventListener('abort',abort,{once:true});
    try {
      return await fetch(target,{method,headers:h,redirect:path===login?'manual':'error',body,
        signal:AbortSignal.any([controller.signal,AbortSignal.timeout(4000)])});
    } finally { signal?.removeEventListener('abort',abort); }
  }
  async function session(accessToken) {
    const response=await raw(login,{method:'POST',body:new URLSearchParams({token:accessToken})},'');
    assert.equal(response.status,303);
    const [cookie]=response.headers.getSetCookie(); assert.match(cookie,/; HttpOnly(?:;|$)/i);
    assert.ok(!cookie.includes(accessToken)); await response.arrayBuffer();
    return cookie.split(';',1)[0];
  }
  async function start() {
    ownerCookie=null;
    proc=spawn(binary,['--listen','127.0.0.1:0','--state',join(dir,'state.sqlite'),'--token-file',tokenFile],
      {cwd:dir,env:{HOME:dir,TMPDIR:dir,PATH:'/nonexistent'},stdio:['ignore','pipe','ignore']});
    let output='', spawnError;
    exit=new Promise(done=>{proc.once('exit',done);proc.once('error',e=>{spawnError=e;done(-1);});});
    proc.stdout.on('data',v=>{output=(output+v).slice(-8192);});
    origin=await until(()=>{
      if (spawnError) throw spawnError;
      assert.equal(proc.exitCode,null);
      return /^AWS simulation endpoint (http:\/\/127\.0\.0\.1:[1-9][0-9]*)$/m.exec(output)?.[1];
    },'numeric loopback');
    ownerCookie=await session(token);
  }
  async function native(path, method='GET', value, status=200, auth=ownerCookie, extra={}, json=true) {
    const response=await raw(path,{method,body:value===undefined?undefined:json?JSON.stringify(value):value,
      headers:{'Content-Type':json?'application/json':'text/x-python',...extra}},auth);
    const data=await response.json();
    assert.equal(response.status,status,JSON.stringify(data));
    return data;
  }
  const saved=(target=defaults)=>native(target).then(reply=>reply.split);
  const patch=(body,target=defaults)=>native(target+'?updateMask=split','PATCH',body);
  const main = (name, target=defaults)=>native(target+versions,'POST',{id:name,runtime:'python312',
    deployment:{files:{[object]:{sourceUrl:objectURL,sha1Sum:createHash('sha1').update(source).digest('hex')}}}});

  try {
    await writeFile(tokenFile,token+'\n',{mode:0o600}); await start();
    assert.equal((await raw(defaults,{method:'GET'},'')).status,401);
    const {gcpAppEngine:capability}=await native(caps);
    assert.equal(capability.endpoint,endpoint); assert.equal(capability.project,project);
    assert.ok(['apps.services.get','apps.services.patch'].every(m=>capability.methods.includes(m)));
    await native(endpoint+'v1/apps','POST',{id:project,locationId:'us-central'});
    await native(prefix+'storage/v1/b?project='+project,'POST',{name:bucket});
    await native(prefix+'upload/storage/v1/b/'+bucket+'/o?uploadType=media&name='+object,'POST',source,200,ownerCookie,{},false);
    await main('v1'); await main('v2'); await main('v1',peer);
    for (const id of conflictingLabels) await main(id);
    const accessToken=await native(access,'POST',{Principal:principal},200,'',{'X-Simulator-Token':token});
    peerCookie=await session(accessToken.AccessToken);
    assert.equal((await raw(defaults,{method:'GET'},peerCookie)).status,403);

    const errors=[], calls=[];
    window=new JSDOM('<div id="root"></div>',{url:origin+'/',runScripts:'outside-only',pretendToBeVisual:true,
      virtualConsole:new VirtualConsole().on('jsdomError',e=>errors.push(e.message))}).window;
    window.localStorage.setItem('tenkacloud-simulator-locale','en');
    let denyVerification=false, holdRead=false;
    const request=async(path, opts={})=>{
      assert.ok(path.startsWith(endpoint));
      const method=opts.method || 'GET';
      const response=await raw(path,{...opts,method},denyVerification&&method==='GET'&&path===defaults?peerCookie:ownerCookie);
      calls.push([method,path,response.status,opts.body===undefined?null:JSON.parse(opts.body)]);
      if(holdRead&&method==='GET'&&path===defaults) await new Promise(release=>{unhold=release;});
      if(!response.ok){ const failure=await response.json(); throw Error(response.status+': '+failure.error?.message); }
      return response;
    };
    window.eval(bundle);
    const doc=window.document, buttons=()=>[...doc.querySelectorAll('button')];
    const button=label=>buttons().find(el=>el.textContent.trim()===label);
    const action=label=>until(()=>{const el=button(label);return el&&!el.disabled&&el;},'active '+label);
    const text=value=>doc.body.textContent.includes(value);
    const has=value=>until(()=>text(value),'message '+value);
    const field=label=>[...doc.querySelectorAll('label')].find(el=>el.textContent.trim()===label)?.control;
    const set=(label,value)=>{
      const el=field(label);assert.ok(el);
      const ctor=el.tagName==='SELECT'?window.HTMLSelectElement:window.HTMLInputElement;
      Object.getOwnPropertyDescriptor(ctor.prototype,'value').set.call(el,value);
      el.dispatchEvent(new window.Event(el.tagName==='SELECT'?'change':'input',{bubbles:true}));
    };
    const open=async()=>{(await action('Split traffic')).click();await until(()=>field('Split method'),'saved editor');};
    const back=async()=>{(await action('Back to versions')).click();await action('Split traffic');};
    const draft=(method,a,b)=>{
      set('Split method',method);set('v1 (%)',a);set('v2 (%)',b);
      for (const id of conflictingLabels) set(id+' (%)','0');
    };

    window.mount('owner',request,capability);
    await open(); assert.equal(field('v1 (%)').value,'100'); assert.equal(field('v2 (%)').value,'0');
    assert.ok(field('Split method') instanceof window.HTMLSelectElement);
    for (const id of conflictingLabels) {
      const percent=field(id+' (%)');
      assert.ok(percent instanceof window.HTMLInputElement, id+' (%) label must target its percentage input');
      assert.equal(percent.value,'0');
      assert.equal([...doc.querySelectorAll('[id]')].filter(node=>node.id===percent.id).length,1);
      assert.match(doc.getElementById(percent.getAttribute('aria-describedby')).textContent,/totaling 100%/);
    }
    let before=calls.length;
    draft('IP','87.5','12.5'); await delay(40); assert.ok(button('Save split').disabled);
    assert.equal(calls.length,before); assert.deepEqual(await saved(),{allocations:{v1:1}});

    const first=patchBody('COOKIE',{v1:.875,method:.125});
    draft('COOKIE','87.5','0'); set('method (%)','12.5'); (await action('Save split')).click();
    await has('Saved traffic split verified.');
    assert.ok(text('87.5%')&&text('12.5%'));
    assert.deepEqual(calls.slice(before),[['GET',defaults,200,null],['GET',defaults+versions+'?pageSize=100',200,null],
      ['PATCH',defaults+'?updateMask=split',200,first],['GET',defaults,200,null]]);
    assert.deepEqual(await saved(),first.split); assert.deepEqual(await saved(peer),{allocations:{v1:1}});
    await back(); await has('method 12.5%, v1 87.5%');
    (await action('api')).click();
    await has('Versions of api'); assert.equal(button('Split traffic'),undefined);
    const returnDefault = await action('default'), reentry = calls.length;
    let clickedCurrent = false;
    const whenEnabled = new window.MutationObserver(() => {
      const trigger = button('Split traffic');
      if (!clickedCurrent && text('Versions of default') && trigger && !trigger.disabled) {
        clickedCurrent = true;
        trigger.click();
      }
    });
    // Open at the first committed enabled default action, without waiting a
    // second turn for the scope-retirement effect.
    try {
      whenEnabled.observe(doc.body,{childList:true,subtree:true,attributes:true});
      returnDefault.click();
      await until(()=>clickedCurrent,'committed default action');
      await until(()=>field('Split method'),'fresh default split editor');
    } finally { whenEnabled.disconnect(); }
    assert.deepEqual(calls.slice(reentry).filter(([,path])=>path===defaults),[['GET',defaults,200,null]]);
    assert.ok(!calls.slice(reentry).some(([method])=>method==='PATCH'));

    const outside=patchBody('RANDOM',{v1:.5,v2:.5});
    await patch(outside);
    before=calls.length;
    draft('IP','80','20'); (await action('Save split')).click();
    await has('Nothing was sent.');
    assert.deepEqual(calls.slice(before),[['GET',defaults,200,null]]);
    assert.deepEqual(await saved(),outside.split);
    (await action('Reload saved split')).click();
    await until(()=>field('v1 (%)')?.value==='50','reloaded exact share');

    const setVersionStatus=servingStatus=>native(defaults+versions+'/v2?updateMask=servingStatus','PATCH',{servingStatus});
    await setVersionStatus('STOPPED');
    before=calls.length; draft('RANDOM','75','25'); (await action('Save split')).click();
    await has('A selected version is no longer serving.');
    assert.deepEqual(calls.slice(before),[['GET',defaults,200,null],['GET',defaults+versions+'?pageSize=100',200,null]]);
    assert.deepEqual(await saved(),outside.split); await setVersionStatus('SERVING');

    const requested=patchBody('RANDOM',{v1:.75,v2:.25});
    // The second read is deliberately using a real different, denied session
    // to exercise acknowledgement without verification, not to modify the response.
    const normal=request;
    const denying=async(path,opts)=>{
      const response=await normal(path,opts);
      if(opts?.method==='PATCH'&&path.startsWith(defaults+'?'))denyVerification=true;
      return response;
    };
    // Switch request identity before editing the new draft; its own scope retires.
    window.mount('owner',denying,capability);
    await open();
    draft('RANDOM','75','25'); before=calls.length;
    (await action('Save split')).click();
    await has('Change accepted, but');
    assert.ok(!text('Saved traffic split verified.'));
    assert.deepEqual(calls.slice(before),[['GET',defaults,200,null],['GET',defaults+versions+'?pageSize=100',200,null],
      ['PATCH',defaults+'?updateMask=split',200,requested],['GET',defaults,403,null]]);
    assert.deepEqual(await saved(),requested.split);
    denyVerification=false; before=calls.length;
    (await action('Check saved split')).click();
    await has('Saved traffic split verified.');
    assert.deepEqual(calls.slice(before),[['GET',defaults,200,null]]);
    await back(); await open();

    holdRead=true; before=calls.length;
    draft('IP','60','40'); (await action('Save split')).click();
    await until(()=>unhold,'retired preflight read in flight');
    window.mount('new-scope',request,capability);
    await action('Split traffic'); holdRead=false; unhold(); unhold=null;
    await delay(50);
    assert.ok(!calls.slice(before).some(([method])=>method==='PATCH'));
    assert.ok(!text('Saved traffic split verified.'));
    assert.deepEqual(await saved(peer),{allocations:{v1:1}});
    assert.deepEqual(errors,[]);
    window.unmount(); window.close(); window=null;
    await stop(); await start();
    assert.deepEqual(await saved(),requested.split); assert.deepEqual(await saved(peer),{allocations:{v1:1}});
  } finally {
    unhold?.(); window?.close();
    try { await stop(); } finally { await rm(dir,{recursive:true,force:true}); }
  }
});
