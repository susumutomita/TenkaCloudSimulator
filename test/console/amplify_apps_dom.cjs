// Opt-in: JSDOM_MODULE=/absolute/jsdom SIMULATOR_BINARY=/absolute/binary
//   node --test test/console/amplify_apps_dom.cjs
// Requires the matching served console bundle by default. With
// AMPLIFY_BUNDLE_SOURCE=checkout, verifies checked-out asset bytes against a
// separately retained native fixture; it is not an embedded-build witness.
// Both modes test the real Cloudscape DOM, not Chromium layout.
const assert = require('node:assert/strict');
const {spawn} = require('node:child_process');
const {createHash,randomBytes} = require('node:crypto');
const {mkdtemp,readFile,writeFile,rm} = require('node:fs/promises');
const {tmpdir} = require('node:os');
const path = require('node:path');
const {createRequire} = require('node:module');
const test = require('node:test');
const {setTimeout:sleep} = require('node:timers/promises');
const root = path.resolve(__dirname,'../../tools/console');
const {build} = createRequire(path.join(root,'package.json'))('esbuild');
const {JSDOM,VirtualConsole} = require(process.env.JSDOM_MODULE || 'jsdom');
const descriptor = '/_simulator/v1/catalog/aws', caps = '/_simulator/v1/capabilities';
const consoleEntry = '/_simulator/console/', bundlePath = consoleEntry + 'app.js';
const east = 'us-east-1', west = 'us-west-2', owner = 'simulator-admin';
const helper = 'synthetic-not-for-the-ui';
const again = 'Local Amplify shared name';
const blankName = ' \t  ';
const boundedID = /^\/apps\/d[a-z0-9]{1,19}$/;
const digest = bytes => createHash('sha256').update(bytes).digest('hex');
const href = region => '#/amplify?region=' + region;
const deferred = () => { let release; const promise = new Promise(done=>{release=done;}); return {release,promise}; };
async function until(check,why,limit=6000) {
  for(let end=Date.now()+limit;Date.now()<end;) { const result=check();if(result)return result;await sleep(20); }
  assert.fail(why);
}

function mount(html,url,errors) {
  const virtualConsole = new VirtualConsole().on('jsdomError',error=>errors.push(error.message));
  const {window} = new JSDOM(html,{url,runScripts:'outside-only',pretendToBeVisual:true,virtualConsole});
  Object.assign(window,{TextEncoder,TextDecoder,Headers,Request,Response,scrollTo(){},
    matchMedia:media=>({matches:false,media,addListener(){},removeListener(){},addEventListener(){},removeEventListener(){}}),
    ResizeObserver:class{observe(){}unobserve(){}disconnect(){}},IntersectionObserver:class{observe(){}unobserve(){}disconnect(){}}});
  window.HTMLElement.prototype.scrollIntoView=function(){};
  window.localStorage.setItem('tenkacloud-simulator-locale','en');
  return window;
}

test('Amplify pane and AWS shell keep native reads and navigation in the selected Region', {timeout:35000}, async () => {
  const binary=process.env.SIMULATOR_BINARY;
  assert.ok(binary&&path.isAbsolute(binary),'provide an absolute SIMULATOR_BINARY');
  const {outputFiles}=await build({absWorkingDir:root,bundle:true,platform:'browser',format:'iife',write:false,
    define:{'process.env.NODE_ENV':'"production"'},loader:{'.css':'empty'},stdin:{resolveDir:root,contents:
      "import React from 'react';import {createRoot} from 'react-dom/client';import View from './src/amplify-apps.jsx';"+
      "const root=createRoot(document.getElementById('fixture'));window.renderAmplify=props=>root.render(React.createElement(View,props));"+
      "window.unmountAmplify=()=>root.unmount();"}});
  const dir=await mkdtemp(path.join(tmpdir(),'tcs-amplify-dom-'));
  const token=randomBytes(32).toString('hex'),tf=path.join(dir,'fixture-token');
  const fixtures=[], calls=[]; let child,exit,window,native,hold,cleanupError,runError;
  try {
    await writeFile(tf,token+'\n',{mode:0o600});
    child=spawn(binary,['--listen','127.0.0.1:0','--state','state.sqlite','--token-file',tf],
      {cwd:dir,env:{PATH:'/nonexistent',HOME:dir,TMPDIR:dir},stdio:['ignore','pipe','ignore']});
    let log='',launchError;
    child.stdout.on('data',chunk=>{log=(log+chunk).slice(-8192)});
    exit=new Promise(done=>{child.once('exit',code=>done(code));child.once('error',e=>{launchError=e;done(-1)});});
    const origin=await until(()=>{
      if(launchError)throw launchError;
      assert.equal(child.exitCode,null,'local simulator exited');
      return /^AWS simulation endpoint (http:\/\/127\.0\.0\.1:[1-9][0-9]*)$/m.exec(log)?.[1];},'numeric loopback not reported');
    const unauthorized=await fetch(origin+caps,{redirect:'error',signal:AbortSignal.timeout(4000)});
    assert.equal(unauthorized.status,401); await unauthorized.arrayBuffer();
    const login=await fetch(origin+'/_simulator/login',{method:'POST',headers:{Origin:origin},
      body:new URLSearchParams({token}),redirect:'manual',signal:AbortSignal.timeout(4000)});
    assert.equal(login.status,303);
    const cookie=login.headers.getSetCookie()[0]?.split(';')[0];
    assert.ok(cookie);
    function request(route,method,region,headers={},body) {
      const url=new URL(route,origin);
      assert.equal(url.origin,origin);assert.ok(!url.username&&!url.password&&!url.hash);
      assert.ok([descriptor,caps,consoleEntry,bundlePath,'/apps'].includes(url.pathname)||boundedID.test(url.pathname));
      assert.ok([east,west].includes(region));
      const sent=new Headers(headers);
      sent.set('Origin',origin);sent.set('Cookie',cookie);sent.set('X-Simulator-Principal',owner);
      return fetch(url,{method,headers:sent,redirect:'error',signal:AbortSignal.timeout(4000),...(body!==undefined&&{body})});
    }
    native=async (route,region,method='GET',code=200,body)=>{
      const response=await request(route,method,region,{'Content-Type':'application/json','X-Simulator-Service':'amplify',
        'X-Simulator-Region':region},body===undefined?undefined:JSON.stringify(body));
      assert.equal(response.status,code,method+' '+route+' in '+region);
      return response.json();
    };
    const capability=await native(caps,east);
    assert.equal(capability.persistence,'file');
    assert.equal(capability.services.catalog.descriptors,descriptor);
    assert.equal(capability.consoleScope,undefined);
    for (const region of [east,west]) {
      const n=region===east?11:1;
      for(let i=0;i<n;i++){
        const name=i===0?again:i===1?blankName:'Local Amplify east '+i;
        const {app}=await native('/apps',region,'POST',200,{name,platform:region===east?'WEB':'WEB_COMPUTE',
          environmentVariables:{FIXTURE:helper},enableBranchAutoBuild:region===west});
        assert.match('/apps/'+app.appId,boundedID);
        assert.equal(app.name,name,'the native adapter retains the exact stored name');
        fixtures.push({region,id:app.appId,name});
      }
    }
    const eastRow=fixtures.find(row=>row.region===east&&row.name===again), westRow=fixtures.find(row=>row.region===west);
    assert.notEqual(eastRow.id,westRow.id);await native('/apps/'+eastRow.id,west,'GET',404);
    const errors=[];
    window=mount('<div id="fixture"></div>',origin+'/',errors);
    window.eval(outputFiles[0].text);
    function props(region, principal=owner, cap=capability) {
      return {origin,capabilities:cap,authenticationRequired:true,principal,region,scopeKey:region,
        request:async(route,options)=>{
          const url=new URL(route,origin), h=new Headers(options.headers);
          assert.equal(url.origin,origin);assert.equal(options.method,'GET');assert.equal(options.body,undefined);
          assert.equal(options.credentials,'same-origin');assert.equal(options.redirect,'error');
          assert.ok(!h.has('Authorization')&&!h.has('Cookie')&&!h.has('X-Simulator-Token')&&!h.has('X-Simulator-Principal'));
          if(url.pathname===descriptor)assert.equal(url.search,'');
          else {
            assert.equal(h.get('X-Simulator-Service'),'amplify');assert.equal(h.get('X-Simulator-Region'),region);
            if(url.pathname==='/apps') {
              assert.equal(url.searchParams.get('maxResults'),'10');
              assert.ok([...url.searchParams.keys()].every(name=>['maxResults','nextToken'].includes(name)));
            } else {assert.match(url.pathname,boundedID);assert.equal(url.search,'');}
          }
          const call={region,path:url.pathname,more:url.searchParams.has('nextToken'),signal:options.signal};
          calls.push(call);
          const result=await request(route,'GET',region,h);
          if(hold&&url.pathname==='/apps/'+eastRow.id&&region===east){hold.observed=call;await hold.promise;}
          return result;
        }};
    }
    const doc=window.document, shown=()=>doc.body.textContent,
      button=name=>[...doc.querySelectorAll('button')].find(el=>el.textContent.trim()===name),
      rows=()=>doc.querySelectorAll('tbody tr');
    window.renderAmplify(props(east));
    await until(()=>rows().length===11&&button(again),'East 10 + 1 inventory');
    assert.deepEqual(calls.slice(0,3).map(c=>[c.path,c.more]),[[descriptor,false],['/apps',false],['/apps',true]]);
    assert.ok(calls.slice(0,3).every(c=>c.region===east));
    assert.ok(!shown().includes(helper));
    const blank=fixtures.find(row=>row.name===blankName);
    const blankButton=button('Open app '+blank.id);
    assert.ok(blankButton,'a whitespace-only native name still has a visible detail action');
    blankButton.click();
    await until(()=>shown().includes('arn:aws:amplify:'+east+':000000000000:apps/'+blank.id),'actual detail for whitespace-only stored name');
    assert.equal((await native('/apps/'+blank.id,east)).app.name,blankName);
    hold=deferred();
    button(again).click();
    await until(()=>hold.observed,'East detail response reached real backend');
    window.renderAmplify(props(west));
    await until(()=>rows().length===1&&button(again)&&hold.observed.signal.aborted,'West Region retires in-flight detail and list');
    hold.release(); hold=null;
    const eastARN='arn:aws:amplify:'+east+':000000000000:apps/'+eastRow.id;
    assert.ok(!shown().includes(eastARN));
    button(again).click();
    const westARN='arn:aws:amplify:'+west+':000000000000:apps/'+westRow.id;
    await until(()=>shown().includes(westARN)&&shown().includes('Enabled'),'West native detail for exact selected app');
    assert.ok(shown().includes('WEB_COMPUTE'));
    assert.ok(!shown().includes(helper));
    assert.ok(!shown().includes(eastARN));
    assert.equal(calls.filter(c=>boundedID.test(c.path)).map(c=>c.path).join(','),'/apps/'+blank.id+',/apps/'+eastRow.id+',/apps/'+westRow.id);
    const count=calls.length;
    window.renderAmplify(props(west,'learner'));
    await until(()=>shown().includes('does not offer the Amplify app view'),'ordinary restricted selection is unavailable');
    window.renderAmplify(props(west,owner,{...capability,consoleScope:{region:west}}));
    await sleep(60);
    assert.equal(calls.length,count);assert.ok(!shown().includes(westARN));
    assert.deepEqual(errors,[]);

    window.unmountAmplify();window.close();calls.length=0;
    const mode=process.env.AMPLIFY_BUNDLE_SOURCE??'served';
    assert.ok(mode==='served'||mode==='checkout','choose served or checkout asset provenance');
    const manifest=JSON.parse(await readFile(path.join(root,'bundle-digests.json'),'utf8'));
    const served=await request(bundlePath,'GET',east);
    assert.equal(served.status,200);
    const servedBytes=Buffer.from(await served.arrayBuffer());
    const app=mode==='served'?servedBytes:await readFile(path.join(root,'../../internal/server/web/app.js'));
    assert.equal(digest(app),manifest['app.js'],'the mounted console must match the checked-in asset digest');
    if(mode==='checkout')assert.notEqual(digest(servedBytes),digest(app),'retained server does not attest the checked-out bundle');
    const html=await request(consoleEntry,'GET',east);
    assert.equal(html.status,200);
    window=mount(await html.text(),origin+consoleEntry+'#/home',errors);
    for(const transport of ['XMLHttpRequest','EventSource','WebSocket'])window[transport]=()=>assert.fail('unexpected alternate transport');
    window.fetch=async(route,options={})=>{
      const url=new URL(route,origin), h=new Headers(options.headers), method=options.method??'GET';
      assert.equal(url.origin,origin);assert.equal(method,'GET');assert.equal(options.body,undefined);
      assert.ok(!h.has('Authorization')&&!h.has('Cookie')&&!h.has('X-Simulator-Token'));
      if(url.pathname===caps)return request(route,method,east,h);
      assert.equal(h.get('X-Simulator-Principal'),owner);
      assert.equal(options.mode,'same-origin');assert.equal(options.redirect,'error');assert.equal(options.credentials,'same-origin');
      const region=url.pathname===descriptor?east:h.get('X-Simulator-Region');
      if(url.pathname===descriptor){assert.equal(url.search,'');assert.equal(h.get('X-Simulator-Service'),null);}
      else {
        assert.equal(h.get('X-Simulator-Service'),'amplify');
        if(url.pathname==='/apps'){
          assert.equal(url.searchParams.get('maxResults'),'10');
          assert.ok([...url.searchParams.keys()].every(name=>['maxResults','nextToken'].includes(name)));
        } else {assert.match(url.pathname,boundedID);assert.equal(url.search,'');}
      }
      calls.push({region,path:url.pathname});
      return request(route,method,region,h);
    };
    window.eval(app.toString('utf8'));
    const shell=window.document, shellText=node=>node?.textContent.trim(),
      all=(selector,base=shell)=>[...base.querySelectorAll(selector)],
      shellButton=label=>all('button').find(node=>shellText(node)===label),
      shellHas=label=>all('h1').some(node=>shellText(node)===label);
    const shellReady=(check,label)=>until(()=>{
      assert.deepEqual(errors,[]);
      return check();
    },label);
    const crumbs=()=>all('[aria-label="Breadcrumbs"] a');
    const currentAppNav=region=>{
      assert.ok(!all('a[href="#/cfn"]').some(a=>shellText(a)==='Stacks'),'no CloudFormation Stacks in Amplify navigation');
      const pages=all('nav a').filter(a=>shellText(a)==='Applications');
      assert.equal(pages.length,1,'one Applications item in the service sidebar');
      const sidebar=pages[0], header=all('a',sidebar.closest('nav')).find(a=>shellText(a)==='AWS Amplify');
      const crumb=crumbs().find(a=>shellText(a)==='AWS Amplify');
      assert.equal(sidebar.getAttribute('aria-current'),'page');
      for(const element of [sidebar,header,crumb])assert.equal(element?.getAttribute('href'),href(region));
      return {sidebar,crumb};
    };
    const openList=(region,length)=>shellReady(()=>window.location.hash===href(region)&&
      all('tbody tr').length===length&&shellButton(again),'mounted Amplify inventory for '+region);

    (await shellReady(()=>shell.querySelector('button[aria-label="Services"]:enabled'),'Services menu button')).click();
    const menu=await shellReady(()=>shell.getElementById('cloud-service-catalog'),'Services menu');
    (await shellReady(()=>all('nav button',menu).find(el=>shellText(el)==='Frontend Web and Mobile'),'native Frontend category')).click();
    const card=await shellReady(()=>{
      const cards=all('[role="menuitem"]',menu);
      return cards.length===1&&cards[0].getAttribute('aria-label')==='AWS Amplify'&&cards[0];
    },'one Amplify product card');
    card.click();await openList(east,11);currentAppNav(east);
    assert.deepEqual(calls.map(c=>c.path),[descriptor,'/apps','/apps']);

    (await shellReady(()=>shell.querySelector('button[title="Region"]')||shellButton(east),'Region picker')).click();
    (await shellReady(()=>all('[role="menuitem"]').find(node=>shellText(node)===west),'West Region option')).click();
    await openList(west,1);
    const western=currentAppNav(west), bookmark=western.crumb.getAttribute('href');
    assert.equal(bookmark,href(west));
    for(const source of ['sidebar','crumb']){
      (await openList(west,1)).click();
      await shellReady(()=>shell.body.textContent.includes(westARN),'exact West app detail');
      const from=calls.length;
      currentAppNav(west)[source].click();
      await shellReady(()=>!shell.body.textContent.includes(westARN)&&shellButton(again)&&
        calls.slice(from).some(c=>c.path==='/apps'&&c.region===west),'the '+source+' returns to the West list');
      assert.equal(window.location.hash,bookmark);
    }
    crumbs().find(a=>shellText(a)==='Console Home').click();
    await shellReady(()=>window.location.hash==='#/home'&&shellHas('Console Home'),'Console Home breadcrumb works');
    window.location.hash=bookmark;
    await openList(west,1);currentAppNav(west);
    const prior=calls.length;
    window.location.hash='#/amplify?region='+east+'&region='+west;
    await shellReady(()=>shellHas('Console unavailable'),'malformed Amplify URL stays unavailable');
    assert.ok(crumbs().some(a=>a.getAttribute('href')==='#/home'));
    assert.ok(!all('nav a').some(a=>['Applications','AWS Amplify','Stacks'].includes(shellText(a))));
    await sleep(75);assert.equal(calls.length,prior,'unavailable view made no Amplify requests');
    assert.ok(!shell.body.textContent.includes(helper));
    process.stdout.write('Amplify DOM asset='+mode+' sha256='+digest(app)+' server_asset='+digest(servedBytes)+'\n');
  } catch(error) { runError=error; }
  finally {
    hold?.release();window?.unmountAmplify?.();window?.close();
    try {
      for (const {region,id} of fixtures) {
        await native('/apps/'+id,region,'DELETE');
        await native('/apps/'+id,region,'GET',404);
      }
      for (const region of [east,west]) if(native) assert.deepEqual((await native('/apps',region)).apps,[]);
    } catch(error) { cleanupError=error; }
    finally {
      if(child?.pid&&child.exitCode===null&&child.signalCode===null){
        child.kill('SIGTERM');const timer=setTimeout(()=>child.kill('SIGKILL'),3800);
        try{await exit;}finally{clearTimeout(timer);}
      }
      await rm(dir,{force:true,recursive:true});
    }
  }
  if(cleanupError)throw new AggregateError([...(runError?[runError]:[]),cleanupError],'fixture cleanup did not complete');
  if(runError)throw runError;
});
