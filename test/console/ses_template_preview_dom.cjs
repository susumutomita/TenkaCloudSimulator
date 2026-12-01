// JSDOM_MODULE=... node test/console/ses_template_preview_dom.cjs BINARY BINARY_SHA256 APP_SHA256 REVISION
// Exact embedded console + actual authenticated local SES storage and protocol;
// this is not Chromium/layout, AWS, or an email sending test.
const assert=require('node:assert/strict');
const {spawn}=require('node:child_process');
const {createHash,randomBytes}=require('node:crypto');
const {createReadStream}=require('node:fs');
const {mkdtemp,rm,writeFile}=require('node:fs/promises');
const {join,resolve}=require('node:path');
const {tmpdir}=require('node:os');
const {setTimeout:sleep}=require('node:timers/promises');
const {JSDOM,VirtualConsole}=require(resolve(process.env.JSDOM_MODULE));
const [binary,binarySha,appSha,revision]=process.argv.slice(2);
const east='us-east-1',west='us-west-2',account='000000000000',actor='simulator-admin';
const catalog='/_simulator/v1/catalog/aws',caps='/_simulator/v1/capabilities',consolePath='/_simulator/console/';
const templates='/v2/email/templates',product='Amazon Simple Email Service';
const name='-preview-'+randomBytes(5).toString('hex'), template=templates+'/'+name, render=template+'/render';
const textOf=el=>el?.textContent.trim();
const label=el=>el?.getAttribute('aria-label')||textOf(el);
const mimeOutput='pre[aria-label="Rendered MIME"]';
const deferred=()=>{let release;const promise=new Promise(done=>release=done);return {promise,release};};
async function until(test,why,diag=()=>undefined) {
  for(let end=Date.now()+8000;Date.now()<end;){const selected=test();if(selected)return selected;await sleep(20);}
  assert.fail(why+' '+JSON.stringify(diag()));
}
async function verifyBinary(file) {
  const digest=createHash('sha256');let tail='',exact=false,clean=false;
  for await(const bytes of createReadStream(file)) {
    digest.update(bytes); const text=tail+bytes.toString('latin1');
    exact||=text.includes('build\tvcs.revision='+revision+'\n');clean||=text.includes('build\tvcs.modified=false\n');tail=text.slice(-128);
  }
  assert.equal(digest.digest('hex'),binarySha);assert.ok(exact&&clean,'binary is not the exact clean simulator');
}
async function run(){
  assert.ok(binary&&[binarySha,appSha].every(s=>/^[a-f0-9]{64}$/.test(s||''))&&/^[a-f0-9]{40}$/.test(revision||''));
  const executable=resolve(binary);await verifyBinary(executable);
  const state=await mkdtemp(join(tmpdir(),'tcs-ses-preview-dom-'));
  const fixtures=[],calls=[],faults=[];let child,exit,w,native,hold,failure,receipt;
  try {
    const token=randomBytes(32).toString('hex'),tokenFile=join(state,'fixture-token');
    await writeFile(tokenFile,token+'\n',{mode:0o600});
    child=spawn(executable,['--listen','127.0.0.1:0','--state',join(state,'state.sqlite'),'--token-file',tokenFile],
      {cwd:state,env:{PATH:'/usr/bin:/bin',HOME:state,TMPDIR:state,LANG:'C.UTF-8'},stdio:['ignore','pipe','pipe']});
    let log='',error;
    exit=new Promise(done=>{child.once('exit',done);child.once('error',e=>{error=e;done();});});
    for(const stream of [child.stdout,child.stderr])stream.on('data',bytes=>log=(log+bytes).slice(-8192));
    const origin=await until(()=>{if(error)throw error;assert.equal(child.exitCode,null);return /Console (http:\/\/127\.0\.0\.1:[1-9][0-9]*)\//.exec(log)?.[1];},'actual numeric loopback listener');
    const outage=await fetch(origin+caps,{redirect:'error',signal:AbortSignal.timeout(6000)});
    assert.equal(outage.status,401);await outage.arrayBuffer();
    const login=await fetch(origin+'/_simulator/login',{method:'POST',headers:{Origin:origin},
      body:new URLSearchParams({token}),redirect:'manual',signal:AbortSignal.timeout(6000)});
    assert.equal(login.status,303);assert.equal(login.headers.get('location'),consolePath);
    const session=login.headers.getSetCookie();assert.equal(session.length,1);assert.match(session[0],/; HttpOnly(?:;|$)/i);
    const cookie=session[0].split(';',1)[0];
    async function request(path,init={}) {
      const url=new URL(path,origin);assert.equal(url.origin,origin);assert.ok(!url.username&&!url.password&&!url.hash);
      const headers=new Headers(init.headers);headers.set('Cookie',cookie);headers.set('Origin',origin);
      return fetch(url,{...init,headers,redirect:'error',signal:AbortSignal.timeout(6000)});
    }
    const response=await request(caps);assert.equal(response.status,200);assert.equal(response.headers.get('X-Simulator-Authentication'),'required');
    const capability=await response.json();assert.equal(capability.persistence,'file');assert.equal(capability.consoleScope,undefined);
    const descriptorResponse=await request(catalog);assert.equal(descriptorResponse.status,200);
    const descriptors=(await descriptorResponse.json()).services.filter(s=>s.model==='sesv2');
    assert.equal(descriptors.length,1);const d=descriptors[0];
    assert.equal(d.account,account);assert.equal(d.source.sha256,'5a78307a831baa7f46132735d4b6eb56b10792a1596d342dfbe6586fca668f84');
    assert(d.operations.includes('TestRenderEmailTemplate'));
    assert.equal(d.resources.find(r=>r.kind==='emailTemplate').operations.read.name,'GetEmailTemplate');
    const [html,app]=await Promise.all(['','app.js'].map(async part=>{
      const out=await request(consolePath+part);assert.equal(out.status,200);return Buffer.from(await out.arrayBuffer());
    }));
    assert.equal(createHash('sha256').update(app).digest('hex'),appSha,'served app.js must be the exact console bundle');
    native=async(region,method,path,input,status=200)=>{
      const out=await request(path,{method,headers:{'Content-Type':'application/json','X-Simulator-Region':region,
        'X-Simulator-Principal':actor,'X-Simulator-Service':'ses'},...(input&&{body:JSON.stringify(input)})});
      const text=await out.text();assert.equal(out.status,status,method+' '+path+' '+text);return text?JSON.parse(text):null;
    };
    const shape=place=>({Subject:'Hello {{name}}',Text:place+': Welcome {{name}}',Html:'<em>'+place+': Welcome {{name}}</em>'});
    for(const [region,place] of [[east,'East'],[west,'West']]){
      const body={TemplateName:name,TemplateContent:shape(place)};
      await native(region,'POST',templates,body);
      fixtures.push({region,body});
      assert.deepEqual(await native(region,'GET',template),body);
    }
    const vc=new VirtualConsole().on('jsdomError',e=>faults.push(e.message));
    w=new JSDOM(html.toString('utf8'),{url:origin+consolePath+'#/home?region='+east,
      runScripts:'outside-only',pretendToBeVisual:true,virtualConsole:vc}).window;
    Object.assign(w,{TextEncoder,TextDecoder,Headers,Request,Response,scrollTo(){},
      matchMedia:media=>({matches:false,media,addListener(){},removeListener(){},addEventListener(){},removeEventListener(){}}),
      ResizeObserver:class{observe(){} unobserve(){} disconnect(){}},IntersectionObserver:class{observe(){} unobserve(){} disconnect(){}}});
    w.HTMLElement.prototype.scrollIntoView=function(){};
    w.localStorage.setItem('tenkacloud-simulator-locale','en');
    for(const alternate of ['XMLHttpRequest','WebSocket','EventSource'])w[alternate]=()=>{faults.push(alternate);throw Error('alternate transport');};
    w.fetch=async(path,init={})=>{
      try{
        const url=new URL(path,origin),method=init.method??'GET',headers=new Headers(init.headers),p=url.pathname;
        assert.equal(url.origin,origin);assert.ok(!headers.has('Cookie')&&!headers.has('Authorization')&&!headers.has('X-Simulator-Token'));
        const region=headers.get('X-Simulator-Region');
        if (p===render) {
          assert.equal(method,'POST');assert.equal(url.search,'');assert.equal(headers.get('Content-Type'),'application/json');
          assert.equal(headers.get('X-Simulator-Service'),'ses');assert.equal(headers.get('X-Simulator-Principal'),actor);
          assert.ok([east,west].includes(region));assert.ok(init.signal);assert.equal(init.redirect,'error');assert.equal(init.credentials,'same-origin');
        } else {
          assert.equal(method,'GET','ordinary console preview must make no state-changing request');
          assert.ok([caps,catalog,templates,template,'/v2/email/configuration-sets','/v2/email/tags'].includes(p),p);
          if(p.startsWith('/v2/')){assert.equal(headers.get('X-Simulator-Service'),'ses');assert.ok([east,west].includes(region));}
        }
        const call={method,path:p,region,body:init.body,signal:init.signal};calls.push(call);
        const out=await request(url,{method,headers,body:init.body});call.status=out.status;
        if(p===render){
          call.reply=await out.clone().json();
          if(hold&&!hold.received){hold.received=call;await hold.promise;}
        }
        return out;
      }catch(e){if(e.name!=='AbortError')faults.push(e.message);throw e;}
    };
    w.eval(app.toString('utf8'));
    const doc=w.document,all=(selector,scope=doc)=>[...scope.querySelectorAll(selector)];
    const visible=el=>!el.closest('[hidden],[aria-hidden="true"]');
    const button=(value,scope=doc)=>all('button',scope).find(e=>visible(e)&&!e.disabled&&label(e)===value);
    const menu=()=>doc.getElementById('cloud-service-catalog');
    const output=()=>doc.querySelector(mimeOutput);
    const ready=(test,why)=>until(()=>{if(faults.length)throw Error(faults.join('; '));return test();},why,()=>({
      hash:w.location.hash,calls:calls.slice(-4).map(({method,path,region,status})=>({method,path,region,status})),
      selectors:all('h1,[role="tab"],[role="option"]').slice(-10).map(textOf),faults}));
    const key=(el,value,elementClass)=>{el.focus();Object.getOwnPropertyDescriptor(elementClass.prototype,'value').set.call(el,value);
      el.dispatchEvent(new w.InputEvent('input',{bubbles:true,inputType:'insertText',data:value}));};
    async function openCatalogAndTemplate(region){
      assert.ok(w.location.hash.startsWith('#/home'));
      (await ready(()=>doc.querySelector('button[aria-label="Services"]:enabled'),'Services trigger')).click();
      (await ready(()=>menu()&&all('[role="menuitem"]',menu()).find(e=>label(e)==='Service catalog'),'Service catalog menu')).click();
      const picker=await ready(()=>all('button').find(e=>visible(e)&&textOf(e).includes('Account Management')),'Catalog service selector');
      picker.dispatchEvent(new w.MouseEvent('mousedown',{bubbles:true,cancelable:true,button:0}));
      key(await ready(()=>doc.querySelector('input[role="combobox"]'),'service filter'),product,w.HTMLInputElement);
      const choice=await ready(()=>all('[role="option"]').find(e=>textOf(e).startsWith(product)),'SES catalog descriptor option');
      choice.dispatchEvent(new w.MouseEvent('mouseup',{bubbles:true,button:0}));
      (await ready(()=>all('[role="tab"]').find(e=>textOf(e)==='Email templates'),'Email templates tab')).click();
      const line=await ready(()=>all('a').find(e=>visible(e)&&textOf(e)===name),'native stored template link');
      assert.ok(calls.some(c=>c.path===templates&&c.region===region&&c.status===200));
      assert.equal(output(),null,'list must not show a preview');
      line.click();
      await ready(()=>button('Preview template'),'preview mounted on selected native template detail');
      assert.ok(calls.some(c=>c.path===template&&c.region===region&&c.status===200));
    }
    const draft=(value)=>key(doc.getElementById('ses-preview-values'),value,w.HTMLTextAreaElement);
    const previews=()=>calls.filter(c=>c.path===render);
    await openCatalogAndTemplate(east);
    assert.deepEqual(previews(),[]);
    const values='{"name":"Aki"}';
    draft(values); button('Preview template').click();
    const first=await ready(output,'actual native East MIME preview');
    assert.equal(previews().length,1);const success=previews()[0];
    assert.deepEqual(JSON.parse(success.body),{TemplateData:values});
    assert.equal(success.region,east);assert.equal(success.status,200);assert.equal(first.textContent,success.reply.RenderedTemplate);
    assert.ok(first.textContent.includes(Buffer.from('East: Welcome Aki').toString('base64')));
    assert.ok(first.textContent.includes(Buffer.from('<em>East: Welcome Aki</em>').toString('base64')));
    assert.equal(first.childElementCount,0,'HTML is not mounted');
    draft('{}');await ready(()=>!output(),'draft change retires the prior preview');button('Preview template').click();
    await ready(()=>all('[role="group"]').some(e=>textOf(e).includes('Check that every simple template tag')),'native missing value shown as refusal');
    assert.equal(previews().length,2);assert.equal(previews()[1].status,400);assert.equal(output(),null);
    hold=deferred();draft(values);button('Preview template').click();
    await ready(()=>hold.received,'actual East native response held for ordinary navigation');
    w.location.hash='#/home?region='+west;
    await ready(()=>!doc.getElementById('ses-preview-values')&&hold.received.signal.aborted,'navigation retires the East preview');
    hold.release();await openCatalogAndTemplate(west);assert.equal(output(),null);
    draft(values);button('Preview template').click();
    const last=await ready(output,'actual same-name different Region MIME preview');
    assert.deepEqual(previews().map(c=>[c.region,c.status]),[[east,200],[east,400],[east,200],[west,200]]);
    assert.equal(last.textContent,previews().at(-1).reply.RenderedTemplate);
    assert.ok(last.textContent.includes(Buffer.from('West: Welcome Aki').toString('base64')));
    assert.ok(!last.textContent.includes(Buffer.from('East: Welcome Aki').toString('base64')));
    for(const {region,body} of fixtures)assert.deepEqual(await native(region,'GET',template),body);
    assert.deepEqual(faults,[]);
    receipt={revision,binarySha,appSha,simulation:'JSDOM + authenticated standalone SQLite',nativeTemplateReads:true,rawMIME:true,
      renders:previews().map(c=>[c.region,c.status]),retiredNativeResponse:true,storedTemplatesUnchanged:true,uiSends:0};
  }catch(e){failure=e;}
  finally{
    hold?.release();w?.close();const cleanup=[];
    for(const {region,body} of fixtures.reverse())try{
      assert.deepEqual(await native(region,'GET',template),body);
      await native(region,'DELETE',template);await native(region,'GET',template,null,404);
    }catch(e){cleanup.push(e);}
    if(child?.pid&&child.exitCode===null&&child.signalCode===null){
      child.kill('SIGTERM');const timer=setTimeout(()=>child.kill('SIGKILL'),3500);try{await exit;}finally{clearTimeout(timer);}
    }
    await rm(state,{recursive:true,force:true});
    if(cleanup.length)throw new AggregateError([...(failure?[failure]:[]),...cleanup],'scoped SES verification/cleanup failed');
  }
  if(failure)throw failure;
  console.log(JSON.stringify({...receipt,fixtureCleanup:'verified native 404 in both Regions'}));
}
run().catch(e=>{console.error(e);process.exitCode=1;});
