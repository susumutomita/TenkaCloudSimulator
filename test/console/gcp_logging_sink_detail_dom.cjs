// Exact mounted Logging catalog view against separately pinned retained
// authenticated native HTTP and disposable SQLite; not a current full CLI.
const assert = require('node:assert/strict');
const {spawn} = require('node:child_process');
const {createHash,randomBytes} = require('node:crypto');
const {mkdtemp,readFile,rm,writeFile} = require('node:fs/promises');
const {createRequire} = require('node:module');
const {join,resolve,isAbsolute} = require('node:path');
const {tmpdir} = require('node:os');
const {test} = require('node:test');
const {setTimeout:delay} = require('node:timers/promises');
const {JSDOM,VirtualConsole} = require(process.env.JSDOM_MODULE || 'jsdom');
const consoleRoot = resolve(__dirname,'../../tools/console');
const {build} = createRequire(join(consoleRoot,'package.json'))('esbuild');
const project = 'tenkacloud-local';
const endpoint = '/_simulator/providers/gcp/logging/v2/projects/';
const descriptor = '/_simulator/v1/catalog/gcp', capability = '/_simulator/v1/capabilities';
const reference = '/_simulator/docs/gcp-catalog/logging.v2.json';
const login = '/_simulator/login', owner = 'simulator-admin', reader = 'logging-fixture-reader';
const primary = 'Saved.Sink_1', minimal = 'Minimal.Sink';
const collection = endpoint+project+'/sinks', exclusions = endpoint+project+'/exclusions';
const direct = collection+'/'+primary, minimalGet = collection+'/'+minimal, other = exclusions+'/'+primary;
const sink = {name:primary,destination:'logging.googleapis.com/projects/example-destination/locations/global/buckets/archive',
  description:'Production alerts\nKeep the saved description.',filter:'severity>=WARNING\nresource.type="global"',disabled:false,
  exclusions:[{name:'local.debug',description:'Saved only',filter:'severity=DEBUG',disabled:true},
    {name:'service-note',filter:'textPayload:"<example>"'}]};
async function until(read,label){
  for(let end=Date.now()+6000;Date.now()<end;){const value=read();if(value)return value;await delay(20);}
  assert.fail(label);
}

test('Cloud Logging opens only the existing scoped saved sink detail', {timeout:50000}, async()=>{
  const binary=process.env.SIMULATOR_BINARY,digest=process.env.SIMULATOR_BINARY_SHA256;
  assert.ok(isAbsolute(binary || '') && /^[a-f0-9]{64}$/.test(digest || ''));
  assert.equal(createHash('sha256').update(await readFile(binary)).digest('hex'),digest);
  const program=(await build({absWorkingDir:consoleRoot,bundle:true,platform:'browser',format:'iife',write:false,
    loader:{'.css':'empty'},define:{'process.env.NODE_ENV':'"production"'},stdin:{resolveDir:consoleRoot,loader:'jsx',contents:
      "import React from 'react';import {createRoot} from 'react-dom/client';import View from './src/gcp-catalog.jsx';"
      +"import Shell from './src/gcp-console-shell.jsx';import {LocaleProvider} from './src/i18n.jsx';"
      +"const root=createRoot(document.getElementById('root'));window.mount=(key,request,catalog)=>root.render("
      +"<LocaleProvider key={key}><Shell product='Service catalog'><View request={request} catalog={catalog}/></Shell></LocaleProvider>);"
      +"window.unmount=()=>root.unmount();"}})).outputFiles[0].text;
  const dir=await mkdtemp(join(tmpdir(),'tcs-logging-sink-dom-'));
  const token=randomBytes(32).toString('hex'),tokenFile=join(dir,'fixture-token');
  const paths=new Set([descriptor,capability,reference,login,collection,exclusions,direct,minimalGet,other,
    endpoint+'other-project/sinks/'+primary,
    '/_simulator/providers/gcp/alloydb/v1/projects/'+project+'/locations/us-central1/clusters']);
  let child,exit,cookie,origin,window,held,override,deny;
  const calls=[],errors=[],detailRequests=[],owned=new Set();
  async function raw(path,{method='GET',headers={},body}={},session=cookie){
    const url=new URL(path,origin);
    assert.equal(url.href,origin+path);assert.ok(paths.has(url.pathname),url.pathname);
    assert.ok(!url.hash && [...url.searchParams].every(([k,v])=>k==='updateMask'&&v==='filter'));
    const h=new Headers(headers);h.set('Origin',origin);if(session)h.set('Cookie',session);
    return fetch(url,{method,headers:h,body,redirect:path===login?'manual':'error',signal:AbortSignal.timeout(6000)});
  }
  async function native(path,{method='GET',value,status=200,actor=owner}={}){
    const r=await raw(path,{method,headers:{'Content-Type':'application/json','X-Simulator-Principal':actor},
      body:value===undefined?undefined:JSON.stringify(value)});
    const body=await r.text();assert.equal(r.status,status,method+' '+path+' '+(r.ok?'':body));
    return body?JSON.parse(body):null;
  }
  async function start(){
    cookie=null;child=spawn(binary,['--listen','127.0.0.1:0','--state',join(dir,'fixture.sqlite'),'--token-file',tokenFile],
      {cwd:dir,env:{HOME:dir,TMPDIR:dir,PATH:'/nonexistent'},stdio:['ignore','pipe','ignore']});
    let out='',spawnError;
    child.stdout.on('data',v=>out=(out+v).slice(-8192));
    exit=new Promise(done=>{child.once('exit',done);child.once('error',err=>{spawnError=err;done(-1);});});
    origin=await until(()=>{if(spawnError)throw spawnError;assert.equal(child.exitCode,null);
      return /^AWS simulation endpoint (http:\/\/127\.0\.0\.1:[1-9][0-9]*)$/m.exec(out)?.[1];},'numeric endpoint');
    const signed=await raw(login,{method:'POST',body:new URLSearchParams({token})},'');
    assert.equal(signed.status,303);const [header]=signed.headers.getSetCookie();assert.match(header,/; HttpOnly(?:;|$)/i);
    await signed.arrayBuffer();cookie=header.split(';',1)[0];
  }
  async function stop(){
    if(!child?.pid)return;
    child.kill('SIGTERM');const timer=setTimeout(()=>child.kill('SIGKILL'),3500);
    try{assert.equal(await exit,0);}finally{clearTimeout(timer);child=null;}
  }
  function hold(path){const h={path};h.pending=new Promise(resolve=>{h.release=resolve;});held=h;return h;}
  async function request(path,options={}){
    assert.equal(options.method||'GET','GET','the browser must not write');
    if(path===direct||path===minimalGet)detailRequests.push([options.method,options.redirect,options.body]);
    const headers=new Headers(options.headers);assert.equal(headers.has('X-Simulator-Principal'),false);
    assert.equal(headers.has('X-Simulator-Token'),false);headers.set('X-Simulator-Principal',deny===path?reader:owner);
    const res=await raw(path,{...options,headers});calls.push({path,status:res.status});
    if(!res.ok){const e=await res.json();throw Error(res.status+': '+e.error.status);}
    if(held?.path===path&&!held.arrived){const h=held;h.arrived=true;await h.pending;h.released=true;}
    if(override?.path===path){await res.arrayBuffer();return new Response(JSON.stringify(override.body),{status:200});}
    return res;
  }
  try{
    await writeFile(tokenFile,token+'\n',{mode:0o600});await start();
    for(const [path,value] of [[collection,sink],[collection,{name:minimal,destination:'storage.googleapis.com/example'}],
      [exclusions,{name:primary,filter:'severity=NOTICE',description:'This is a separate project exclusion.'}]]){
      await native(path,{method:'POST',value});owned.add(path+'/'+value.name);
    }
    await stop();await start();
    const saved=await native(direct);for(const [k,v] of Object.entries(sink))assert.deepEqual(saved[k],v);
    assert.equal(saved.writerIdentity,undefined);
    const catalog=(await native(capability)).gcpCatalog;
    assert.equal(catalog.project,project);assert.equal(catalog.descriptors,descriptor);
    assert.equal(catalog.apis.find(api=>api.name==='logging').reference,reference);
    const spec=await native(reference);
    assert.equal(spec.paths['/v2/projects/{projectsId}/sinks/{sinksId}'].get.operationId,'logging.projects.sinks.get');
    assert.equal((await native(direct,{actor:reader,status:403})).error.status,'PERMISSION_DENIED');
    assert.equal((await native(endpoint+'other-project/sinks/'+primary,{status:403})).error.status,'PERMISSION_DENIED');
    const unauth=await raw(direct,{},'');assert.equal(unauth.status,401);await unauth.arrayBuffer();
    window=new JSDOM('<div id="root"></div>',{url:origin+'/_simulator/console/',runScripts:'outside-only',pretendToBeVisual:true,
      virtualConsole:new VirtualConsole().on('jsdomError',e=>errors.push(e.message)).on('error',e=>errors.push(e))}).window;
    window.eval(program);const d=window.document;
    const element=(selector,label)=>[...d.querySelectorAll(selector)].find(n=>n.textContent.trim()===label);
    const button=label=>element('button',label),ready=label=>{const b=button(label);return b&&!b.disabled&&b;};
    async function click(label){(await until(()=>ready(label),'enabled '+label)).click();}
    const control=label=>element('label',label)?.control;
    function select(label,value){const c=control(label);assert.ok(c&&!c.disabled);
      c.value=value;c.dispatchEvent(new window.Event('change',{bubbles:true}));}
    const rawDetail=()=>d.querySelector('pre[aria-label="Resource JSON"]');
    const detail=()=>rawDetail()&&JSON.parse(rawDetail().textContent);
    const panel=()=>element('h3','Sink configuration')?.parentElement;
    const text=value=>d.body.textContent.includes(value);
    window.mount(owner,request,catalog);
    await until(()=>[...(control('API')?.options||[])].some(o=>o.value==='logging'),'native catalog discovery');
    select('API','logging');await until(()=>ready(primary),'settled sink list');
    assert.ok(!calls.some(c=>c.path===direct),'list does not request sink details');
    let index=calls.length;
    await click(primary);await until(()=>detail()?.name===primary,'existing native detail');
    assert.ok(panel(),'native saved details visible only as raw JSON');
    const p=panel();assert.deepEqual(detail(),saved);assert.deepEqual(calls.slice(index),[{path:direct,status:200}]);
    assert.deepEqual(detailRequests,[['GET','error',undefined]]);
    assert.ok(p.textContent.includes(sink.destination)&&p.textContent.includes(sink.filter));
    for(const e of sink.exclusions)assert.ok(p.textContent.includes(e.name)&&p.textContent.includes(e.filter));
    assert.ok(p.textContent.includes('does not route'));assert.equal(p.querySelector('a,button,input,select,example'),null);
    await click('Back to list');await click(minimal);await until(()=>detail()?.name===minimal,'minimal signed read');
    assert.ok(panel().textContent.includes('Not set')&&panel().textContent.includes('No saved exclusions'));
    await click('Back to list');
    await native(direct+'?updateMask=filter',{method:'PATCH',value:{filter:'severity>=ERROR'}});
    const fresh=await native(direct);assert.equal(fresh.filter,'severity>=ERROR');
    await click(primary);await until(()=>detail()?.filter===fresh.filter,'detail refresh comes from saved native state');
    assert.ok(panel().textContent.includes(fresh.filter)&&!panel().textContent.includes(sink.filter));await click('Back to list');
    override={path:direct,body:{...fresh,exclusions:[{filter:3}]}};
    await click(primary);await until(()=>panel()?.textContent.includes('could not be read'),'incomplete declaration is explicit');
    assert.ok(rawDetail()&&!panel().textContent.includes(fresh.destination));override=undefined;await click('Back to list');
    override={path:direct,body:{...fresh,name:minimal}};
    await click(primary);await until(()=>text('did not match the selected sink'),'mismatched response rejected');
    assert.equal(rawDetail(),null);assert.equal(panel(),undefined);override=undefined;
    deny=direct;await click(primary);await until(()=>text('403: PERMISSION_DENIED'),'actual native detail rejection');
    assert.equal(rawDetail(),null);assert.equal(panel(),undefined);deny=undefined;
    const old=hold(direct);await click(primary);await until(()=>old.arrived,'old detail request held');
    select('Resource type','exclusions');
    await until(()=>control('Resource type')?.value==='exclusions' && !button(minimal) &&
      calls.some(c=>c.path===exclusions) && ready(primary),'settled same-name project exclusion');
    index=calls.length;await click(primary);await until(()=>detail()?.description==='This is a separate project exclusion.','ordinary exclude detail');
    old.release();await until(()=>old.released,'old response released');await delay(35);
    assert.deepEqual(calls.slice(index),[{path:other,status:200}]);assert.equal(panel(),undefined);
    assert.equal(detail()?.description,'This is a separate project exclusion.');await click('Back to list');
    const pending=hold(collection);select('Resource type','sinks');await until(()=>pending.arrived,'new sink list held');
    const oldRow=button(primary);assert.ok(oldRow?.disabled,'old exclusion row is not a current sink');
    oldRow.click();assert.equal(rawDetail(),null);assert.deepEqual(calls.slice(index+1),[{path:collection,status:200}]);
    pending.release();await until(()=>ready(primary),'current sink selectable');
    await native(direct,{method:'DELETE'});owned.delete(direct);
    await click(primary);await until(()=>text('404: NOT_FOUND'),'actual missing read after list');
    assert.equal(rawDetail(),null);assert.equal(panel(),undefined);assert.deepEqual(errors,[]);
  }finally{
    held?.release?.();if(window){window.unmount();window.close();}
    try{
      if(child)for(const path of owned)await native(path,{method:'DELETE'});
      if(child){assert.deepEqual((await native(collection)).sinks,[]);assert.deepEqual((await native(exclusions)).exclusions,[]);}
    }finally{try{await stop();}finally{await rm(dir,{recursive:true,force:true});}}
  }
});
