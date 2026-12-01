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
const group='ServiceBus-Group', primary='delivery-primary', secondary='delivery-secondary';
const queue='Work-Queue', forward='Forward-Queue';
const groupID='/subscriptions/'+subscription+'/resourceGroups/'+group;
const namespaceID=name=>groupID+'/providers/Microsoft.ServiceBus/namespaces/'+name;
const queueID=(namespace,name)=>namespaceID(namespace)+'/queues/'+name;
const groupURL=endpoint+groupID+'?api-version=2025-04-01';
const busURL=id=>endpoint+id+'?api-version=2026-01-01';
const firstPath=busURL(queueID(primary,queue)), emptyPath=busURL(queueID(primary,forward)),
  peerPath=busURL(queueID(secondary,queue));
const getQueue='Microsoft.ServiceBus/Queues_Get';
const configured={maxDeliveryCount:47,lockDuration:'PT45S',defaultMessageTimeToLive:'P3D',
  requiresSession:true,deadLetteringOnMessageExpiration:false,
  forwardTo:'fOrWaRd-QuEuE',forwardDeadLetteredMessagesTo:''};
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

test('Service Bus delivery settings inspect only the current saved queue and namespace',{timeout:45000},async t=>{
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
  const dir=await mkdtemp(join(tmpdir(),'tcs-servicebus-settings-dom-'));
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
      if(native){
        const reply=await native(groupURL,{method:'DELETE'});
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
  const save=(path,properties)=>put(path,'Microsoft.ServiceBus/Queues_CreateOrUpdate',200,{properties});
  const direct=(path,actor=owner,status=200)=>arm(path,getQueue,status,{},actor);
  await start();
  await put(groupURL,'Microsoft.Resources/ResourceGroups_CreateOrUpdate',201,{location:'eastus'});
  for(const namespace of [primary,secondary]){
    const reply=await native(busURL(namespaceID(namespace)),{method:'PUT',headers:{'Content-Type':'application/json'},
      body:JSON.stringify({location:'eastus',sku:{name:'Standard'}})});
    assert.ok([200,201].includes(reply.status),'native namespace fixture');
    assert.equal(reply.headers.get('X-Simulator-Azure-Operation'),'Microsoft.ServiceBus/Namespaces_CreateOrUpdate');
    await reply.arrayBuffer();
  }
  await save(emptyPath,{});
  await save(firstPath,configured);
  const peerSettings={maxDeliveryCount:91,requiresSession:false,deadLetteringOnMessageExpiration:true};
  await save(peerPath,peerSettings);
  await stop();native=null;
  const origin=await start(); // prove the inspected settings survive process restart
  const actual=await direct(firstPath), other=await direct(peerPath);
  assert.equal(actual.id,queueID(primary,queue));assert.equal(other.id,queueID(secondary,queue));
  assert.equal(actual.type,'Microsoft.ServiceBus/namespaces/queues');
  for(const [field,value] of Object.entries(configured))assert.equal(actual.properties[field],value);
  for(const [field,value] of Object.entries(peerSettings))assert.equal(other.properties[field],value);
  const persistedEmpty=await direct(emptyPath);
  for(const field of Object.keys(configured))assert.equal(Object.hasOwn(persistedEmpty.properties,field),false);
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
    assert.equal(opts.method??'GET','GET','saved queue settings must never write');
    assert.equal(new Headers(opts.headers).has('X-Simulator-Token'),false);
    assert.equal(new Headers(opts.headers).has('X-Simulator-Principal'),false);
    const reply=await native(path,opts,actor);
    calls.push({path,actor,status:reply.status,operation:reply.headers.get('X-Simulator-Azure-Operation')});
    if(!reply.ok){
      const error=await reply.json();throw Error(reply.status+': '+error.error.message);
    }
    if(holdPath===path){holdPath=undefined;held=reply;await holdPromise;}
    if(replace?.path===path){
      await reply.arrayBuffer();return new Response(JSON.stringify(replace.body),{status:200});
    }
    return reply;
  },catalog);
  const find=(selector,text,site=d)=>[...(site?.querySelectorAll(selector)??[])].find(n=>n.textContent.trim()===text);
  const ready=(text,site=d)=>{const button=find('button',text,site);return button&&!button.disabled&&button;};
  const pane=()=>d.querySelector('dialog[open]');
  const nsControl=()=>find('.azure-arm-scope label','Service Bus namespaces')?.control;
  const delivery=()=>[...(pane()?.querySelectorAll('section')??[])].find(s=>
    ['Delivery settings','配信設定'].includes(d.getElementById(s.getAttribute('aria-labelledby'))?.textContent));
  const fields=()=>Object.fromEntries([...(delivery()?.querySelectorAll('dt')??[])].map(t=>[t.textContent,t.nextElementSibling.textContent]));
  const raw=()=>pane()?.querySelector('pre');
  const reads=()=>calls.filter(c=>c.operation===getQueue);
  const choose=(select,value)=>{
    assert.ok(select&&!select.disabled);
    select.value=value;select.dispatchEvent(new w.Event('change',{bubbles:true}));
  };
  async function openButton(text,site=d){(await until(()=>ready(text,site),'missing enabled '+text)).click();}
  async function openQueues(){
    await until(()=>find('a.azure-row-link',group),'the new owner Resource groups page did not settle');
    await openButton('Queues');
    await until(()=>nsControl()&&!nsControl().disabled&&nsControl().value===primary,'initial queue namespace not settled');
  }
  async function waitRaw(){return until(()=>raw()&&pane()?.querySelector('[aria-busy=false]')&&raw(),'no signed queue read');}
  async function close(){
    await openButton('Close',pane());
    await until(()=>!pane(),'queue pane did not close');
  }
  mount(owner);await openQueues();
  const initial=calls.length;
  await openButton(queue);assert.deepEqual(JSON.parse((await waitRaw()).textContent),actual);
  assert.ok(delivery(),'authentic saved queue settings are present in JSON but no delivery settings section');
  assert.deepEqual(fields(),{
    'Maximum delivery count':'47','Message lock duration':'PT45S','Default message time to live':'P3D',
    'Sessions required':'Enabled','Dead-lettering on message expiration':'Disabled','Forward to':'fOrWaRd-QuEuE',
    'Forward dead-lettered messages to':'Empty',
  });
  assert.match(delivery().textContent,/Service Bus messages, sessions and forwarding are not simulated/);
  assert.equal(delivery().querySelector('button,input,select,a'),null);
  const lang=pane().querySelector('header select');choose(lang,'ja');
  await until(()=>find('h3','配信設定',pane()),'localized labels did not appear');
  assert.equal(fields()['最大配信数'],'47');
  assert.equal(fields()['転送先'],'fOrWaRd-QuEuE');
  choose(lang,'en');
  assert.deepEqual(calls.slice(initial).map(c=>[c.path,c.status,c.operation]),[[firstPath,200,getQueue]]);
  await close();

  await openButton(forward);await waitRaw();
  assert.deepEqual(Object.values(fields()),Array(7).fill('Not set'));
  await close();

  await save(firstPath,{...configured,maxDeliveryCount:59,deadLetteringOnMessageExpiration:true});
  const updated=await direct(firstPath);
  assert.equal(updated.properties.maxDeliveryCount,59);
  await openButton(queue);await waitRaw();
  assert.equal(fields()['Maximum delivery count'],'59');
  assert.equal(fields()['Dead-lettering on message expiration'],'Enabled');
  await close();

  replace={path:firstPath,body:other};
  await openButton(queue);
  await until(()=>pane()?.textContent.includes('did not match the selected Service Bus queue'),'same-name response in other namespace not refused');
  assert.equal(raw(),null);assert.equal(delivery(),undefined);
  replace=undefined;
  await close();

  hold(busURL(namespaceID(secondary)+'/queues'));
  const prior=reads().length;
  choose(nsControl(),secondary);
  await until(()=>held,'second scope list did not reach native');
  const stale=find('button.azure-row-link',queue);
  assert.ok(stale?.disabled,'old namespace row must not open while the new scope is loading');
  stale.click();assert.equal(pane(),null);assert.equal(reads().length,prior);
  release();
  await until(()=>nsControl()?.value===secondary&&!nsControl().disabled,'second namespace not settled');
  await openButton(queue);await waitRaw();
  assert.deepEqual(reads().slice(prior).map(c=>c.path),[peerPath]);
  assert.equal(fields()['Maximum delivery count'],'91');
  assert.equal(fields()['Sessions required'],'Disabled');
  assert.equal(fields()['Forward to'],'Not set');
  await close();

  hold(peerPath);await openButton(queue);
  await until(()=>held,'old selected identity native read did not start');
  mount(reader);
  await until(()=>[...d.querySelectorAll('[role=alert]')].some(x=>x.textContent.includes('403:')),'new selected identity not refused');
  release();await until(()=>held.bodyUsed,'old success body did not get consumed');
  assert.equal(pane(),null);assert.equal(delivery(),undefined);
  assert.equal(d.body.textContent.includes('Forward dead-lettered messages to'),false);

  mount(owner);await openQueues();
  const deleted=await native(firstPath,{method:'DELETE'});
  assert.ok([200,202,204].includes(deleted.status));await deleted.arrayBuffer();
  await openButton(queue);
  await until(()=>pane()?.textContent.includes('404:'),'missing queue not reported');
  assert.equal(delivery(),undefined);assert.equal(raw(),null);
  assert.equal((await direct(firstPath,owner,404)).error.code,'ResourceNotFound');
  assert.deepEqual(await direct(peerPath),other);
  assert.deepEqual(faults,[]);
});
