// Deterministic Cloudscape interaction test using only the SSM read contracts.
// JSDOM_MODULE=... node --test test/console/ssm_document_content_tabs_dom.cjs
const assert = require('node:assert/strict');
const {createRequire} = require('node:module');
const {join,resolve} = require('node:path');
const {test} = require('node:test');
const {setTimeout:sleep} = require('node:timers/promises');
const {JSDOM,VirtualConsole} = require(process.env.JSDOM_MODULE || 'jsdom');
const consoleRoot=resolve(__dirname,'../../tools/console');
const {build}=createRequire(join(consoleRoot,'package.json'))('esbuild');
const east='us-east-1',west='us-west-2',multi='shared-definition',single='single-definition';
const stamp=1700000000;
const scopes={
  [east]:{[multi]:['east default','east selected','east latest'],[single]:['east only version']},
  [west]:{[multi]:['west default','west latest']},
};
function time(i) { return stamp+100*i; }
async function until(predicate,message) {
  for (const end=Date.now()+6000;Date.now()<end;) {
    const value=predicate(); if (value) return value;
    await sleep(15);
  }
  assert.fail(message);
}

test('Content keeps a chosen version pair with its displayed bodies across Details, but not across document/Region scope',{timeout:40000},async t=>{
  const bundle=await build({absWorkingDir:consoleRoot,bundle:true,platform:'browser',format:'iife',write:false,
    loader:{'.css':'empty'},define:{'process.env.NODE_ENV':'"production"'},stdin:{resolveDir:consoleRoot,contents:`
      import React from 'react'; import {createRoot} from 'react-dom/client';
      import {LocaleProvider} from './src/i18n.jsx'; import View from './src/ssm-documents.jsx';
      const root=createRoot(document.getElementById('root'));
      window.mount=(region,request)=>root.render(React.createElement(LocaleProvider,{},
        React.createElement(View,{key:region+'|simulator-admin|1',region,request})));
      window.unmount=()=>root.unmount();`},
  });
  const calls=[],faults=[];
  const dom=new JSDOM('<div id="root"></div>',{url:'http://127.0.0.1:8111/_simulator/console/#/ssm-documents',
    runScripts:'outside-only',pretendToBeVisual:true,virtualConsole:new VirtualConsole()
      .on('jsdomError',e=>faults.push(e.message)).on('error',()=>faults.push('React console error'))});
  const w=dom.window,d=w.document;
  t.after(()=>{w.unmount?.();w.close();});
  Object.assign(w,{TextEncoder,TextDecoder,matchMedia:query=>({matches:false,media:query,
    addEventListener(){},removeEventListener(){},addListener(){},removeListener(){}}),
    ResizeObserver:class {observe(){} unobserve(){} disconnect(){}},scrollTo(){}});
  w.HTMLElement.prototype.scrollIntoView=()=>{};
  w.eval(bundle.outputFiles[0].text);
  const mount=region=>w.mount(region,async (path,options)=>{
    assert.equal(path,'/');assert.equal(options.method,'POST');
    assert.equal(options.headers['X-Simulator-Region'],region);
    assert.equal(options.headers['Content-Type'],'application/x-amz-json-1.1');
    assert.equal(options.headers['X-Simulator-Principal'],undefined);
    assert.equal(options.headers['X-Simulator-Token'],undefined);
    const operation=options.headers['X-Amz-Target'],body=JSON.parse(options.body);
    calls.push({region,operation,body});
    const owned=scopes[region], definitions=owned[body.Name];
    const ok=data=>({ok:true,json:async()=>data});
    if (operation==='AmazonSSM.ListDocuments') {
      assert.deepEqual(body,{MaxResults:50});
      return ok({DocumentIdentifiers:Object.keys(owned).map(Name=>({Name,Owner:'000000000000',DocumentType:'Command',DocumentFormat:'JSON'}))});
    }
    assert.ok(definitions,'strict scope mismatch');
    if (operation==='AmazonSSM.ListDocumentVersions') {
      assert.deepEqual(body,{Name:body.Name,MaxResults:50});
      return ok({DocumentVersions:definitions.map((_,i)=>({Name:body.Name,DocumentVersion:String(i+1),
        IsDefaultVersion:i===0,DocumentFormat:'JSON',Status:'Active',CreatedDate:time(i)}))});
    }
    if (operation==='AmazonSSM.GetDocument') {
      const index=Number(body.DocumentVersion)-1;
      assert.ok(Number.isInteger(index)&&definitions[index]);
      assert.deepEqual(body,{Name:body.Name,DocumentVersion:String(index+1),DocumentFormat:'JSON'});
      return ok({Name:body.Name,DocumentVersion:body.DocumentVersion,CreatedDate:time(index),Content:definitions[index]});
    }
    assert.equal(operation,'AmazonSSM.DescribeDocument');
    assert.deepEqual(body,{Name:body.Name,DocumentVersion:'$DEFAULT'});
    return ok({Document:{Name:body.Name,DocumentVersion:'1',DefaultVersion:'1',LatestVersion:String(definitions.length),
      CreatedDate:time(0),Hash:'a'.repeat(64),HashType:'Sha256',Owner:'000000000000',DocumentType:'Command',
      DocumentFormat:'JSON',SchemaVersion:'2.2',Status:'Active'}});
  });
  const byText=(selector,text,from=d)=>[...(from?.querySelectorAll(selector)??[])].find(x=>x.textContent.trim()===text);
  const activeTab=()=>d.querySelector('[role=tab][aria-selected=true]');
  const panel=()=>[...d.querySelectorAll('[role=tabpanel]')].find(p=>p.getAttribute('aria-labelledby')===activeTab()?.id);
  const controls=()=>[...(panel()?.querySelectorAll('button[aria-haspopup=listbox]')??[])];
  const selected=()=>controls().map(x=>/^v\d+/.exec(x.textContent.trim())?.[0]??null);
  const content=()=>[...(panel()?.querySelectorAll('.ssm-definition-content')??[])].map(x=>x.textContent);
  const exact=(actual,expected)=>JSON.stringify(actual)===JSON.stringify(expected);
  const getTrace=()=>calls.filter(x=>x.operation==='AmazonSSM.GetDocument').map(x=>[x.region,x.body.Name,x.body.DocumentVersion]);
  const metadataTrace=()=>calls.filter(x=>x.operation==='AmazonSSM.DescribeDocument');
  async function click(selector,label,from=d) {
    (await until(()=>byText(selector,label,from),'missing '+label)).click();
  }
  async function tab(label) {
    await click('[role=tab]',label);
    await until(()=>activeTab()?.textContent.trim()===label,'active tab did not change: '+label);
  }
  async function open(name) {
    await click('button',name);
    await until(()=>activeTab()?.textContent.trim()==='Content','new document not at Content');
    assert.deepEqual(content(),[]);
    await click('button','Compare versions',panel());
    await until(()=>controls().length===2,'version selectors not ready');
  }
  async function choose(index,version) {
    const trigger=controls()[index];
    trigger.dispatchEvent(new w.MouseEvent('mousedown',{bubbles:true,button:0}));
    const menu=await until(()=>d.getElementById(trigger.getAttribute('aria-controls')),'version menu did not open');
    const option=await until(()=>[...menu.querySelectorAll('[role=option]')].find(el=>
      el.textContent.trim().startsWith(version)),'missing offered '+version);
    // Actual Cloudscape Select menu handles pointer activation on mouseup.
    option.dispatchEvent(new w.MouseEvent('mouseup',{bubbles:true,button:0}));
    await until(()=>selected()[index]===version,'selected version did not change to '+version);
  }
  async function showInfo() {
    await tab('Details');
    await until(()=>panel()?.querySelector('.ssm-metadata-hash'),'Details did not load metadata');
    assert.equal(controls().length,0);
    assert.deepEqual(content(),[]);
  }

  mount(east);
  await open(multi);
  assert.deepEqual(selected(),['v1','v3']);
  assert.deepEqual(getTrace(),[]);
  assert.equal(metadataTrace().length,0);
  await choose(0,'v2');
  await choose(1,'v1');
  assert.deepEqual(selected(),['v2','v1']);
  await click('button','Compare selected versions',panel());
  await until(()=>exact(content(),['east selected','east default']),'the explicitly picked bodies did not load');
  const pairCalls=[[east,multi,'2'],[east,multi,'1']];
  assert.deepEqual(getTrace(),pairCalls);
  const before=calls.length;
  await showInfo();
  await tab('Content');
  await until(()=>content().length===2,'the previously loaded comparison was discarded');
  assert.deepEqual(content(),['east selected','east default']);
  assert.deepEqual(selected(),['v2','v1'],'Content selectors must still describe the already rendered comparison pair');
  assert.deepEqual(getTrace(),pairCalls);
  assert.deepEqual(calls.slice(before).map(x=>x.operation),['AmazonSSM.DescribeDocument']);

  await click('button','Back to documents');
  await open(single);
  assert.deepEqual(selected(),['v1',null]);
  assert.equal(byText('button','Compare selected versions',panel())?.disabled,true);
  await click('button','View default content',panel());
  await until(()=>exact(content(),['east only version']),'the single default body did not load');
  await showInfo();
  await tab('Content');
  await until(()=>exact(content(),['east only version']),'the one version body was not preserved');
  assert.deepEqual(selected(),['v1',null]);
  assert.equal(byText('button','Compare selected versions',panel())?.disabled,true);
  assert.deepEqual(getTrace(),[...pairCalls,[east,single,'1']]);

  mount(west);
  await until(()=>calls.some(x=>x.region===west&&x.operation==='AmazonSSM.ListDocuments'),'the new regional scope never loaded');
  await open(multi);
  assert.deepEqual(content(),[]);
  assert.deepEqual(selected(),['v1','v2']);
  await click('button','Compare selected versions',panel());
  await until(()=>exact(content(),['west default','west latest']),'west read did not use the local document generation');
  assert.deepEqual(getTrace(),[...pairCalls,[east,single,'1'],[west,multi,'1'],[west,multi,'2']]);
  assert.deepEqual(metadataTrace().map(x=>[x.region,x.body.Name]),[[east,multi],[east,single]]);
  assert.deepEqual(faults,[]);
});
