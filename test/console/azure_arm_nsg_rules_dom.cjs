// Mounted ARM view against a clean native simulator on numeric loopback.
// ARM_NATIVE_BINARY, ARM_NATIVE_BINARY_SHA256, ARM_NATIVE_REVISION, JSDOM_MODULE.
const assert = require('node:assert/strict');
const {spawn} = require('node:child_process');
const {createHash,randomBytes} = require('node:crypto');
const {createReadStream} = require('node:fs');
const {mkdtemp,rm,writeFile} = require('node:fs/promises');
const {createRequire} = require('node:module');
const {tmpdir} = require('node:os');
const {join,resolve} = require('node:path');
const {test} = require('node:test');
const {setTimeout:sleep} = require('node:timers/promises');
const {JSDOM,VirtualConsole} = require(process.env.JSDOM_MODULE || 'jsdom');
const consoleRoot = resolve(__dirname,'../../tools/console');
const {build} = createRequire(join(consoleRoot,'package.json'))('esbuild');
const endpoint = '/_simulator/providers/azure-arm', descriptorPath = '/_simulator/v1/catalog/azure';
const subscription = '00000000-0000-4000-8000-000000000001';
const groupID = name => '/subscriptions/' + subscription + '/resourceGroups/' + name;
const nsgID = (group,name='SharedNsg') => groupID(group) + '/providers/Microsoft.Network/networkSecurityGroups/' + name;
const groupPath = group => endpoint + groupID(group) + '?api-version=2025-04-01';
const networkPath = id => endpoint + id + '?api-version=2026-03-01';
const admin = 'simulator-admin', other = 'reader';
const primary = 'App-One', peer = 'App-Two';
const firstPath = networkPath(nsgID(primary)), peerPath = networkPath(nsgID(peer));
const views = ['Inbound security rules','Outbound security rules'];
const getMarker = 'Microsoft.Network/NetworkSecurityGroups_Get';
const rule = (name,direction,priority,properties={}) => ({
  name,properties:{direction,priority,protocol:'tcp',access:'allow',...properties},
});
const original = [
  rule('Later','inbound',350,{sourceAddressPrefixes:['10.10.0.0/24','10.20.0.0/24'],
    sourcePortRanges:['1024-2048','3000'],destinationAddressPrefix:'*',destinationPortRanges:['80','443','8443-8450']}),
  rule('Egress','outbound',100,{protocol:'*',access:'deny',destinationAddressPrefix:'Internet',destinationPortRange:'443'}),
  rule('Preferred','inbound',100,{sourceAddressPrefix:'VirtualNetwork',sourcePortRange:'*',
    destinationAddressPrefix:'10.30.0.0/24',destinationPortRange:'443'}),
  rule('Optional','inbound',400,{protocol:'icmp'}),
];

async function until(predicate,message) {
  for (const deadline = Date.now()+6500; Date.now()<deadline;) {
    const result=predicate();
    if (result) return result;
    await sleep(15);
  }
  assert.fail(message);
}

async function binary() {
  const {ARM_NATIVE_BINARY,ARM_NATIVE_BINARY_SHA256,ARM_NATIVE_REVISION} = process.env;
  assert.ok(ARM_NATIVE_BINARY && /^[a-f0-9]{64}$/.test(ARM_NATIVE_BINARY_SHA256 ?? '') &&
    /^[a-f0-9]{40}$/.test(ARM_NATIVE_REVISION ?? ''),'expected exact native binary identity');
  const executable = resolve(ARM_NATIVE_BINARY), hash = createHash('sha256');
  let tail='', clean=false, expected=false;
  for await (const chunk of createReadStream(executable)) {
    hash.update(chunk);
    const bytes=tail+chunk.toString('latin1');
    clean ||= bytes.includes('build\tvcs.modified=false\n');
    expected ||= bytes.includes('build\tvcs.revision='+ARM_NATIVE_REVISION+'\n');
    tail=bytes.slice(-128);
  }
  assert.ok(clean && expected);
  assert.equal(hash.digest('hex'),ARM_NATIVE_BINARY_SHA256);
  return executable;
}

test('native ARM NSG saved rules are scoped, read-only, truthful and refreshed on selection',{timeout:45000},async t=>{
  const executable=await binary();
  const bundle=await build({absWorkingDir:consoleRoot,bundle:true,platform:'browser',format:'iife',write:false,
    loader:{'.css':'empty'},define:{'process.env.NODE_ENV':'"production"'},stdin:{resolveDir:consoleRoot,contents:`
      import React from 'react'; import {createRoot} from 'react-dom/client';
      import {LocaleProvider} from './src/i18n.jsx'; import AzureARMView from './src/azure-arm.jsx';
      const root=createRoot(document.getElementById('root'));
      window.mount=(identity,request,catalog)=>root.render(React.createElement(LocaleProvider,{},
        React.createElement(AzureARMView,{key:'azure-arm:'+identity,request,catalog})));
      window.unmount=()=>root.unmount();`},
  });
  const dir=await mkdtemp(join(tmpdir(),'tcs-azure-nsg-dom-'));
  const token=randomBytes(32).toString('hex'), tokenFile=join(dir,'fixture-token');
  let child,exit,dom,api,releaseHold;
  const stop=async()=>{
    if (!child) return;
    child.kill();
    if (!await Promise.race([exit.then(()=>true),sleep(2500,false,{ref:false})])) {
      child.kill('SIGKILL'); await exit;
    }
    child=undefined;
  };
  t.after(async()=>{
    releaseHold?.();
    dom?.window.unmount?.(); dom?.window.close();
    try {
      if (api) {
        for (const name of [primary,peer]) {
          const reply=await api(groupPath(name),{method:'DELETE'});
          assert.ok([200,202,204,404].includes(reply.status),'explicit fixture cleanup '+reply.status);
          await reply.arrayBuffer();
        }
      }
    } finally {await stop(); await rm(dir,{recursive:true,force:true});}
  });
  await writeFile(tokenFile,token+'\n',{mode:0o600});
  const start=async()=>{
    let output='',problem;
    child=spawn(executable,['--listen','127.0.0.1:0','--state',join(dir,'state.sqlite'),'--token-file',tokenFile],
      {cwd:dir,env:{PATH:'/usr/bin:/bin',HOME:dir,TMPDIR:dir,LANG:'C.UTF-8'},stdio:['ignore','pipe','pipe']});
    exit=new Promise(resolve=>{
      child.once('exit',resolve);
      child.once('error',error=>{problem=error;resolve();});
    });
    for (const file of [child.stdout,child.stderr]) file.on('data',chunk=>{output=(output+chunk).slice(-8192);});
    const origin=await until(()=>{
      if (problem) throw problem;
      assert.equal(child.exitCode,null);
      return /Console (http:\/\/127\.0\.0\.1:[1-9][0-9]*)\//.exec(output)?.[1];
    },'native numeric-loopback console did not start');
    const req=(path,options={})=>{
      const url=new URL(path,origin);
      assert.equal(url.href,origin+path);
      assert.ok([descriptorPath,'/_simulator/login','/_simulator/v1/capabilities'].includes(path) ||
        path.startsWith(endpoint+'/subscriptions/'+subscription+'/'),'only known local ARM fixture paths');
      const headers=new Headers(options.headers);
      headers.set('Origin',origin);
      return fetch(url,{...options,headers,redirect:options.redirect ?? 'error',signal:AbortSignal.timeout(6000)});
    };
    const signed=await req('/_simulator/login',{method:'POST',redirect:'manual',body:new URLSearchParams({token})});
    assert.equal(signed.status,303);
    const [cookie]=signed.headers.getSetCookie();
    assert.match(cookie,/; HttpOnly(?:;|$)/i);
    await signed.arrayBuffer();
    api=(path,options={},actor=admin)=>{
      const headers=new Headers(options.headers);
      headers.set('Cookie',cookie.split(';',1)[0]);
      headers.set('X-Simulator-Principal',actor);
      return req(path,{...options,headers});
    };
    return {req,origin};
  };
  const native=async(path,status,operation,options={},actor=admin)=>{
    const reply=await api(path,options,actor), body=await reply.text();
    assert.equal(reply.status,status,operation + ': ' + (reply.ok ? '' : body));
    assert.equal(reply.headers.get('X-Simulator-Azure-Operation'),operation);
    return body ? JSON.parse(body) : null;
  };
  const put=(path,body,operation,status=201)=>native(path,status,operation,
    {method:'PUT',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)});
  const save=(path,rules,status)=>put(path,{location:'eastus',properties:rules === undefined ? {} : {securityRules:rules}},
    'Microsoft.Network/NetworkSecurityGroups_CreateOrUpdate',status);
  await start();
  for (const name of [primary,peer]) await put(groupPath(name),{location:'eastus'},'Microsoft.Resources/ResourceGroups_CreateOrUpdate');
  await save(firstPath,original); await save(peerPath,[rule('PeerOnly','outbound',200)]);
  const emptyPath=networkPath(nsgID(primary,'NoRules'));
  await save(emptyPath);
  await stop(); api=undefined;
  const service=await start(); // UI sees SQLite state across complete process restart.
  const saved=await native(firstPath,200,getMarker), savedPeer=await native(peerPath,200,getMarker);
  assert.equal(saved.id,nsgID(primary));
  assert.equal(saved.type,'Microsoft.Network/networkSecurityGroups');
  assert.deepEqual(saved.properties.securityRules.map(x=>x.name),original.map(x=>x.name));
  assert.equal(saved.properties.defaultSecurityRules,undefined);
  const denied=await native(firstPath,403,getMarker,{},other);
  assert.equal(denied.error.code,'AuthorizationFailed');
  assert.equal(denied.properties,undefined);
  const anonymous=await service.req(firstPath);
  assert.equal(anonymous.status,401);
  assert.equal((await anonymous.json()).error.code,'AuthenticationFailed');
  const capabilities=await api('/_simulator/v1/capabilities');
  assert.equal(capabilities.status,200);
  const catalog=(await capabilities.json()).azureCatalog;
  assert.equal(catalog.descriptors,descriptorPath);
  assert.equal(catalog.subscription,subscription);

  const consoleFaults=[], browser=[];
  dom=new JSDOM('<div id="root"></div>',{url:service.origin+'/_simulator/console/',runScripts:'outside-only',
    pretendToBeVisual:true,virtualConsole:new VirtualConsole().on('jsdomError',err=>consoleFaults.push(err.message))
      .on('error',()=>consoleFaults.push('React console error'))});
  const w=dom.window,d=w.document;
  Object.assign(w,{TextEncoder,TextDecoder,matchMedia:query=>({matches:false,media:query,
    addEventListener(){},removeEventListener(){},addListener(){},removeListener(){}})});
  if (!w.HTMLDialogElement.prototype.showModal) w.HTMLDialogElement.prototype.showModal=function(){this.open=true;};
  if (!w.HTMLDialogElement.prototype.close) w.HTMLDialogElement.prototype.close=function(){this.open=false;};
  w.eval(bundle.outputFiles[0].text);
  const button=(text,within=d)=>[...within.querySelectorAll('button')].find(x=>x.textContent.trim()===text);
  const enabled=(text,within=d)=>{const b=button(text,within);return b&&!b.disabled&&b;};
  const scope=d=>[...d.querySelectorAll('.azure-arm-scope label')].find(x=>x.textContent==='Resource group')?.control;
  const select=(node,choice)=>{
    assert.ok(node&&!node.disabled);
    node.value=choice; node.dispatchEvent(new w.Event('change',{bubbles:true}));
  };
  const pane=()=>d.querySelector('dialog[open]');
  const table=label=>[...(pane()?.querySelectorAll('table') ?? [])].find(x=>
    d.getElementById(x.getAttribute('aria-labelledby'))?.textContent===label);
  const rows=label=>[...table(label).tBodies[0].rows].map(row=>[...row.cells].map(c=>c.textContent));
  const visibleRaw=()=>pane()?.querySelector('pre');
  const has=text=>pane()?.textContent.includes(text);
  const awaitRaw=()=>until(()=>visibleRaw()&&pane()?.querySelector('[aria-busy=false]')&&visibleRaw(),'authenticated detail did not appear');
  const overviewCalls=()=>browser.filter(r=>r.operation===getMarker);
  const open=async label=>(await until(()=>enabled(label),'missing enabled '+label)).click();
  const close=async()=>{
    (await until(()=>pane()&&enabled('Close',pane()),'detail did not settle')).click();
    await until(()=>!pane(),'detail pane did not close');
  };
  const network=async()=>{
    await until(()=>[...d.querySelectorAll('a.azure-row-link')].some(x=>x.textContent===primary),
      'the new owner Resource groups view did not settle');
    (await until(()=>enabled('Network security groups'),'missing real ARM NSG menu')).click();
    await until(()=>scope(d)&&!scope(d).disabled,'NSG list did not settle');
  };
  const inGroup=async group=>{
    select(scope(d),group);
    await until(()=>scope(d)?.value===group&&!scope(d).disabled,'group list did not settle: '+group);
  };
  let holdMatch,heldResponse,responseInstead;
  const hold=path=>{
    assert.ok(!releaseHold);
    holdMatch=path; heldResponse=undefined;
    return new Promise(resolve=>{releaseHold=resolve;});
  };
  let pending;
  const mount=identity=>w.mount(identity,async(path,options={})=>{
    const method=options.method ?? 'GET';
    assert.equal(method,'GET','opening a saved rule view never writes');
    assert.equal(new Headers(options.headers).has('X-Simulator-Principal'),false);
    assert.equal(new Headers(options.headers).has('X-Simulator-Token'),false);
    const reply=await api(path,options,identity);
    browser.push({path,method,operation:reply.headers.get('X-Simulator-Azure-Operation'),status:reply.status,identity});
    if (!reply.ok) {
      const failure=await reply.json();
      throw new Error(reply.status+': '+failure.error.message);
    }
    if (holdMatch===path) {
      heldResponse=reply;
      await pending;
      holdMatch=undefined;
    }
    if (responseInstead?.path===path) {
      await reply.arrayBuffer();
      return new Response(JSON.stringify(responseInstead.document),{status:200});
    }
    return reply;
  },catalog);
  const release=()=>{releaseHold(); releaseHold=undefined;};

  mount(admin);
  await network();
  await inGroup(primary);
  let before=overviewCalls().length;
  await open('SharedNsg');
  assert.deepEqual(JSON.parse((await awaitRaw()).textContent),saved);
  assert.ok(table(views[0])&&table(views[1]),'saved native data is present, but dedicated inbound/outbound tables are missing');
  assert.equal(pane().classList.contains('azure-arm-nsg-pane'),true);
  assert.deepEqual([...table(views[0]).tHead.rows[0].cells].map(c=>c.textContent),
    ['Priority','Name','Protocol','Source','Source port ranges','Destination','Destination port ranges','Action']);
  assert.deepEqual(rows(views[0]),[
    ['100','Preferred','TCP','VirtualNetwork','*','10.30.0.0/24','443','Allow'],
    ['350','Later','TCP','10.10.0.0/24, 10.20.0.0/24','1024-2048, 3000','*','80, 443, 8443-8450','Allow'],
    ['400','Optional','ICMP','—','—','—','—','Allow'],
  ]);
  assert.deepEqual(rows(views[1]),[['100','Egress','*','—','—','Internet','443','Deny']]);
  assert.equal(table(views[0]).parentElement.tabIndex,0);
  assert.match(pane().textContent,/Saved custom rules only/);
  const lang=pane().querySelector('header select');
  select(lang,'ja');
  const jaOut=await until(()=>table('送信セキュリティ規則'),'localized rule labels did not appear');
  assert.equal(jaOut.tBodies[0].rows[0].cells[7].textContent,'拒否');
  assert.equal(jaOut.tBodies[0].rows[0].cells[1].textContent,'Egress');
  select(lang,'en');
  assert.deepEqual(overviewCalls().slice(before).map(r=>[r.path,r.status]),[[firstPath,200]]);
  await close();

  await save(firstPath,[rule('SavedLater','inbound',450)],200);
  const afterSave=await native(firstPath,200,getMarker);
  before=overviewCalls().length;
  await open('SharedNsg'); await awaitRaw();
  assert.deepEqual(rows(views[0]).map(r=>r[1]),['SavedLater']);
  assert.equal(table(views[1]),undefined);
  assert.match(pane().textContent,/No saved custom rules in this direction/);
  assert.deepEqual(overviewCalls().slice(before).map(r=>[r.path,r.status]),[[firstPath,200]]);
  await close();

  await open('NoRules'); await awaitRaw();
  assert.equal(pane().querySelectorAll('table').length,0);
  assert.equal([...pane().querySelectorAll('h3')].filter(x=>views.includes(x.textContent)).length,2);
  assert.equal((pane().textContent.match(/No saved custom rules in this direction/g) ?? []).length,2);
  assert.equal(pane().querySelector('[role=alert]'),null);
  await close();

  // A response that belongs to a different native resource is not the current detail.
  responseInstead={path:firstPath,document:savedPeer};
  await open('SharedNsg');
  await until(()=>has('did not match the selected network security group'),'a mismatched primary read was shown');
  assert.equal(visibleRaw(),null);
  assert.equal(has('PeerOnly'),false);
  assert.equal(table(views[1]),undefined);
  responseInstead=undefined;
  await close();

  responseInstead={path:firstPath,document:{...afterSave,properties:{...afterSave.properties,securityRules:[null]}}};
  await open('SharedNsg');
  await awaitRaw();
  assert.equal(has('The saved security rules could not be read'),true);
  assert.equal(table(views[0]),undefined);
  assert.equal(has('No saved custom rules'),false);
  responseInstead=undefined;
  await close();

  // Group changes leave the previous rows in the DOM while the real list is pending.
  pending=hold(networkPath(nsgID(peer).replace(/\/SharedNsg$/, '')));
  before=overviewCalls().length;
  select(scope(d),peer);
  await until(()=>heldResponse,'peer group list did not reach native ARM');
  const old=d.querySelector('tr:has(.azure-row-link)');
  assert.match(old.textContent,/App-One/);
  const staleRow=old.querySelector('.azure-row-link');
  assert.equal(staleRow.disabled,true);
  staleRow.click();
  assert.equal(pane(),null);
  assert.equal(overviewCalls().length,before);
  release();
  await until(()=>scope(d).value===peer&&enabled('SharedNsg')&&
    d.querySelector('tr:has(.azure-row-link)').textContent.includes(peer),'peer scope did not publish');
  await open('SharedNsg'); await awaitRaw();
  assert.deepEqual(rows(views[1]).map(r=>r[1]),['PeerOnly']);
  assert.equal(has('SavedLater'),false);
  assert.deepEqual(overviewCalls().slice(before).map(r=>[r.path,r.status]),[[peerPath,200]]);
  await close();

  // Release a successful old owner response only after the shell's keyed
  // identity replacement has already received a real non-owner rejection.
  pending=hold(peerPath);
  await open('SharedNsg');
  await until(()=>heldResponse,'old owner Get did not reach native ARM');
  mount(other);
  await until(()=>[...d.querySelectorAll('[role=alert]')].some(x=>x.textContent.includes('403:')),'reader was not refused');
  release();
  await until(()=>heldResponse?.bodyUsed,'old owner Get was not read after release');
  await until(()=>d.querySelector('.azure-work-pane table[aria-busy=false]'),'reader load did not settle');
  assert.equal(pane(),null);
  assert.equal(d.querySelector('pre'),null);
  assert.equal(d.body.textContent.includes('PeerOnly'),false);
  assert.equal(overviewCalls().at(-1).identity,admin);
  assert.ok(browser.some(r=>r.identity===other&&r.status===403));

  mount(admin);
  await network(); await inGroup(primary);
  const removed=await api(firstPath,{method:'DELETE'});
  assert.ok([200,202,204].includes(removed.status));
  await removed.arrayBuffer();
  before=overviewCalls().length;
  await open('SharedNsg');
  await until(()=>has('404:'),'missing target was not reported');
  assert.equal(visibleRaw(),null);
  assert.equal(pane().querySelectorAll('table').length,0);
  assert.equal(has('No saved custom rules'),false);
  assert.deepEqual(overviewCalls().slice(before).map(r=>[r.path,r.status]),[[firstPath,404]]);
  await close();
  const raw404=await native(firstPath,404,getMarker);
  assert.equal(raw404.error.code,'ResourceNotFound');
  assert.deepEqual(await native(peerPath,200,getMarker),savedPeer);
  assert.deepEqual(afterSave.properties.securityRules.map(r=>r.name),['SavedLater']);

  const groupsMenu=await until(()=>enabled('Resource groups'),'missing other type menu');
  groupsMenu.click();
  const groupLink=await until(()=>[...d.querySelectorAll('.azure-row-link')].find(x=>x.textContent===primary&&x.tagName==='A'),
    'generic ARM resource did not render');
  groupLink.click();
  assert.equal(JSON.parse((await awaitRaw()).textContent).id,groupID(primary));
  assert.equal(pane().querySelectorAll('table').length,0);
  assert.equal(pane().classList.contains('azure-arm-nsg-pane'),false);
  assert.deepEqual(consoleFaults,[]);
  assert.deepEqual(browser.filter(x=>x.method!=='GET'),[]);
});
