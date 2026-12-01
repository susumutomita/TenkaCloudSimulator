// App Hosting declarations only, with authenticated numeric-loopback HTTP and
// a disposable SQLite file. The fixture never connects, builds or rolls out.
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
const consoleRoot = resolve(__dirname,'../../tools/console');
const {build} = createRequire(join(consoleRoot,'package.json'))('esbuild');

const project='tenkacloud-local', east='us-central1', west='europe-west1';
const owner='simulator-admin', reader='apphosting-fixture-reader';
const descriptor='/_simulator/v1/catalog/gcp', capabilities='/_simulator/v1/capabilities', login='/_simulator/login';
const reference='/_simulator/docs/gcp-catalog/firebaseapphosting.v1.json';
const endpoint='/_simulator/providers/gcp/firebaseapphosting/v1/';
const backendID='web-source', noSource='unconnected', noRoot='repository-root', badSource='bad-source';
const parent=location=>'projects/'+project+'/locations/'+location+'/backends';
const collection=location=>endpoint+parent(location);
const full=(location,id)=>parent(location)+'/'+id;
const direct=(location,id)=>endpoint+full(location,id);
const repo='projects/fictional-fixture/locations/us-central1/connections/local-demo/gitRepositoryLinks/ui-demo.V1+preview@a%2Fb';
const malformedRepo='https://fixture-user:fixture-placeholder@example.invalid/repository';
const eastRoot='apps/web & 文庫 <source>', westRoot='apps/west', title='Saved deployment source';

async function until(check,message) {
  for(let end=Date.now()+6500;Date.now()<end;) {
    const result=check();if(result)return result;await delay(20);
  }
  assert.fail(message);
}
async function checkedBinary() {
  const {SIMULATOR_BINARY:file,SIMULATOR_BINARY_SHA256:digest,SIMULATOR_NATIVE_REVISION:revision}=process.env;
  assert.ok(isAbsolute(file||'')&&/^[a-f0-9]{64}$/.test(digest||'')&&/^[a-f0-9]{40}$/.test(revision||''),
    'an explicitly pinned local simulator binary is required');
  const hash=createHash('sha256');let tail='',clean=false,pin=false;
  for await(const chunk of createReadStream(file)) {
    hash.update(chunk);
    const text=tail+chunk.toString('latin1');
    clean||=text.includes('build\tvcs.modified=false\n');
    pin||=text.includes('build\tvcs.revision='+revision+'\n');
    tail=text.slice(-128);
  }
  assert.ok(clean&&pin);
  assert.equal(hash.digest('hex'),digest);
  return file;
}

test('App Hosting shows only stored source from the selected regional backend Get', {timeout:65000},async()=>{
  const binary=await checkedBinary();
  const program=(await build({absWorkingDir:consoleRoot,bundle:true,platform:'browser',format:'iife',write:false,
    loader:{'.css':'empty'},define:{'process.env.NODE_ENV':'"production"'},stdin:{resolveDir:consoleRoot,loader:'jsx',contents:`
      import React from 'react';import {flushSync} from 'react-dom';import {createRoot} from 'react-dom/client';
      import View from './src/gcp-catalog.jsx';import Shell from './src/gcp-console-shell.jsx';
      import {LocaleProvider} from './src/i18n.jsx';
      const root=createRoot(document.getElementById('root'));
      window.mount=(key,request,catalog)=>root.render(<LocaleProvider key={key}><Shell product="Service catalog">
        <View request={request} catalog={catalog}/></Shell></LocaleProvider>);
      window.commitMount=(...args)=>flushSync(()=>window.mount(...args));
      // Test-only committed-state check for the pinned React build. Expose
      // only shape, never a readback value or the generic native diagnostics.
      window.sourceStateShape=()=>{
        const work=[root._internalRoot.current];
        while(work.length){
          const fiber=work.pop();
          if(fiber.type?.name==='GCPCatalogView'){
            const result=[];
            for(let hook=fiber.memoizedState;hook;hook=hook.next){
              const state=hook.memoizedState;
              if(state&&Object.hasOwn(state,'scope')&&Number.isSafeInteger(state.epoch)){
                result.push([Object.keys(state).sort().join(','),Object.keys(state.source??{}).sort().join(',')]);
              }
            }
            return JSON.stringify(result);
          }
          if(fiber.sibling)work.push(fiber.sibling);
          if(fiber.child)work.push(fiber.child);
        }
        throw Error('Committed GCP catalog fixture unavailable');
      };
      window.unmount=()=>root.unmount();`}})).outputFiles[0].text;
  const dir=await mkdtemp(join(tmpdir(),'tcs-apphosting-source-dom-'));
  const token=randomBytes(32).toString('hex'),tokenFile=join(dir,'fixture-token');
  const fixtureCollections=new Set([collection(east),collection(west)]);
  const fixtureDetails=new Set([direct(east,backendID),direct(west,backendID),direct(east,noSource),direct(east,noRoot),direct(east,badSource)]);
  const unrelated='/_simulator/providers/gcp/alloydb/v1/projects/'+project+'/locations/us-central1/clusters';
  const otherProject=direct(east,backendID).replace('/projects/'+project+'/','/projects/other-fixture/');
  const allowlist=new Set([descriptor,capabilities,login,reference,unrelated,otherProject,...fixtureCollections,...fixtureDetails]);
  const owned=new Set(),calls=[],faults=[];
  let child,exit,origin,session,dom,held,override,denied;
  async function raw(path,{method='GET',headers,body}={},cookie=session) {
    const url=new URL(path,origin);
    assert.equal(url.href,origin+path);
    assert.ok(allowlist.has(url.pathname),'only known loopback paths may be requested');
    for(const [key,value] of url.searchParams){
      assert.ok(key==='backendId'&&fixtureCollections.has(url.pathname)&&[backendID,noSource,noRoot,badSource].includes(value));
    }
    const h=new Headers(headers);h.set('Origin',origin);if(cookie)h.set('Cookie',cookie);
    return fetch(url,{method,headers:h,body,redirect:path===login?'manual':'error',signal:AbortSignal.timeout(6000)});
  }
  async function start(){
    session=null;
    child=spawn(binary,['--listen','127.0.0.1:0','--state',join(dir,'fixture.sqlite'),'--token-file',tokenFile],
      {cwd:dir,env:{HOME:dir,TMPDIR:dir,PATH:'/nonexistent'},stdio:['ignore','pipe','ignore']});
    let output='',spawnError;
    child.stdout.on('data',v=>output=(output+v).slice(-8192));
    exit=new Promise(done=>{child.once('exit',done);child.once('error',e=>{spawnError=e;done(-1);});});
    origin=await until(()=>{if(spawnError)throw spawnError;assert.equal(child.exitCode,null);
      return /^AWS simulation endpoint (http:\/\/127\.0\.0\.1:[1-9][0-9]*)$/m.exec(output)?.[1];},'numeric listener');
    const signed=await raw(login,{method:'POST',body:new URLSearchParams({token})},'');
    assert.equal(signed.status,303);const [cookie]=signed.headers.getSetCookie();assert.match(cookie,/; HttpOnly(?:;|$)/i);
    await signed.arrayBuffer();session=cookie.split(';',1)[0];
  }
  async function stop(){
    if(!child?.pid)return;
    child.kill('SIGTERM');const timer=setTimeout(()=>child.kill('SIGKILL'),3500);
    try{assert.equal(await exit,0);}finally{clearTimeout(timer);child=null;}
  }
  async function native(path,{method='GET',data,status=200,actor=owner}={}){
    const r=await raw(path,{method,headers:{'Content-Type':'application/json','X-Simulator-Principal':actor},
      body:data===undefined?undefined:JSON.stringify(data)});
    assert.equal(r.status,status,method+' '+path);
    const body=await r.text();return body?JSON.parse(body):null;
  }
  function hold(path){
    const entry={path};entry.pending=new Promise(resolve=>{entry.release=resolve});held=entry;return entry;
  }
  async function request(path,init={}){
    assert.equal(init.method??'GET','GET','browser only reads');
    assert.equal(init.body,undefined);
    assert.ok(!new URL(path,origin).search);
    const headers=new Headers(init.headers);
    assert.ok(!headers.has('X-Simulator-Token')&&!headers.has('X-Simulator-Principal'));
    headers.set('X-Simulator-Principal',denied===path?reader:owner);
    const r=await raw(path,{...init,headers});
    calls.push({path,status:r.status,method:init.method??'GET'});
    if(!r.ok){const e=await r.json();throw Error(r.status+': '+e.error.status);}
    if(held?.path===path&&!held.arrived){const claim=held;claim.arrived=true;await claim.pending;claim.released=true;}
    if(override?.path===path){const content=await r.json();override.change(content);return new Response(JSON.stringify(content),{status:200});}
    return r;
  }
  try{
    await writeFile(tokenFile,token+'\n',{mode:0o600});await start();
    const metadata={servingLocality:'REGIONAL_STRICT',serviceAccount:'apphosting@tenkacloud-local.iam.gserviceaccount.com'};
    for(const [location,id,codebase] of [
      [east,backendID,{repository:repo,rootDirectory:eastRoot}],
      [west,backendID,{repository:repo,rootDirectory:westRoot}],
      [east,noSource,undefined],
      [east,noRoot,{repository:repo}],
      [east,badSource,{repository:malformedRepo,rootDirectory:'only-in-diagnostics'}],
    ]){
      const result=await native(collection(location)+'?backendId='+id,
        {method:'POST',data:{...metadata,...(codebase===undefined?{}:{codebase})}});
      assert.equal(result.done,true);
      assert.equal(result.response.name,full(location,id));owned.add(direct(location,id));
    }
    await stop();await start();
    const saved=await native(direct(east,backendID));
    assert.deepEqual(saved.codebase,{repository:repo,rootDirectory:eastRoot});
    const listed=(await native(collection(east))).backends.find(row=>row.name===saved.name);
    assert.ok(saved.uid&&listed.uid===saved.uid);
    assert.equal(Object.hasOwn(saved,'uri'),false);
    assert.equal(Object.hasOwn(saved,'managedResources'),false);
    assert.equal((await native(direct(east,backendID),{status:403,actor:reader})).error.status,'PERMISSION_DENIED');
    assert.equal((await native(otherProject,{status:403})).error.status,'PERMISSION_DENIED');
    const unauth=await raw(direct(east,backendID),{},'');assert.equal(unauth.status,401);await unauth.arrayBuffer();
    const catalog=(await native(capabilities)).gcpCatalog;
    assert.equal(catalog.project,project);assert.equal(catalog.descriptors,descriptor);
    assert.equal(catalog.apis.find(api=>api.name==='firebaseapphosting').reference,reference);
    assert.equal((await native(reference)).paths['/v1/projects/{projectsId}/locations/{locationsId}/backends/{backendsId}'].get.operationId,
      'firebaseapphosting.projects.locations.backends.get');

    dom=new JSDOM('<div id="root"></div>',{url:origin+'/_simulator/console/',runScripts:'outside-only',pretendToBeVisual:true,
      virtualConsole:new VirtualConsole().on('jsdomError',error=>faults.push(error.message)).on('error',()=>faults.push('browser console error'))});
    const w=dom.window,d=w.document;w.eval(program);
    const element=(selector,label)=>[...d.querySelectorAll(selector)].find(node=>(node.getAttribute('aria-label')||node.textContent.trim())===label);
    const rawDetail=()=>d.querySelector('pre[aria-label="Resource JSON"]');
    const rawData=()=>rawDetail()&&JSON.parse(rawDetail().textContent);
    const panel=()=>element('section',title);
    const text=value=>d.body.textContent.includes(value);
    const shape=()=>JSON.parse(w.sourceStateShape());
    const control=label=>element('label',label)?.control;
    function select(label,value){
      const c=control(label);assert.ok(c&&!c.disabled);
      c.value=value;c.dispatchEvent(new w.Event('change',{bubbles:true}));
    }
    const ready=label=>{const b=element('button',label);return b&&!b.disabled&&b;};
    async function click(label){(await until(()=>ready(label),'enabled '+label)).click();}
    const count=(pathname)=>calls.filter(c=>c.path===pathname).length;
    async function location(next){
      const before=count(collection(next));select('Location',next);
      await until(()=>count(collection(next))>before&&ready(backendID)&&
        d.querySelector('table[aria-busy="false"]'),'settled '+next+' backend list');
    }
    async function back(){await click('Back to list');await until(()=>ready(backendID)&&!rawDetail(),'backend list returned');}
    w.mount('owner',request,catalog);
    await until(()=>[...(control('API')?.options||[])].some(o=>o.value==='firebaseapphosting'),'actual catalog descriptors');
    select('API','firebaseapphosting');
    await until(()=>count(collection(east))&&ready(backendID)&&ready(noSource),'first regional backend list');
    assert.equal(count(direct(east,backendID)),0);
    await click(backendID);
    await until(()=>rawData()?.codebase?.rootDirectory===eastRoot,'legitimate native source already exists in raw diagnostic');
    assert.ok(panel(),'selected backend needs a saved deployment source view');
    assert.equal(count(direct(east,backendID)),1,'uses the existing detail read only');
    assert.ok(panel().textContent.includes(repo)&&panel().textContent.includes(eastRoot));
    assert.equal(panel().querySelector('a,button,input,textarea,source'),null);
    assert.equal(panel().textContent.includes(metadata.serviceAccount),false);
    assert.deepEqual(rawData().codebase,saved.codebase);
    assert.deepEqual(shape(),[['epoch,name,scope,source,uid','kind,repository,rootDirectory']]);
    assert.ok(panel().textContent.includes('No repository is contacted and no rollout is shown.'));

    await back();assert.deepEqual(shape(),[],'back retires the projection state');
    await click(noSource);await until(()=>panel()&&text('No codebase is saved.'),'omitted codebase');
    assert.equal(Object.hasOwn(rawData(),'codebase'),false);
    await back();await click(noRoot);await until(()=>panel()&&text('Not set'),'optional root is not a guessed /');
    assert.equal(Object.hasOwn(rawData().codebase,'rootDirectory'),false);
    await back();
    const beforeBad=count(direct(east,badSource));
    await click(badSource);
    await until(()=>rawData()?.codebase?.repository===malformedRepo,'existing diagnostic retains persisted invalid literal');
    assert.ok(panel());
    assert.equal(panel().textContent.includes(malformedRepo),false,'a malformed URL must not be projected as a repository reference');
    assert.equal(panel().textContent.includes('only-in-diagnostics'),false,'no partial source details for an invalid declaration');
    assert.ok(panel().textContent.includes('Saved source details could not be read.'));
    assert.deepEqual(shape(),[['epoch,name,scope,source,uid','kind']]);
    assert.equal(count(direct(east,badSource)),beforeBad+1);
    await back();

    override={path:direct(east,backendID),change:data=>{data.codebase.rootDirectory={name:'invalid'}}};
    await click(backendID);await until(()=>panel()&&text('Saved source details could not be read.'),'matched malformed codebase');
    assert.equal(panel().textContent.includes(repo),false);
    await back();
    override={path:direct(east,backendID),change:data=>{data.uid='not-the-selected-native-object'}};
    await click(backendID);
    await until(()=>rawData()?.uid==='not-the-selected-native-object','old raw diagnostic behavior unchanged');
    assert.equal(panel(),undefined);
    await back();override=null;

    const stale=hold(direct(east,backendID));await click(backendID);
    await until(()=>stale.arrived,'previous regional native response held');
    await location(west);await click(backendID);
    await until(()=>panel()?.textContent.includes(westRoot),'same name with current regional source');
    stale.release();await until(()=>stale.released,'retired old response delivered');
    held=null;await delay(45);
    assert.ok(panel().textContent.includes(westRoot));assert.equal(panel().textContent.includes(eastRoot),false);

    // An in-place change of the authenticated transport is also a new
    // projection scope, even before the generic catalog reloads its list.
    const prior=calls.length;
    w.commitMount('owner',(path,init)=>request(path,init),catalog);
    assert.equal(panel(),undefined);assert.ok(rawDetail());assert.equal(calls.length,prior);assert.deepEqual(shape(),[]);
    await back();await location(east);

    const retiredInPlace=hold(direct(east,backendID));
    await click(backendID);await until(()=>retiredInPlace.arrived,'ordinary regional read pending before same-component change');
    w.commitMount('owner',(path,init)=>request(path,init),catalog);
    retiredInPlace.release();
    await until(()=>retiredInPlace.released&&rawDetail(),'retired read settles only the unchanged raw diagnostic');
    assert.equal(panel(),undefined);assert.deepEqual(shape(),[],'late retired read cannot retain a source projection');
    held=null;

    await back();
    const beforeRefresh=count(collection(east));
    await click('Refresh');
    await until(()=>count(collection(east))>beforeRefresh&&ready(backendID)&&d.querySelector('table[aria-busy="false"]'),'current backend list');
    denied=direct(east,backendID);
    const beforeDeny=count(denied);
    await click(backendID);await until(()=>text('403: PERMISSION_DENIED'),'native read denied after owner list');
    assert.equal(count(denied),beforeDeny+1);assert.equal(panel(),undefined);assert.equal(rawDetail(),null);
    assert.deepEqual(shape(),[]);
    denied=null;

    w.localStorage.setItem('tenkacloud-simulator-locale','ja');
    w.mount('jp',request,catalog);
    await until(()=>d.documentElement.lang==='ja'&&control('API')?.value!=='firebaseapphosting','Japanese view mounted');
    await until(()=>[...(control('API')?.options||[])].some(o=>o.value==='firebaseapphosting'),'Japanese API options');
    select('API','firebaseapphosting');
    await click(backendID);await until(()=>element('h3','保存済みのデプロイ元'),'localized source heading');
    assert.ok(text(eastRoot));

    w.localStorage.setItem('tenkacloud-simulator-locale','en');
    w.mount('missing',request,catalog);
    await until(()=>d.documentElement.lang==='en'&&[...(control('API')?.options||[])].some(o=>o.value==='firebaseapphosting'),'fresh English selectors');
    select('API','firebaseapphosting');
    await until(()=>ready(backendID),'native list before an ordinary resource removal');
    const vanished=direct(east,backendID);
    await native(vanished,{method:'DELETE'});owned.delete(vanished);
    await click(backendID);await until(()=>text('404: NOT_FOUND'),'actual missing backend');
    assert.equal(panel(),undefined);assert.equal(rawDetail(),null);
    assert.deepEqual(faults,[]);
  }finally{
    if(held?.release)held.release();
    if(dom){try{dom.window.unmount?.();}finally{dom.window.close();}}
    try{
      if(child?.pid&&session){
        for(const path of owned)await native(path,{method:'DELETE'});
        for(const path of fixtureCollections)assert.equal(((await native(path)).backends||[]).length,0);
      }
    }finally{try{await stop();}finally{await rm(dir,{recursive:true,force:true});}}
  }
});
