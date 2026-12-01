// The exact mounted catalog uses an explicitly supplied clean native simulator.
// This test owns only synthetic declarations and disposable, numeric-loopback
// SQLite state. It does not invoke a pipeline, action, role, S3 or CodeBuild.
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

const east='us-east-1',west='us-west-2',owner='simulator-admin',reader='codepipeline-fixture-list-only';
const name='catalog-pipe@read', descriptor='/_simulator/v1/catalog/aws', capabilities='/_simulator/v1/capabilities';
const reference='/_simulator/docs/catalog/codepipeline.json', login='/_simulator/login';
const access='/_simulator/v1/access', policy='/_simulator/v1/iam/principals/'+reader+'/policy';
const target='CodePipeline_20150709.';
const listed='ListPipelines', detail='GetPipeline', tags='ListTagsForResource';
const panelTitle='Saved stages and actions';

const action=(actionName,category,provider,fields={})=>({
  name:actionName,actionTypeId:{category,owner:'AWS',provider,version:'1'},...fields,
});
const declaration = stageName => ({
  name,roleArn:'arn:aws:iam::000000000000:role/catalog-fixture-role',
  artifactStore:{type:'S3',location:'catalog-fixture-bucket'},
  stages:[
    {name:'SourceStage',actions:[action('ArchiveSource','Source','S3',{
      configuration:{S3Bucket:'catalog-fixture-source',S3ObjectKey:'declaration.json'},
      outputArtifacts:[{name:'source'}],
    })]},
    {name:stageName,actions:[
      action('Compile','Build','CodeBuild',{runOrder:2,configuration:{ProjectName:'catalog-fixture-build'},inputArtifacts:[{name:'source'}]}),
      action('Checks','Test','CodeBuild',{runOrder:1}),
    ]},
  ],
});
async function until(check,message) {
  for(let end=Date.now()+6500;Date.now()<end;) {
    const result=check();if(result)return result;await delay(20);
  }
  assert.fail(message);
}
async function checkedBinary() {
  const {SIMULATOR_BINARY:file,SIMULATOR_BINARY_SHA256:digest,SIMULATOR_NATIVE_REVISION:revision}=process.env;
  assert.ok(isAbsolute(file||'')&&/^[a-f0-9]{64}$/.test(digest||'')&&/^[a-f0-9]{40}$/.test(revision||''),
    'a clean explicitly pinned local simulator binary is required');
  const hash=createHash('sha256');let tail='',clean=false,pin=false;
  for await(const chunk of createReadStream(file)) {
    hash.update(chunk);
    const data=tail+chunk.toString('latin1');
    clean||=data.includes('build\tvcs.modified=false\n');
    pin||=data.includes('build\tvcs.revision='+revision+'\n');
    tail=data.slice(-128);
  }
  assert.ok(clean&&pin);
  assert.equal(hash.digest('hex'),digest);
  return file;
}

test('CodePipeline displays only the authenticated selected regional declaration without a new request', {timeout:60000},async()=>{
  const binary=await checkedBinary();
  const program=(await build({absWorkingDir:consoleRoot,bundle:true,platform:'browser',format:'iife',write:false,
    loader:{'.css':'empty'},define:{'process.env.NODE_ENV':'"production"'},stdin:{resolveDir:consoleRoot,loader:'jsx',contents:`
      import React from 'react';import {flushSync} from 'react-dom';import {createRoot} from 'react-dom/client';
      import CatalogView from './src/catalog.jsx';import {LocaleProvider} from './src/i18n.jsx';
      const root=createRoot(document.getElementById('root'));
      window.mount=(region,principal,request,capabilities,viewKey=region+'|'+principal)=>
        root.render(<LocaleProvider key={viewKey}><CatalogView region={region} principal={principal}
          request={request} catalog={capabilities.services.catalog} capabilities={capabilities}
          authenticationRequired onSaving={()=>{}}/></LocaleProvider>);
      window.commitMount=(...args)=>flushSync(()=>window.mount(...args));
      // Test-only reflection of committed state in the already-pinned React
      // mount. Return field names, never readback or fixture values.
      window.pipelineStateShape=()=>{
        const queue=[root._internalRoot.current];
        while(queue.length){
          const fiber=queue.pop();
          if(fiber.type?.name==='CatalogViewBody'){
            const shapes=[];
            for(let hook=fiber.memoizedState;hook;hook=hook.next){
              const state=hook.memoizedState;
              if(state&&Object.hasOwn(state,'scope')&&Number.isSafeInteger(state.epoch)){
                shapes.push({
                  fields:Object.keys(state).sort().join(','),
                  stageFields:(state.stages||[]).map(stage=>Object.keys(stage).sort().join(',')),
                  actionFields:(state.stages||[]).flatMap(stage=>stage.actions.map(action=>Object.keys(action).sort().join(','))),
                });
              }
            }
            return JSON.stringify(shapes);
          }
          if(fiber.sibling)queue.push(fiber.sibling);
          if(fiber.child)queue.push(fiber.child);
        }
        throw Error('Committed catalog fiber unavailable');
      };
      window.unmount=()=>root.unmount();`}})).outputFiles[0].text;
  const dir=await mkdtemp(join(tmpdir(),'tcs-codepipeline-stages-dom-'));
  const token=randomBytes(32).toString('hex'),tokenFile=join(dir,'fixture-token');
  const routes=new Set(['/',descriptor,capabilities,reference,login,access,policy]);
  const fixtureOps=new Set(['CreatePipeline','DeletePipeline',listed,detail]);
  const normalCalls=new Set([listed,detail,tags]);
  const existing=new Set(),calls=[],faults=[];
  let child,exit,origin,session,held,dom,override;
  async function raw(path,{method='GET',headers,body}={},cookie) {
    const url=new URL(path,origin);
    assert.equal(url.href,origin+path);
    assert.ok(routes.has(path),'only owned loopback fixture routes');
    const h=new Headers(headers);h.set('Origin',origin);
    if(cookie)h.set('Cookie',cookie);
    return fetch(url,{method,headers:h,body,redirect:path===login?'manual':'error',signal:AbortSignal.timeout(6500)});
  }
  async function signIn(accessToken) {
    const response=await raw(login,{method:'POST',body:new URLSearchParams({token:accessToken})});
    assert.equal(response.status,303);
    const cookies=response.headers.getSetCookie();assert.equal(cookies.length,1);assert.match(cookies[0],/; HttpOnly(?:;|$)/i);
    await response.arrayBuffer();
    return cookies[0].split(';',1)[0];
  }
  async function start() {
    child=spawn(binary,['--listen','127.0.0.1:0','--state',join(dir,'fixture.sqlite'),'--token-file',tokenFile],
      {cwd:dir,env:{HOME:dir,TMPDIR:dir,PATH:'/nonexistent'},stdio:['ignore','pipe','ignore']});
    let output='',spawnError;
    child.stdout.on('data',data=>output=(output+data).slice(-8192));
    exit=new Promise(done=>{child.once('exit',done);child.once('error',error=>{spawnError=error;done(-1);});});
    origin=await until(()=>{if(spawnError)throw spawnError;assert.equal(child.exitCode,null);
      return /^AWS simulation endpoint (http:\/\/127\.0\.0\.1:[1-9][0-9]*)$/m.exec(output)?.[1];},'numeric simulator listener');
    session=await signIn(token);
  }
  async function stop() {
    if(!child?.pid)return;
    child.kill('SIGTERM');const timer=setTimeout(()=>child.kill('SIGKILL'),3500);
    try{assert.equal(await exit,0);}finally{clearTimeout(timer);child=null;}
  }
  async function control(path,method,value) {
    const reply=await raw(path,{method,headers:{'X-Simulator-Token':token,'Content-Type':'application/json'},body:JSON.stringify(value)});
    assert.equal(reply.status,200,path);
    const text=await reply.text();return text?JSON.parse(text):null;
  }
  async function native(region,op,fields={},status=200) {
    assert.ok(fixtureOps.has(op));
    const reply=await raw('/',{method:'POST',headers:{'X-Amz-Target':target+op,'X-Simulator-Region':region,'Content-Type':'application/x-amz-json-1.1'},body:JSON.stringify(fields)},session);
    assert.equal(reply.status,status,region+' '+op);return reply.json();
  }
  async function discover(path) {
    const response=await raw(path,{},session);assert.equal(response.status,200,path);return response.json();
  }
  function client(cookie,actor) {
    return async (path,init={})=>{
      const headers=new Headers(init.headers);
      assert.ok(!headers.has('X-Simulator-Token')&&!headers.has('X-Simulator-Principal'));
      headers.set('X-Simulator-Principal',actor);
      if(path===descriptor) {
        assert.equal(init.method??'GET','GET');
        return raw(path,{headers},cookie);
      }
      assert.equal(path,'/');assert.equal(init.method,'POST');
      const t=headers.get('X-Amz-Target'),operation=t?.slice(target.length);
      // The stock AWS catalog initially loads another product. Only the
      // actual read-only CodePipeline wire can leave this mounted fixture;
      // the out-of-scope default read gets a local refusal, never a native write.
      if(!t?.startsWith(target))throw Error('Unrelated initial catalog product is outside this fixture.');
      assert.ok(normalCalls.has(operation),'the browser fixture only allows existing read calls');
      const region=headers.get('X-Simulator-Region'),body=JSON.parse(init.body);
      assert.ok([east,west].includes(region));
      const response=await raw('/',{method:'POST',headers,body:init.body},cookie);
      const event={operation,region,body,actor,status:response.status};calls.push(event);
      if(!response.ok){await response.arrayBuffer();throw Error('Native '+operation+' '+response.status);}
      if(held&&held.region===region&&operation===detail&&!held.arrived) {
        const hold=held;hold.arrived=true;await hold.pending;hold.released=true;
      }
      if(override&&operation===detail&&region===east) {
        const payload=await response.json();
        override(payload.pipeline);
        return new Response(JSON.stringify(payload),{status:200});
      }
      return response;
    };
  }
  try {
    await writeFile(tokenFile,token+'\n',{mode:0o600});await start();
    for(const [region,stage] of [[east,'EastBuild'],[west,'WestBuild']]){
      assert.equal((await native(region,'CreatePipeline',{pipeline:declaration(stage)})).pipeline.version,1);
      existing.add(region);
    }
    await stop();await start();
    const saved=(await native(east,detail,{name})).pipeline;
    assert.ok(saved.name===name&&saved.version===1&&saved.stages[1].name==='EastBuild');
    assert.ok(!Object.hasOwn(saved.stages[0].actions[0],'runOrder'));
    const westSaved=(await native(west,detail,{name})).pipeline;
    assert.equal(westSaved.stages[1].name,'WestBuild');
    const mounted=await discover(capabilities),descriptors=await discover(descriptor);
    const service=descriptors.services.find(row=>row.model==='codepipeline');
    assert.equal(mounted.services.catalog.descriptors,descriptor);
    assert.equal(service.resources.find(res=>res.kind==='pipeline').operations.read.wrapper,'pipeline');
    const spec=await discover(reference);
    assert.equal(spec.paths['/'].post.operationId,'codepipelineJSONOperation');
    assert.ok(spec.components.schemas.GetPipelineInput);

    const listOnlyPolicy={Version:'2012-10-17',Statement:[{Effect:'Allow',Action:'codepipeline:ListPipelines',Resource:'*'}]};
    await control(policy,'PUT',listOnlyPolicy);
    const limited=await control(access,'POST',{Principal:reader});
    assert.equal(limited.Principal,reader);
    const deniedSession=await signIn(limited.AccessToken);

    dom=new JSDOM('<div id="root"></div>',{url:origin+'/_simulator/console/',runScripts:'outside-only',pretendToBeVisual:true,
      virtualConsole:new VirtualConsole().on('jsdomError',error=>faults.push(error.message)).on('error',()=>faults.push('browser console error'))});
    const w=dom.window,d=w.document;
    Object.assign(w,{TextEncoder,TextDecoder,
      matchMedia:query=>({matches:false,media:query,addEventListener(){},removeEventListener(){},addListener(){},removeListener(){}}),
      ResizeObserver:class{observe(){} unobserve(){} disconnect(){}},
      IntersectionObserver:class{observe(){} unobserve(){} disconnect(){}}});
    w.HTMLElement.prototype.scrollIntoView=function(){};
    w.eval(program);
    const text=value=>d.body.textContent.includes(value);
    const find=(selector,label)=>[...d.querySelectorAll(selector)].find(node=>(node.getAttribute('aria-label')||node.textContent.trim())===label);
    const panel=()=>find('section',panelTitle);
    const stageTable=stage=>[...d.querySelectorAll('table')].find(table=>table.getAttribute('aria-label')==='Actions for '+stage);
    const rawStages=()=>[...d.querySelectorAll('pre.catalog-json')].find(node=>node.textContent.includes('ArchiveSource'));
    const button=label=>find('button',label);
    const ready=label=>{const b=button(label);return b&&!b.disabled&&b;};
    const beforeGet=()=>calls.filter(row=>row.operation===detail).length;
    function holdDetail(region) {
      const claim={region};
      claim.pending=new Promise(resolve=>{claim.release=resolve;});
      held=claim;return claim;
    }
    const shapes=()=>JSON.parse(w.pipelineStateShape());
    const acceptedShape=[{fields:'epoch,name,scope,stages,version',
      stageFields:['actions,name','actions,name'],
      actionFields:Array(3).fill('category,name,provider,runOrder')}];
    async function selectCodePipeline(label='Catalog service') {
      const trigger=await until(()=>find('label',label)?.control,'catalog service selector');
      trigger.dispatchEvent(new w.MouseEvent('mousedown',{button:0,bubbles:true,cancelable:true}));
      const option=await until(()=>[...d.querySelectorAll('[role="option"]')].find(node=>node.textContent.includes('AWS CodePipeline')),'CodePipeline service option');
      option.dispatchEvent(new w.MouseEvent('mouseup',{button:0,bubbles:true,cancelable:true}));
    }
    const chooseView=async(region,actor,request,viewKey)=>{
      const old=calls.length;
      w.mount(region,actor,request,mounted,viewKey);
      await selectCodePipeline();
      await until(()=>calls.slice(old).some(row=>row.operation===listed&&row.region===region&&row.actor===actor&&row.status===200),'native scoped ListPipelines');
      await until(()=>find('a',name),'listed exact native pipeline row');
    };
    async function open(toolbar=false) {
      const previous=beforeGet();
      const link=await until(()=>find('a',name),'pipeline selection');
      if(toolbar){
        link.closest('tr').querySelector('input[type=radio]').click();
        (await until(()=>ready('View details'),'View details button')).click();
      }else link.click();
      return previous;
    }
    async function back() {
      const old=calls.length;
      const link=await until(()=>find('a','Pipelines'),'Pipelines breadcrumb');
      link.click();
      await until(()=>calls.slice(old).some(x=>x.operation===listed),'returned to native list');
      await until(()=>find('a',name),'restored native row');
    }
    const eastOwner=client(session,owner);
    const eastView='held-east-instance';
    await chooseView(east,owner,eastOwner,eastView);
    const startRead=await open(true);
    await until(()=>rawStages(),'native declaration already present in unchanged raw JSON');
    assert.ok(panel(),'selected native CodePipeline declaration needs a grouped stage/action view');
    const headings=[...panel().querySelectorAll('h3')].map(node=>node.textContent.trim());
    assert.deepEqual(headings,['SourceStage','EastBuild'],'stage ordering follows the stored declaration');
    const source=stageTable('SourceStage'), buildTable=stageTable('EastBuild');
    assert.ok(source&&buildTable,'stage tables have distinct accessible names');
    const cells=table=>[...table.querySelectorAll('tbody tr')].map(row=>[...row.querySelectorAll('td')].map(cell=>cell.textContent.trim()));
    assert.deepEqual(cells(source),[['ArchiveSource','Source','S3','Not set']]);
    assert.deepEqual(cells(buildTable),[['Compile','Build','CodeBuild','2'],['Checks','Test','CodeBuild','1']]);
    assert.equal(panel().textContent.includes(saved.stages[1].actions[0].configuration.ProjectName),false);
    assert.equal(rawStages().textContent.includes(saved.stages[1].actions[0].configuration.ProjectName),true);
    assert.equal(panel().querySelector('a,button,input,textarea'),null);
    assert.ok(text('No execution or transition status is available.'));
    assert.equal(beforeGet(),startRead+1);
    assert.deepEqual(calls.filter(row=>row.operation===detail).at(-1),{operation:detail,region:east,body:{name},actor:owner,status:200});
    assert.equal(calls.filter(row=>row.operation===tags).length,1,'stock independent tag read remains a single existing call');
    assert.deepEqual(shapes(),acceptedShape,'additional committed state must not reference the native declaration or selected row');

    // The real shell normally remounts this view on authority changes. A new
    // request transport in the same component still cannot reuse its summary.
    const beforeReplacement=calls.length;
    w.mount(east,owner,client(session,owner),mounted,eastView);
    await until(()=>!panel(),'old transport cannot supply a summary in the mounted view');
    await until(()=>!shapes().length,'old transport has no committed summary state');
    assert.ok(rawStages(),'shared legacy diagnostic remains unchanged');
    assert.equal(calls.length,beforeReplacement);

    await back();
    const retiredInPlace=holdDetail(east);
    await open();await until(()=>retiredInPlace.arrived,'native detail pending in mounted scope');
    w.commitMount(east,owner,client(session,owner),mounted,eastView);
    retiredInPlace.release();
    await until(()=>retiredInPlace.released&&rawStages(),'old response reaches only existing diagnostic path');
    assert.equal(panel(),undefined);assert.deepEqual(shapes(),[],'retired in-flight read cannot commit a summary');
    held=null;

    await back();
    override=value=>{value.stages[1].actions[0].runOrder='2';};
    await open();await until(()=>panel()&&text('Saved stage details could not be verified.'),'invalid declaration shape is reported');
    assert.equal(stageTable('EastBuild'),undefined);
    assert.ok(rawStages());
    await back();override=value=>{value.name='not-selected';};
    await open();await until(()=>panel()&&text('Saved stage details could not be verified.'),'mismatched identity is refused by the summary');
    assert.equal(stageTable('EastBuild'),undefined);
    assert.ok(rawStages());
    await back();override=null;

    const oldRead=holdDetail(east);
    await open();await until(()=>oldRead.arrived,'native regional read in flight');
    await chooseView(west,owner,client(session,owner));
    await open();
    await until(()=>stageTable('WestBuild'),'same name and version from current Region');
    oldRead.release();
    await until(()=>oldRead.released,'retired response delivered');
    await delay(45);
    held=null;
    assert.equal(stageTable('EastBuild'),undefined);
    assert.ok(stageTable('WestBuild'));

    // Read successfully then revisit the same list with the same mounted
    // component and authenticated principal, after its native Get permission
    // is withdrawn. The projection must be retired at Back/load and must not
    // be retained or revived by the later native refusal.
    await control(policy,'PUT',{...listOnlyPolicy,Statement:[...listOnlyPolicy.Statement,
      {Effect:'Allow',Action:'codepipeline:GetPipeline',Resource:'arn:aws:codepipeline:'+east+':000000000000:'+name},
    ]});
    await chooseView(east,reader,client(deniedSession,reader));
    await open();
    await until(()=>stageTable('EastBuild')&&rawStages(),'temporarily admitted read and stock JSON');
    assert.deepEqual(shapes(),acceptedShape);
    await back();
    assert.deepEqual(shapes(),[],'Back/load retires committed summary state, not just its DOM');
    assert.equal(panel(),undefined);assert.equal(rawStages(),undefined);
    await control(policy,'PUT',listOnlyPolicy);
    const deniedStart=await open();
    await until(()=>text('Native GetPipeline 403'),'native GetPipeline denied after an authorized ListPipelines');
    assert.equal(panel(),undefined);assert.equal(rawStages(),undefined);
    assert.deepEqual(shapes(),[],'native refusal cannot restore previous summary state');
    assert.equal(beforeGet(),deniedStart+1);
    assert.equal(calls.at(-1).status,403);

    w.localStorage.setItem('tenkacloud-simulator-locale','ja');
    // Switch locale only within a freshly mounted genuine view. The radio
    // label is still the exact native name and only the static UI translates.
    const prior=calls.length;w.mount(east,owner,eastOwner,mounted,'jp');
    await until(()=>d.documentElement.lang==='ja','Japanese locale mounted');
    await selectCodePipeline('カタログサービス');
    await until(()=>calls.slice(prior).some(row=>row.operation===listed&&row.actor===owner),'Japanese selected native list');
    (await until(()=>d.querySelector('tr input[type=radio]'),'Japanese native row')).click();
    (await until(()=>ready('詳細を表示'),'Japanese details button')).click();
    await until(()=>find('h2','保存済みのステージとアクション'),'localized panel heading');
    assert.ok(find('h3','EastBuild')&&text('未設定'));

    w.localStorage.setItem('tenkacloud-simulator-locale','en');
    await chooseView(east,owner,eastOwner,'east-deleted');
    await native(east,'DeletePipeline',{name});
    existing.delete(east);
    const missingStart=await open();
    const missing=await until(()=>calls.filter(row=>row.operation===detail).slice(missingStart).find(row=>row.status>=400),'missing native detail refused');
    assert.equal(missing.status,400);
    await until(()=>text('Native GetPipeline 400'),'missing detail reported');
    assert.equal(panel(),undefined);assert.equal(rawStages(),undefined);
    assert.equal((await native(east,detail,{name},400)).__type?.split('#').at(-1),'PipelineNotFoundException');
    assert.deepEqual(faults,[]);
  } finally {
    if(held?.release)held.release();
    if(dom){try{dom.window.unmount?.();}finally{dom.window.close();}}
    try{
      if(child?.pid&&session)for(const region of existing){
        await native(region,'DeletePipeline',{name});
        assert.equal((await native(region,listed)).pipelines.length,0);
      }
    }finally{try{await stop();}finally{await rm(dir,{recursive:true,force:true});}}
  }
});
