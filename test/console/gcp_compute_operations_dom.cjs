// Opt-in focused catalog DOM. Actual authenticated native requests use
// disposable SQLite fixtures; the console view is built from this checkout.
const assert = require('node:assert/strict');
const test = require('node:test');
const {spawn} = require('node:child_process');
const {randomBytes,createHash} = require('node:crypto');
const {mkdtemp,readFile,rm,writeFile} = require('node:fs/promises');
const {join,resolve,isAbsolute} = require('node:path');
const {tmpdir} = require('node:os');
const {createRequire} = require('node:module');
const {setTimeout:delay} = require('node:timers/promises');
const {JSDOM,VirtualConsole} = require(process.env.JSDOM_MODULE || 'jsdom');
const moduleRoot = resolve(__dirname,'../../tools/console');
const {build} = createRequire(join(moduleRoot,'package.json'))('esbuild');
const base = '/_simulator/providers/gcp/', descriptorPath = '/_simulator/v1/catalog/gcp';
const reference = '/_simulator/docs/gcp-catalog/compute.v1.json', capabilities = '/_simulator/v1/capabilities';
const login = '/_simulator/login', owner = 'simulator-admin', nonowner = 'compute-fixture-reader';
const pageQuery = '?maxResults=20';
async function until(read,message) {
  for (const end=Date.now()+6000; Date.now()<end;) {const value=read();if(value)return value;await delay(20);}
  assert.fail(message);
}
test('Compute Global operations are lazy, scoped native history across a local restart', {timeout:45000}, async ()=>{
  const binary=process.env.SIMULATOR_BINARY, digest=process.env.SIMULATOR_BINARY_SHA256;
  assert.ok(isAbsolute(binary || '') && /^[a-f0-9]{64}$/.test(digest || ''));
  assert.equal(createHash('sha256').update(await readFile(binary)).digest('hex'),digest);
  const src=(await build({absWorkingDir:moduleRoot,bundle:true,platform:'browser',format:'iife',write:false,
    loader:{'.css':'empty'},define:{'process.env.NODE_ENV':'"production"'},stdin:{resolveDir:moduleRoot,contents:
      "import React from 'react';import {createRoot} from 'react-dom/client';import View from './src/gcp-catalog.jsx';"
      +"const root=createRoot(document.getElementById('root'));window.mount=(key,request,catalog)=>root.render("
      +"React.createElement(View,{key,request,catalog}));window.unmount=()=>root.unmount();"}})).outputFiles[0].text;
  const dir=await mkdtemp(join(tmpdir(),'tcs-compute-operations-dom-'));
  const token=randomBytes(32).toString('hex'), key=join(dir,'fixture-token');
  const calls=[], faults=[], names=[];
  let proc, exit, origin, cookie, win, hold, scope, root, ops, networks, disk, diskOwned=false;
  const apiRoute=/^\/_simulator\/providers\/gcp\/(?:compute\/compute\/v1\/projects\/[a-z][a-z0-9-]{4,29}\/(?:global\/(?:networks|operations)(?:\/[a-z][a-z0-9-]{0,62})?|zones\/us-central1-a\/(?:disks|operations)(?:\/[a-z][a-z0-9-]{0,62})?)|alloydb\/v1\/projects\/[a-z][a-z0-9-]{4,29}\/locations\/us-central1\/clusters)$/;
  async function raw(path,{method='GET',headers={},body,signal}={}, session=cookie) {
    const url=new URL(path,origin);
    assert.equal(url.href,origin+path);
    assert.ok([capabilities,descriptorPath,login,reference].includes(url.pathname)||apiRoute.test(url.pathname),url.pathname);
    const h=new Headers(headers);h.set('Origin',origin);if(session)h.set('Cookie',session);
    const bridge=new AbortController(), abort=()=>bridge.abort();
    if(signal?.aborted)abort();else signal?.addEventListener('abort',abort,{once:true});
    try{
      return await fetch(url,{method,headers:h,body,redirect:path===login?'manual':'error',
        signal:AbortSignal.any([bridge.signal,AbortSignal.timeout(4000)])});
    }finally{signal?.removeEventListener('abort',abort);}
  }
  async function start() {
    cookie=null;
    proc=spawn(binary,['--listen','127.0.0.1:0','--state',join(dir,'fixture.sqlite'),'--token-file',key],
      {cwd:dir,env:{HOME:dir,TMPDIR:dir,PATH:'/nonexistent'},stdio:['ignore','pipe','ignore']});
    let log='', spawnError;
    proc.stdout.on('data',chunk=>{log=(log+chunk).slice(-8192);});
    exit=new Promise(done=>{proc.once('exit',done);proc.once('error',e=>{spawnError=e;done(-1);});});
    origin=await until(()=>{
      if(spawnError)throw spawnError;
      assert.equal(proc.exitCode,null);
      return /^AWS simulation endpoint (http:\/\/127\.0\.0\.1:[1-9][0-9]*)$/m.exec(log)?.[1];
    },'numeric local endpoint');
    const signedIn=await raw(login,{method:'POST',body:new URLSearchParams({token})},'');
    assert.equal(signedIn.status,303);
    const [session]=signedIn.headers.getSetCookie();assert.match(session,/; HttpOnly(?:;|$)/i);
    await signedIn.arrayBuffer();cookie=session.split(';',1)[0];
  }
  async function stop() {
    if(!proc?.pid)return;
    proc.kill('SIGTERM');
    const alarm=setTimeout(()=>proc.kill('SIGKILL'),3000);
    try{assert.equal(await exit,0);}finally{clearTimeout(alarm);proc=null;}
  }
  async function native(path, {method='GET',value,status=200,principal=owner}={}) {
    const response=await raw(path,{method,headers:{'Content-Type':'application/json','X-Simulator-Principal':principal},
      body:value===undefined?undefined:JSON.stringify(value)});
    const data=await response.json();
    assert.equal(response.status,status,method+' '+path+' '+(data.error?.status||''));
    return data;
  }
  function adapter(principal) {
    return async(path,opts={})=>{
      const method=opts.method||'GET';assert.equal(method,'GET','the console history is read-only');
      const headers=new Headers(opts.headers);headers.set('X-Simulator-Principal',principal);
      const reply=await raw(path,{...opts,headers});
      calls.push({path,status:reply.status,principal});
      if(hold?.path===path&&!hold.arrived){
        const previous=hold;previous.arrived=true;previous.signal=opts.signal;
        assert.equal(reply.status,200);
        await new Promise(release=>{previous.release=release;});
      }
      if(!reply.ok){await reply.arrayBuffer();throw Error('Fixture refusal: '+reply.status);}
      return reply;
    };
  }
  try{
    await writeFile(key,token+'\n',{mode:0o600});await start();
    ({gcpCatalog:scope}=await native(capabilities));
    assert.equal(scope.descriptors,descriptorPath);
    const compute=(await native(descriptorPath)).apis.find(api=>api.name==='compute');
    assert.ok(compute.methods.includes('globalOperations.list')&&compute.methods.includes('globalOperations.get'));
    assert.equal(scope.apis.find(api=>api.name==='compute').reference,reference);
    const openapi=await native(reference);
    const advertised=Object.values(openapi.paths).map(path=>path.get?.operationId);
    assert.ok(advertised.includes('compute.globalOperations.list')&&advertised.includes('compute.globalOperations.get'));
    assert.equal(compute.endpoint,base+'compute/compute/v1/');
    root=compute.endpoint+'projects/'+scope.project;
    ops=root+'/global/operations';networks=root+'/global/networks';disk=root+'/zones/us-central1-a/disks';
    assert.deepEqual((await native(ops+pageQuery)).items,[]);
    const records=[];
    for(let i=0;i<=11;i++){
      const name='gop-demo-'+String(i).padStart(2,'0');
      records.push(await native(networks,{method:'POST',value:{name,autoCreateSubnetworks:false}}));
      names.push(name);
    }
    const zonal=await native(disk,{method:'POST',value:{name:'out-of-global-scope',sizeGb:'10'}}); diskOwned=true;
    const first=records[0];
    for(const name of [...names]){
      if(name==='gop-demo-01')continue;
      records.push(await native(networks+'/'+name,{method:'DELETE'}));
      names.splice(names.indexOf(name),1);
    }
    assert.equal((await native(networks+'/gop-demo-00',{status:404})).error.status,'NOT_FOUND');
    await stop();await start();assert.deepEqual(await native(ops+'/'+first.name),first);
    const page1=await native(ops+pageQuery);
    assert.deepEqual(page1.items,records.slice(0,20));assert.ok(page1.nextPageToken);
    const next=ops+pageQuery+'&pageToken='+encodeURIComponent(page1.nextPageToken);
    const page2=await native(next);
    assert.deepEqual(page2.items,records.slice(20));assert.ok(page2.items.every(item=>item.operationType==='delete'));
    assert.equal((await native(ops+'/'+zonal.name,{status:404})).error.status,'NOT_FOUND');
    assert.equal((await native(ops+'/'+first.name,{principal:nonowner,status:403})).error.status,'PERMISSION_DENIED');
    assert.equal((await native(ops.replace('/'+scope.project+'/','/different-fixture/'),{status:403})).error.status,'PERMISSION_DENIED');
    const denied=await raw(ops,{},'');assert.equal(denied.status,401);await denied.arrayBuffer();
    win=new JSDOM('<div id="root"></div>',{url:origin+'/_simulator/console/',runScripts:'outside-only',pretendToBeVisual:true,
      virtualConsole:new VirtualConsole().on('jsdomError',e=>faults.push(e.message)).on('error',()=>faults.push('console error'))}).window;
    win.eval(src);
    const doc=win.document;
    const find=(selector,label)=>[...doc.querySelectorAll(selector)].find(el=>el.textContent.trim()===label);
    const button=label=>find('button',label);
    const action=label=>until(()=>{const el=button(label);return el&&!el.disabled&&el;},'active '+label);
    const has=value=>doc.body.textContent.includes(value);
    const operations=()=>calls.filter(c=>c.path.startsWith(ops));
    async function computeView(principal){
      const previous=find('label','API')?.control;
      win.mount(principal,adapter(principal),scope);
      const select=await until(()=>{
        const current=find('label','API')?.control;
        return current&&current!==previous&&[...current.options].some(option=>option.value==='compute')&&current;
      },'new catalog API selector');
      Object.getOwnPropertyDescriptor(win.HTMLSelectElement.prototype,'value').set.call(select,'compute');
      select.dispatchEvent(new win.Event('change',{bubbles:true}));
      await until(()=>find('label','Resource type')?.control?.value==='networks','existing Compute resource navigation');
    }
    await computeView(owner);
    await action('gop-demo-01');
    assert.deepEqual(operations(),[],'opening Compute resources must not read operations');
    (await action('Global operations')).click();
    await action(first.name);
    assert.ok(has('Global operations')&&has('gop-demo-00')&&!has(zonal.name));
    assert.deepEqual(operations(),[{path:ops+pageQuery,principal:owner,status:200}]);

    (await action(first.name)).click();
    await until(()=>has(first.id)&&has(first.targetId)&&has(first.targetLink)&&has(first.endTime),'fresh saved operation details');
    assert.ok(![...doc.querySelectorAll('a')].some(a=>a.href===first.targetLink),'saved target has no outbound link');
    (await action('Back to operation list')).click();
    (await action('Next page')).click();
    await action(records[20].name);assert.ok(!button(first.name));
    assert.equal(operations().at(-1).path,next);
    (await action('Previous page')).click();
    await action(first.name);

    hold={path:ops+'/'+first.name};
    (await action(first.name)).click();
    await until(()=>hold.arrived,'genuine operation detail held');
    (await action('Back to resources')).click();
    await action('gop-demo-01');
    assert.ok(hold.signal?.aborted);
    hold.release();hold=null;
    await delay(40);
    assert.ok(!has(first.id)&&!button(first.name));

    await computeView(nonowner);
    (await action('Global operations')).click();
    await until(()=>has('Could not read global operations.'),'native nonowner refusal');
    assert.ok(!has(first.id)&&!button(first.name)&&!button('Next page'));
    assert.deepEqual(operations().map(c=>[c.path,c.principal,c.status]),[
      [ops+pageQuery,owner,200],[ops+'/'+first.name,owner,200],[next,owner,200],
      [ops+pageQuery,owner,200],[ops+'/'+first.name,owner,200],[ops+pageQuery,nonowner,403],
    ]);
    assert.deepEqual(faults,[]);
  }finally{
    try{
      hold?.release?.();
      if(win){win.unmount();win.close();}
      if(proc&&networks){
        for(const name of names)await native(networks+'/'+name,{method:'DELETE'});
        if(diskOwned)await native(disk+'/out-of-global-scope',{method:'DELETE'});
        assert.deepEqual((await native(networks)).items,[]);
        assert.deepEqual((await native(disk)).items,[]);
      }
    }finally{try{await stop();}finally{await rm(dir,{recursive:true,force:true});}}
  }
});
