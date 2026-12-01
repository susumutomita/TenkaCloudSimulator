// Exact mounted ARM view over the authenticated native local account storage.
// ARM_NATIVE_BINARY, ARM_NATIVE_BINARY_SHA256, ARM_NATIVE_REVISION, JSDOM_MODULE.
const assert=require('node:assert/strict');
const {spawn}=require('node:child_process');
const {createHash,randomBytes}=require('node:crypto');
const {createReadStream}=require('node:fs');
const {mkdtemp,rm,writeFile}=require('node:fs/promises');
const {createRequire}=require('node:module');
const {join,resolve}=require('node:path');
const {tmpdir}=require('node:os');
const {test}=require('node:test');
const {setTimeout:sleep}=require('node:timers/promises');
const {JSDOM,VirtualConsole}=require(process.env.JSDOM_MODULE || 'jsdom');
const consoleRoot=resolve(__dirname,'../../tools/console');
const {build}=createRequire(join(consoleRoot,'package.json'))('esbuild');
const endpoint='/_simulator/providers/azure-arm', descriptors='/_simulator/v1/catalog/azure';
const subscription='00000000-0000-4000-8000-000000000001', owner='simulator-admin', reader='reader';
const groupID=name=>'/subscriptions/'+subscription+'/resourceGroups/'+name;
const namespace=name=>groupID(name)+'/providers/Microsoft.DocumentDB/databaseAccounts';
const accountID=(group,name)=>namespace(group)+'/'+name;
const groupURL=group=>endpoint+groupID(group)+'?api-version=2025-04-01';
const cosmosURL=id=>endpoint+id+'?api-version=2026-03-15';
const primary='Account-One',secondary='Account-Two';
const account='cosmos-regions',omitted='cosmos-unspecified',peer='cosmos-peer';
const firstPath=cosmosURL(accountID(primary,account)), omittedPath=cosmosURL(accountID(primary,omitted)),
  peerPath=cosmosURL(accountID(secondary,peer));
const describe='Microsoft.DocumentDB/DatabaseAccounts_Get';
const locations=[
  {locationName:'Japan East',failoverPriority:2,isZoneRedundant:true},
  {locationName:'East US',failoverPriority:0},
  {locationName:'westus2',failoverPriority:1,isZoneRedundant:false},
];
async function until(check,why) {
  for(let end=Date.now()+6500;Date.now()<end;){
    const now=check();if(now)return now;
    await sleep(15);
  }
  assert.fail(why);
}
async function verifiedBinary() {
  const {ARM_NATIVE_BINARY,ARM_NATIVE_BINARY_SHA256,ARM_NATIVE_REVISION}=process.env;
  assert.ok(ARM_NATIVE_BINARY&&/^[a-f0-9]{64}$/.test(ARM_NATIVE_BINARY_SHA256??'')&&
    /^[a-f0-9]{40}$/.test(ARM_NATIVE_REVISION??''));
  const executable=resolve(ARM_NATIVE_BINARY),hash=createHash('sha256');
  let tail='',clean=false,expected=false;
  for await(const chunk of createReadStream(executable)){
    hash.update(chunk);
    const bytes=tail+chunk.toString('latin1');
    clean ||= bytes.includes('build\tvcs.modified=false\n');
    expected ||= bytes.includes('build\tvcs.revision='+ARM_NATIVE_REVISION+'\n');
    tail=bytes.slice(-128);
  }
  assert.ok(clean&&expected);
  assert.equal(hash.digest('hex'),ARM_NATIVE_BINARY_SHA256);
  return executable;
}

test('Cosmos regional settings show exact saved account state, not roles or a failover action',{timeout:45000},async t=>{
  const executable=await verifiedBinary();
  const bundle=await build({absWorkingDir:consoleRoot,bundle:true,platform:'browser',format:'iife',write:false,
    loader:{'.css':'empty'},define:{'process.env.NODE_ENV':'"production"'},stdin:{resolveDir:consoleRoot,contents:`
      import React from 'react'; import {createRoot} from 'react-dom/client';
      import {LocaleProvider} from './src/i18n.jsx'; import View from './src/azure-arm.jsx';
      const root=createRoot(document.getElementById('root'));
      window.mount=(actor,request,catalog)=>root.render(React.createElement(LocaleProvider,{},
        React.createElement(View,{key:'azure-arm:'+actor,request,catalog})));
      window.unmount=()=>root.unmount();`},
  });
  const dir=await mkdtemp(join(tmpdir(),'tcs-cosmos-regions-dom-'));
  const token=randomBytes(32).toString('hex'),secret=join(dir,'fixture-token');
  let native,transport,child,exit,dom,releaseHeld;
  async function stop() {
    if(!child)return;
    child.kill();
    if(!await Promise.race([exit.then(()=>true),sleep(2400,false,{ref:false})])){
      child.kill('SIGKILL');await exit;
    }
    child=undefined;
  }
  t.after(async()=>{
    releaseHeld?.();dom?.window.unmount?.();dom?.window.close();
    try{
      if(native)for(const group of [primary,secondary]){
        const reply=await native(groupURL(group),{method:'DELETE'});
        assert.ok([200,202,204,404].includes(reply.status),'group fixture cleanup');
        await reply.arrayBuffer();
      }
    }finally{await stop();await rm(dir,{recursive:true,force:true});}
  });
  await writeFile(secret,token+'\n',{mode:0o600});
  async function start(){
    let output='',failure;
    child=spawn(executable,['--listen','127.0.0.1:0','--state',join(dir,'state.sqlite'),'--token-file',secret],
      {cwd:dir,env:{PATH:'/usr/bin:/bin',HOME:dir,TMPDIR:dir,LANG:'C.UTF-8'},stdio:['ignore','pipe','pipe']});
    exit=new Promise(resolve=>{
      child.once('exit',resolve);child.once('error',error=>{failure=error;resolve();});
    });
    for(const pipe of [child.stdout,child.stderr])pipe.on('data',data=>{output=(output+data).slice(-8192);});
    const origin=await until(()=>{
      if(failure)throw failure;
      assert.equal(child.exitCode,null);
      return /Console (http:\/\/127\.0\.0\.1:[1-9][0-9]*)\//.exec(output)?.[1];
    },'native simulator not on numeric loopback');
    transport=(path,opts={})=>{
      assert.ok(['/_simulator/login',descriptors,'/_simulator/v1/capabilities'].includes(path)||
        path.startsWith(endpoint+'/subscriptions/'+subscription+'/'));
      const url=new URL(path,origin);assert.equal(url.href,origin+path);
      const headers=new Headers(opts.headers);headers.set('Origin',origin);
      return fetch(url,{...opts,headers,redirect:opts.redirect??'error',signal:AbortSignal.timeout(6000)});
    };
    const login=await transport('/_simulator/login',{method:'POST',redirect:'manual',body:new URLSearchParams({token})});
    assert.equal(login.status,303);
    const [cookie]=login.headers.getSetCookie();assert.match(cookie,/; HttpOnly(?:;|$)/i);
    await login.arrayBuffer();
    native=(path,opts={},actor=owner)=>{
      const headers=new Headers(opts.headers);
      headers.set('Cookie',cookie.split(';',1)[0]);
      headers.set('X-Simulator-Principal',actor);
      return transport(path,{...opts,headers});
    };
    return origin;
  }
  async function arm(path,operation,status,opts,actor){
    const reply=await native(path,opts,actor),raw=await reply.text();
    assert.equal(reply.status,status,operation+(reply.ok?'':': '+raw));
    assert.equal(reply.headers.get('X-Simulator-Azure-Operation'),operation);
    return raw?JSON.parse(raw):null;
  }
  const put=(path,operation,status,body)=>arm(path,operation,status,{method:'PUT',
    headers:{'Content-Type':'application/json'},body:JSON.stringify(body)});
  const save=(path,values)=>put(path,'Microsoft.DocumentDB/DatabaseAccounts_CreateOrUpdate',200,
    {location:'eastus',kind:'GlobalDocumentDB',properties:{databaseAccountOfferType:'Standard',locations:values}});
  const direct=(path,actor=owner,status=200)=>arm(path,describe,status,{},actor);
  await start();
  for(const group of [primary,secondary])await put(groupURL(group),'Microsoft.Resources/ResourceGroups_CreateOrUpdate',201,{location:'eastus'});
  await save(firstPath,locations);
  await save(omittedPath,[{locationName:'Southeast Asİa'}]);
  await save(peerPath,[{locationName:'West Europe',failoverPriority:0,isZoneRedundant:true}]);
  await stop();native=null;
  const origin=await start(); // persisted state from a separate full process
  const actual=await direct(firstPath),other=await direct(peerPath);
  assert.equal(actual.id,accountID(primary,account));
  assert.deepEqual(actual.properties.locations,locations);
  assert.deepEqual((await direct(omittedPath)).properties.locations,[{locationName:'Southeast Asİa'}]);
  for(const field of ['readLocations','writeLocations','failoverPolicies','documentEndpoint'])
    assert.equal(actual.properties[field],undefined);
  assert.equal((await direct(firstPath,reader,403)).error.code,'AuthorizationFailed');
  const noSession=await transport(firstPath);
  assert.equal(noSession.status,401);assert.equal((await noSession.json()).error.code,'AuthenticationFailed');
  const capability=await native('/_simulator/v1/capabilities');
  assert.equal(capability.status,200);
  const catalog=(await capability.json()).azureCatalog;
  assert.equal(catalog.descriptors,descriptors);assert.equal(catalog.subscription,subscription);

  const calls=[],faults=[];
  dom=new JSDOM('<div id="root"></div>',{url:origin+'/_simulator/console/',runScripts:'outside-only',
    pretendToBeVisual:true,virtualConsole:new VirtualConsole().on('jsdomError',e=>faults.push(e.message))
      .on('error',()=>faults.push('React console error'))});
  const w=dom.window,d=w.document;
  Object.assign(w,{TextEncoder,TextDecoder,matchMedia:query=>({matches:false,media:query,
    addEventListener(){},removeEventListener(){},addListener(){},removeListener(){}})});
  if(!w.HTMLDialogElement.prototype.showModal)w.HTMLDialogElement.prototype.showModal=function(){this.open=true;};
  if(!w.HTMLDialogElement.prototype.close)w.HTMLDialogElement.prototype.close=function(){this.open=false;};
  w.eval(bundle.outputFiles[0].text);
  let holdPath,holdPromise,held,replace;
  const hold=path=>{
    assert.ok(!releaseHeld&&!holdPath);held=undefined;holdPath=path;
    holdPromise=new Promise(resolve=>{releaseHeld=resolve;});
  };
  const release=()=>{releaseHeld();releaseHeld=undefined;};
  const mount=actor=>w.mount(actor,async(path,opts={})=>{
    assert.equal(opts.method??'GET','GET','saved region inspect must never write');
    assert.equal(new Headers(opts.headers).has('X-Simulator-Token'),false);
    assert.equal(new Headers(opts.headers).has('X-Simulator-Principal'),false);
    const reply=await native(path,opts,actor);
    calls.push({path,actor,status:reply.status,operation:reply.headers.get('X-Simulator-Azure-Operation')});
    if(!reply.ok){
      const error=await reply.json();
      throw Error(reply.status+': '+error.error.message);
    }
    if(holdPath===path){holdPath=undefined;held=reply;await holdPromise;}
    if(replace&&(replace.path===path)){
      await reply.arrayBuffer();return new Response(JSON.stringify(replace.body),{status:200});
    }
    return reply;
  },catalog);
  const find=(selector,text,site=d)=>[...(site?.querySelectorAll(selector)??[])].find(n=>n.textContent.trim()===text);
  const ready=(text,site=d)=>{const button=find('button',text,site);return button&&!button.disabled&&button;};
  const pane=()=>d.querySelector('dialog[open]');
  const scope=()=>find('.azure-arm-scope label','Resource group')?.control;
  const table=()=>pane()?.querySelector('.azure-arm-cosmos-regions table');
  const rows=()=>[...table().tBodies[0].rows].map(row=>[...row.cells].map(cell=>cell.textContent));
  const raw=()=>pane()?.querySelector('pre');
  const reads=()=>calls.filter(c=>c.operation===describe);
  const selected=(node,value)=>{
    assert.ok(node&&!node.disabled);node.value=value;node.dispatchEvent(new w.Event('change',{bubbles:true}));
  };
  async function openButton(text,site=d){(await until(()=>ready(text,site),'missing enabled '+text)).click();}
  async function selectGroup(group){
    selected(scope(),group);
    await until(()=>scope()?.value===group&&!scope().disabled,'group scope not settled');
  }
  async function openConsole(){
    await until(()=>find('a.azure-row-link',primary),'new principal list not settled');
    await openButton('Azure Cosmos DB accounts');
    await until(()=>scope()&&!scope().disabled,'Cosmos list not settled');
  }
  async function waitRaw(){return until(()=>raw()&&pane()?.querySelector('[aria-busy=false]')&&raw(),'no signed account read');}
  async function close(){
    await openButton('Close',pane());
    await until(()=>!pane(),'account pane did not close');
  }
  mount(owner);await openConsole();await selectGroup(primary);
  const initial=calls.length;
  await openButton(account);assert.deepEqual(JSON.parse((await waitRaw()).textContent),actual);
  assert.ok(table(),'authentic saved locations are present in JSON but no configured regions table');
  assert.deepEqual([...table().tHead.rows[0].cells].map(n=>n.textContent),['Region','Failover priority','Zone redundancy setting']);
  assert.deepEqual(rows(),[['East US','0','Not set'],['westus2','1','Disabled'],['Japan East','2','Enabled']]);
  assert.match(pane().textContent,/does not replicate data or perform failover/);
  assert.equal(table().closest('section').querySelector('button,input,select,a'),null);
  const language=pane().querySelector('header select');selected(language,'ja');
  await until(()=>find('h3','構成済みのリージョン',pane()),'local label did not change');
  assert.deepEqual(rows()[0],['East US','0','未設定']);
  selected(language,'en');
  assert.deepEqual(calls.slice(initial).map(c=>[c.path,c.status,c.operation]),[[firstPath,200,describe]]);
  await close();

  await openButton(omitted);await waitRaw();
  assert.deepEqual(rows(),[['Southeast Asİa','Not set','Not set']]);
  await close();
  await save(firstPath,[{locationName:'Japan East',failoverPriority:1},{locationName:'East US'}]);
  const updated=await direct(firstPath);
  assert.deepEqual(updated.properties.locations,[{locationName:'Japan East',failoverPriority:1},{locationName:'East US'}]);
  await openButton(account);await waitRaw();
  assert.deepEqual(rows(),[['Japan East','1','Not set'],['East US','Not set','Not set']]);
  await close();

  replace={path:firstPath,body:other};
  await openButton(account);
  await until(()=>pane()?.textContent.includes('did not match the selected Azure Cosmos DB account'),'foreign scope not rejected');
  assert.equal(raw(),null);assert.equal(table(),null);
  replace=undefined;
  await close();

  // The old rows still exist while a legitimate different group is loading.
  hold(cosmosURL(namespace(secondary)));
  const prior=reads().length;
  selected(scope(),secondary);
  await until(()=>held,'scoped group list did not reach native ARM');
  const stale=find('button.azure-row-link',account);
  assert.ok(stale?.disabled,'old group account must not open while the new scope is loading');
  stale.click();assert.equal(pane(),null);assert.equal(reads().length,prior);
  release();await until(()=>ready(peer),'new group account not displayed');
  await openButton(peer);await waitRaw();
  assert.deepEqual(rows(),[['West Europe','0','Enabled']]);
  assert.deepEqual(reads().slice(prior).map(c=>c.path),[peerPath]);
  await close();

  hold(peerPath);await openButton(peer);
  await until(()=>held,'old owner native read did not start');
  mount(reader);
  await until(()=>[...d.querySelectorAll('[role=alert]')].some(x=>x.textContent.includes('403:')),'new principal not refused');
  release();await until(()=>held.bodyUsed,'previous principal response not consumed');
  assert.equal(pane(),null);assert.equal(d.querySelector('.azure-arm-cosmos-regions'),null);
  assert.equal(d.body.textContent.includes('West Europe'),false);

  mount(owner);await openConsole();await selectGroup(primary);
  const deleted=await native(firstPath,{method:'DELETE'});
  assert.ok([200,202,204].includes(deleted.status));await deleted.arrayBuffer();
  await openButton(account);
  await until(()=>pane()?.textContent.includes('404:'),'missing account error not displayed');
  assert.equal(table(),null);assert.equal(raw(),null);
  assert.equal((await direct(firstPath,owner,404)).error.code,'ResourceNotFound');
  assert.deepEqual(await direct(peerPath),other);
  assert.deepEqual(faults,[]);
});
