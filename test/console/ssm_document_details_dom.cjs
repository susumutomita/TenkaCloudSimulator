// Mounted Documents console; current JSX and a signed native SQLite fixture.
// SSM_NATIVE_BINARY, SSM_NATIVE_BINARY_SHA256, SSM_NATIVE_REVISION, JSDOM_MODULE.
const assert = require('node:assert/strict');
const {spawn} = require('node:child_process');
const {createHash,randomBytes} = require('node:crypto');
const {createReadStream} = require('node:fs');
const {mkdtemp,rm,writeFile} = require('node:fs/promises');
const {createRequire} = require('node:module');
const {join,resolve} = require('node:path');
const {tmpdir} = require('node:os');
const {test} = require('node:test');
const {setTimeout:sleep} = require('node:timers/promises');
const {JSDOM,VirtualConsole} = require(process.env.JSDOM_MODULE || 'jsdom');
const consoleRoot=resolve(__dirname,'../../tools/console');
const {build}=createRequire(join(consoleRoot,'package.json'))('esbuild');
const east='us-east-1',west='us-west-2',owner='simulator-admin',reader='ssm-metadata-fixture-reader';
const name='description-fixture',policyPath='/_simulator/v1/iam/principals/'+reader+'/policy';
const target='AmazonSSM.DescribeDocument';
const descriptionQuery={Name:name,DocumentVersion:'$DEFAULT'};
const definition=description=>JSON.stringify({schemaVersion:'2.2',description,mainSteps:[
  {action:'aws:runShellScript',name:'fixture',inputs:{runCommand:['echo stored-only-fixture']}},
]});
const digest=content=>createHash('sha256').update(content).digest('hex');
async function until(predicate,message) {
  for (const end=Date.now()+6000;Date.now()<end;) {
    const value=predicate(); if (value) return value;
    await sleep(15);
  }
  assert.fail(message);
}
async function resolvedExecutable() {
  const {SSM_NATIVE_BINARY,SSM_NATIVE_BINARY_SHA256,SSM_NATIVE_REVISION}=process.env;
  assert.ok(SSM_NATIVE_BINARY && /^[a-f0-9]{64}$/.test(SSM_NATIVE_BINARY_SHA256 ?? '') &&
    /^[a-f0-9]{40}$/.test(SSM_NATIVE_REVISION ?? ''),'pin the retained simulator executable');
  const executable=resolve(SSM_NATIVE_BINARY), hash=createHash('sha256');
  let tail='',clean=false,expected=false;
  for await (const chunk of createReadStream(executable)) {
    hash.update(chunk);
    const data=tail+chunk.toString('latin1');
    clean ||= data.includes('build\tvcs.modified=false\n');
    expected ||= data.includes('build\tvcs.revision='+SSM_NATIVE_REVISION+'\n');
    tail=data.slice(-128);
  }
  assert.ok(clean&&expected);
  assert.equal(hash.digest('hex'),SSM_NATIVE_BINARY_SHA256);
  return executable;
}

test('SSM default definition Details reads real saved metadata with independent authorization and scope',{timeout:45000},async t=>{
  const executable=await resolvedExecutable();
  const bundle=await build({absWorkingDir:consoleRoot,bundle:true,platform:'browser',format:'iife',write:false,
    loader:{'.css':'empty'},define:{'process.env.NODE_ENV':'"production"'},stdin:{resolveDir:consoleRoot,contents:`
      import React from 'react'; import {createRoot} from 'react-dom/client';
      import {LocaleProvider,useLocale} from './src/i18n.jsx'; import View from './src/ssm-documents.jsx';
      const root=createRoot(document.getElementById('root'));
      function Target({region,actor,request}) {
        const {setLocale}=useLocale();
        return React.createElement(React.Fragment,{},React.createElement('button',{onClick:()=>setLocale('ja')},'Japanese'),
          React.createElement(View,{key:region+'|'+actor+'|1',region,request}));
      }
      window.mount=(region,actor,request)=>root.render(React.createElement(LocaleProvider,{},React.createElement(Target,{region,actor,request})));
      window.unmount=()=>root.unmount();`},
  });
  const dir=await mkdtemp(join(tmpdir(),'tcs-ssm-details-dom-'));
  const token=randomBytes(32).toString('hex'),tokenPath=join(dir,'fixture-token');
  let child,exit,dom,raw,signed,releaseHold,hasPolicy=false;
  const seeded=new Set();
  async function stop() {
    if (!child) return;
    child.kill();
    if (!await Promise.race([exit.then(()=>true),sleep(2500,false,{ref:false})])) {
      child.kill('SIGKILL'); await exit;
    }
    child=undefined;
  }
  t.after(async()=>{
    releaseHold?.(); dom?.window.unmount?.(); dom?.window.close();
    try {
      if (signed) for(const region of seeded) await call(region,'DeleteDocument',{Name:name});
      if (hasPolicy && raw) {
        const deleted=await raw(policyPath,{method:'DELETE',headers:{'X-Simulator-Token':token}});
        assert.equal(deleted.status,204); await deleted.arrayBuffer();
      }
    } finally {await stop(); await rm(dir,{recursive:true,force:true});}
  });
  await writeFile(tokenPath,token+'\n',{mode:0o600});
  async function start() {
    let output='',problem;
    child=spawn(executable,['--listen','127.0.0.1:0','--state',join(dir,'state.sqlite'),'--token-file',tokenPath],
      {cwd:dir,env:{PATH:'/usr/bin:/bin',HOME:dir,TMPDIR:dir,LANG:'C.UTF-8'},stdio:['ignore','pipe','pipe']});
    exit=new Promise(resolve=>{
      child.once('exit',resolve);
      child.once('error',error=>{problem=error;resolve();});
    });
    for (const file of [child.stdout,child.stderr]) file.on('data',x=>{output=(output+x).slice(-8192);});
    const origin=await until(()=>{
      if (problem) throw problem;
      assert.equal(child.exitCode,null);
      return /Console (http:\/\/127\.0\.0\.1:[1-9][0-9]*)\//.exec(output)?.[1];
    },'native simulator did not bind numeric loopback');
    raw=(path,options={})=>{
      assert.ok(['/','/_simulator/login',policyPath].includes(path));
      const url=new URL(path,origin); assert.equal(url.href,origin+path);
      const headers=new Headers(options.headers); headers.set('Origin',origin);
      return fetch(url,{...options,headers,redirect:options.redirect ?? 'error',signal:AbortSignal.timeout(6000)});
    };
    const login=await raw('/_simulator/login',{method:'POST',redirect:'manual',body:new URLSearchParams({token})});
    assert.equal(login.status,303);
    const [cookie]=login.headers.getSetCookie(); assert.match(cookie,/; HttpOnly(?:;|$)/i);
    await login.arrayBuffer();
    signed=(path,options,actor)=>{
      const headers=new Headers(options.headers);
      headers.set('Cookie',cookie.split(';',1)[0]); headers.set('X-Simulator-Principal',actor);
      return raw(path,{...options,headers});
    };
    return origin;
  }
  const nativeOptions=(region,operation,body)=>({method:'POST',headers:{
    'Content-Type':'application/x-amz-json-1.1','X-Simulator-Region':region,'X-Amz-Target':'AmazonSSM.'+operation,
  },body:JSON.stringify(body)});
  async function call(region,operation,body,actor=owner,status=200) {
    const response=await signed('/',nativeOptions(region,operation,body),actor);
    const wire=await response.text();
    assert.equal(response.status,status,operation + ' ' + (response.ok?'':wire));
    return {decision:response.headers.get('X-Simulator-IAM-Decision'),value:wire?JSON.parse(wire):{}};
  }
  const upload=(region,body)=>call(region,'CreateDocument',{Name:name,Content:body,DocumentFormat:'JSON',DocumentType:'Command'});
  const update=(region,current,body)=>call(region,'UpdateDocument',{Name:name,DocumentVersion:current,
    Content:body,DocumentFormat:'JSON'});
  const read=(region,actor=owner,status=200)=>call(region,'DescribeDocument',descriptionQuery,actor,status);
  const docARN='arn:aws:ssm:'+east+':000000000000:document/'+name;
  const eastDefault=definition('first native saved version'),westDefault=definition('different regional saved version');
  await start();
  await upload(east,eastDefault); seeded.add(east);
  await update(east,'1',definition('second native saved version'));
  await upload(west,westDefault); seeded.add(west);
  await stop(); signed=null; raw=null;
  const origin=await start();
  const eastSaved=(await read(east)).value.Document,westSaved=(await read(west)).value.Document;
  assert.deepEqual([eastSaved.DocumentVersion,eastSaved.DefaultVersion,eastSaved.LatestVersion,eastSaved.Hash],
    ['1','1','2',digest(eastDefault)]);
  assert.deepEqual([westSaved.DocumentVersion,westSaved.LatestVersion,westSaved.Hash],['1','1',digest(westDefault)]);
  assert.equal(eastSaved.Content,undefined);
  const unauth=await raw('/',nativeOptions(east,'DescribeDocument',descriptionQuery));
  assert.equal(unauth.status,401); await unauth.arrayBuffer();

  // This policy belongs only to the disposable named exercise identity. It
  // can browse and read an individual definition, but not describe metadata.
  const granted=await raw(policyPath,{method:'PUT',headers:{'X-Simulator-Token':token,
    'Content-Type':'application/json','If-None-Match':'*'},body:JSON.stringify({Version:'2012-10-17',Statement:[
      {Effect:'Allow',Action:'ssm:ListDocuments',Resource:'*'},
      {Effect:'Allow',Action:['ssm:ListDocumentVersions','ssm:GetDocument'],Resource:docARN},
    ]})});
  assert.equal(granted.status,200); hasPolicy=true; await granted.arrayBuffer();
  const permittedContent=await call(east,'GetDocument',{Name:name,DocumentVersion:'1',DocumentFormat:'JSON'},reader);
  assert.equal(permittedContent.decision,'allowed');
  assert.equal(permittedContent.value.Content,eastDefault);
  assert.equal(permittedContent.value.CreatedDate,eastSaved.CreatedDate);
  const deniedNative=await read(east,reader,403);
  assert.notEqual(deniedNative.decision,'allowed');
  assert.equal(deniedNative.value.__type,'AccessDeniedException');
  assert.equal(deniedNative.value.Document,undefined);

  const faults=[],requests=[];
  dom=new JSDOM('<div id="root"></div>',{url:origin+'/_simulator/console/#/ssm-documents',runScripts:'outside-only',
    pretendToBeVisual:true,virtualConsole:new VirtualConsole().on('jsdomError',e=>faults.push(e.message))
      .on('error',()=>faults.push('React console error'))});
  const w=dom.window,d=w.document;
  Object.assign(w,{TextEncoder,TextDecoder,matchMedia:query=>({matches:false,media:query,
    addEventListener(){},removeEventListener(){},addListener(){},removeListener(){}}),
    ResizeObserver:class {observe(){} unobserve(){} disconnect(){}},scrollTo(){}});
  w.HTMLElement.prototype.scrollIntoView=()=>{};
  w.eval(bundle.outputFiles[0].text);
  let holdFor,heldReply,heldSignal,heldRequest;
  const hold=(region,actor)=>{
    assert.ok(!releaseHold&&!holdFor);
    heldReply=undefined; heldSignal=undefined;
    holdFor={region,actor};
    heldRequest=new Promise(resolve=>{releaseHold=resolve;});
  };
  const release=()=>{releaseHold();releaseHold=undefined;};
  function uiRequest(region,actor) {
    return async (path,options)=>{
      assert.equal(path,'/'); assert.equal(options.method,'POST'); assert.equal(options.redirect,'error');
      const headers=new Headers(options.headers),op=headers.get('X-Amz-Target'),body=JSON.parse(options.body);
      assert.ok(['AmazonSSM.ListDocuments',target].includes(op),'default metadata must not read content or invoke any write');
      assert.equal(headers.get('X-Simulator-Region'),region);
      assert.equal(headers.has('X-Simulator-Principal'),false);
      assert.equal(headers.has('X-Simulator-Token'),false);
      // Capture current request ownership before awaiting actual native transport.
      const shouldHold=op===target&&holdFor?.region===region&&holdFor.actor===actor;
      if (shouldHold) holdFor=undefined;
      const reply=await signed(path,options,actor);
      requests.push({op,body,region,actor,status:reply.status,decision:reply.headers.get('X-Simulator-IAM-Decision')});
      if (!reply.ok) {
        const error=await reply.json();
        throw Error(error.__type+': '+error.message);
      }
      if (shouldHold) {
        heldReply=reply;heldSignal=options.signal;
        // Allow a real old native response to settle late despite DOM abort.
        await heldRequest;
      }
      return reply;
    };
  }
  const mount=(region,actor)=>w.mount(region,actor,uiRequest(region,actor));
  const lookup=(selector,text)=>[...d.querySelectorAll(selector)].find(x=>x.textContent.trim()===text);
  const click=async(selector,text)=>{
    const x=await until(()=>lookup(selector,text),'missing '+text);
    x.click();
  };
  const tab=async text=>{
    await click('[role=tab]',text);
    await until(()=>lookup('[role=tab]',text)?.getAttribute('aria-selected')==='true','tab not selected: '+text);
  };
  const details=()=>requests.filter(x=>x.op===target);
  const hash=()=>d.querySelector('.ssm-metadata-hash')?.textContent;
  const field=label=>lookup('dt',label)?.nextElementSibling?.textContent;
  const visible=()=>d.querySelector('[role=tabpanel]:not([hidden])');
  const selectDoc=async(region,actor)=>{
    await until(()=>requests.some(call=>call.region===region&&call.actor===actor&&call.op==='AmazonSSM.ListDocuments'&&call.status===200),
      'the selected scoped list has not loaded');
    await click('button',name);
    await until(()=>lookup('[role=tab]','Content')?.getAttribute('aria-selected')==='true','existing Content not selected');
  };
  mount(east,owner);
  await selectDoc(east,owner);
  assert.equal(details().length,0);
  assert.equal(hash(),undefined);
  assert.ok(lookup('button','Compare versions'));
  await tab('Details');
  await until(()=>hash()===eastSaved.Hash,'native default SHA did not appear');
  assert.equal(field('Default version'),'1');
  assert.equal(field('Latest version'),'2');
  assert.equal(d.querySelector('time')?.getAttribute('datetime'),new Date(eastSaved.CreatedDate*1000).toISOString());
  assert.equal(d.body.textContent.includes('first native saved version'),false);
  assert.match(d.body.textContent,/Active means the definition is saved/);
  assert.deepEqual(details().map(x=>[x.region,x.actor,x.body,x.status]),[[east,owner,descriptionQuery,200]]);

  // Leave and enter the same Details scope while the previous valid request
  // is held. Its obsolete latest pointer must not return to the page.
  await tab('Content');
  assert.equal(hash(),undefined);
  hold(east,owner); await tab('Details');
  await until(()=>heldReply,'old same-document describe did not reach native');
  assert.equal(hash(),undefined,'the previous Details read must not be displayed while loading');
  await tab('Content');
  await until(()=>heldSignal?.aborted,'leaving Details did not retire its request');
  await update(east,'2',definition('third native saved version'));
  await tab('Details');
  await until(()=>hash()===eastSaved.Hash&&field('Latest version')==='3','reopened Details kept stale latest version');
  release();
  await until(()=>heldReply?.bodyUsed,'the late response was not consumed');
  assert.equal(field('Latest version'),'3');

  await tab('Content');
  hold(east,owner); await tab('Details');
  await until(()=>heldReply,'old identity describe did not reach native SSM route');
  mount(east,reader);
  await selectDoc(east,reader);
  await until(()=>heldSignal?.aborted,'changing identity did not retire old request');
  release();
  await until(()=>heldReply?.bodyUsed,'old identity response was not delivered');
  assert.equal(hash(),undefined);
  const before=details().length;
  await tab('Details');
  await until(()=>d.body.textContent.includes('AccessDeniedException'),'native metadata denial is missing');
  assert.equal(hash(),undefined);
  assert.deepEqual(details().slice(before).map(x=>[x.actor,x.body,x.status]),[[reader,descriptionQuery,403]]);
  await tab('Content');
  assert.equal(lookup('button','Compare versions')?.disabled,false);
  assert.equal(visible().textContent.includes('AccessDeniedException'),false);

  mount(west,owner);
  await selectDoc(west,owner);
  await tab('Details');
  await until(()=>hash()===westSaved.Hash,'same-name document in another Region did not show its own metadata');
  assert.equal(field('Latest version'),'1');
  await click('button','Japanese');
  await until(()=>lookup('[role=tab]','詳細'),'missing Japanese Details tab');
  assert.equal(field('最新バージョン'),'1');
  assert.equal(hash(),westSaved.Hash);

  const unchangedWest=(await read(west)).value.Document;
  assert.deepEqual(unchangedWest,westSaved);
  await tab('コンテンツ');
  await call(west,'DeleteDocument',{Name:name}); seeded.delete(west);
  await tab('詳細');
  await until(()=>d.body.textContent.includes('InvalidDocument'),'missing current definition did not report native error');
  assert.equal(hash(),undefined);
  const eastAfter=(await read(east)).value.Document;
  assert.equal(eastAfter.LatestVersion,'3'); assert.equal(eastAfter.Hash,eastSaved.Hash);
  assert.deepEqual(details().map(x=>x.status),[200,200,200,200,403,200,400]);
  assert.deepEqual(faults,[]);
});
