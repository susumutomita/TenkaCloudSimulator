// JSDOM_MODULE=... node test/console/aws_kinesis_data_streams_dom.cjs BINARY BINARY_SHA256 APP_SHA256 REVISION
// Mount the exact served console against a fresh authenticated loopback simulator.
// This is not Chromium/layout, cloud AWS, or a Kinesis data-plane test.
const assert=require('node:assert/strict');
const {spawn}=require('node:child_process');
const {createHash,randomBytes}=require('node:crypto');
const {createReadStream}=require('node:fs');
const {mkdtemp,rm,writeFile}=require('node:fs/promises');
const {resolve,join}=require('node:path');
const {tmpdir}=require('node:os');
const {setTimeout:sleep}=require('node:timers/promises');
const {JSDOM,VirtualConsole}=require(resolve(process.env.JSDOM_MODULE));
const [binary,binarySha,appSha,revision]=process.argv.slice(2);
const east='us-east-1', west='us-west-2', account='000000000000', owner='simulator-admin';
const product='Amazon Kinesis Data Streams', media='application/x-amz-json-1.1';
const catalogPath='/_simulator/v1/catalog/aws', capsPath='/_simulator/v1/capabilities', consolePath='/_simulator/console/';
const href=region=>`#/kinesis?region=${region}`;
const arn=(region,name)=>`arn:aws:kinesis:${region}:${account}:stream/${name}`;
const target=op=>`Kinesis_20131202.${op}`;
const hash=bytes=>createHash('sha256').update(bytes).digest('hex');
const label=el=>el?.getAttribute('aria-label')||el?.textContent.trim();
function deferred(){let resolve;const promise=new Promise(done=>{resolve=done});return {promise,resolve};}
async function waitFor(read,message,diag=()=>undefined) {
  for(let deadline=Date.now()+8000;Date.now()<deadline;){const found=read();if(found)return found;await sleep(20);}
  assert.fail(message+' '+JSON.stringify(diag()));
}
async function checkBinary(file) {
  const h=createHash('sha256');let tail='',exact=false,clean=false;
  for await(const chunk of createReadStream(file)){
    h.update(chunk);const ascii=tail+chunk.toString('latin1');
    exact||=ascii.includes('build\tvcs.revision='+revision+'\n');clean||=ascii.includes('build\tvcs.modified=false\n');tail=ascii.slice(-128);
  }
  assert.equal(h.digest('hex'),binarySha);assert.ok(exact&&clean,'not the exact clean simulator');
}

(async()=>{
  assert.ok(binary&&[binarySha,appSha].every(s=>/^[a-f0-9]{64}$/.test(s||''))&&/^[a-f0-9]{40}$/.test(revision||''));
  const executable=resolve(binary);await checkBinary(executable);
  const state=await mkdtemp(join(tmpdir(),'tcs-kinesis-native-dom-'));
  const windows=[], owned=[], faults=[];
  let child,exit,native,holdWest,failure,receipt;
  try {
    const token=randomBytes(32).toString('hex'), tokenFile=join(state,'fixture-token');
    await writeFile(tokenFile,token+'\n',{mode:0o600});
    child=spawn(executable,['--listen','127.0.0.1:0','--state',join(state,'state.sqlite'),'--token-file',tokenFile],
      {cwd:state,env:{PATH:'/usr/bin:/bin',HOME:state,TMPDIR:state,LANG:'C.UTF-8'},stdio:['ignore','pipe','pipe']});
    let startup='', error;
    exit=new Promise(resolve=>{child.once('exit',resolve);child.once('error',e=>{error=e;resolve();});});
    child.stdout.on('data',bytes=>startup=(startup+bytes).slice(-16000));child.stderr.on('data',bytes=>startup=(startup+bytes).slice(-16000));
    const origin=await waitFor(()=>{if(error)throw error;assert.equal(child.exitCode,null);return /Console (http:\/\/127\.0\.0\.1:[1-9][0-9]*)\//.exec(startup)?.[1];},'actual numeric loopback listener');
    const unauthorized=await fetch(origin+capsPath,{redirect:'error',signal:AbortSignal.timeout(6000)});
    assert.equal(unauthorized.status,401);await unauthorized.arrayBuffer();
    const login=await fetch(origin+'/_simulator/login',{method:'POST',headers:{Origin:origin},body:new URLSearchParams({token}),
      redirect:'manual',signal:AbortSignal.timeout(6000)});
    assert.equal(login.status,303);assert.equal(login.headers.get('location'),consolePath);
    const session=login.headers.getSetCookie();assert.equal(session.length,1);assert.match(session[0],/; HttpOnly(?:;|$)/i);
    const cookie=session[0].split(';',1)[0];
    async function request(path,init={}) {
      const url=new URL(path,origin);assert.equal(url.origin,origin);assert.ok(!url.username&&!url.password&&!url.hash);
      const headers=new Headers(init.headers);headers.set('Cookie',cookie);headers.set('Origin',origin);
      return fetch(url,{...init,headers,redirect:'error',signal:AbortSignal.timeout(6000)});
    }
    native=async(region,op,input,status=200)=>{
      const res=await request('/',{method:'POST',headers:{'Content-Type':media,'X-Amz-Target':target(op),
        'X-Simulator-Region':region,'X-Simulator-Principal':owner},body:JSON.stringify(input)});
      assert.equal(res.status,status,region+' '+op+' '+await res.clone().text());
      assert.equal(res.headers.get('content-type'),media);
      const body=await res.text();return body?JSON.parse(body):{};
    };
    const caps=await request(capsPath);assert.equal(caps.status,200);assert.equal(caps.headers.get('X-Simulator-Authentication'),'required');
    const capability=await caps.json();assert.equal(capability.persistence,'file');assert.equal(capability.identitySelection,true);
    assert.equal(capability.consoleScope,undefined);
    const {services}=await (await request(catalogPath)).json();
    const desc=services.filter(s=>s.model==='kinesis');assert.equal(desc.length,1);
    const d=desc[0];assert.equal(d.account,account);assert.equal(d.source.sha256,'2e9f91e8dc0c6e110dd2190744b408703572db7e5e806061661d7b10f6400d91');
    assert.equal(d.operations.length,18);
    for(const name of ['ListStreams','DescribeStreamSummary','DescribeStream','ListShards','GetShardIterator','GetRecords','PutRecord','PutRecords']) {
      assert.ok(d.operations.includes(name),name);
    }
    assert.ok(!d.operations.includes('SplitShard'));
    const [html,app]=await Promise.all(['','app.js'].map(async path=>{
      const result=await request(consolePath+path);assert.equal(result.status,200);return Buffer.from(await result.arrayBuffer());
    }));
    assert.equal(hash(app),appSha,'served app.js not the exact embedded asset');
    async function empty(region){assert.deepEqual(await native(region,'ListStreams',{}),{HasMoreStreams:false,StreamNames:[],StreamSummaries:[]});}
    async function actualDetail(fixture) {
      const detail=(await native(fixture.region,'DescribeStreamSummary',{StreamARN:fixture.arn})).StreamDescriptionSummary;
      assert.equal(detail.StreamName,fixture.name);assert.equal(detail.StreamARN,fixture.arn);
      if(fixture.created!==undefined)assert.equal(detail.StreamCreationTimestamp,fixture.created);
      else {assert.ok(Number.isFinite(detail.StreamCreationTimestamp));fixture.created=detail.StreamCreationTimestamp;}
      return detail;
    }
    const nonce=randomBytes(5).toString('hex'), name='00-saved-'+nonce;
    const westShared={region:west,name,arn:arn(west,name),mode:'ON_DEMAND',hours:72,encryption:'KMS'};
    const eastShared={region:east,name,arn:arn(east,name),mode:'PROVISIONED',hours:24,encryption:'NONE'};
    const westRows=[westShared,...Array.from({length:25},(_,i)=>{
      const name='fiber-'+String(i+1).padStart(2,'0')+'-'+nonce;
      return {region:west,name,arn:arn(west,name),mode:'PROVISIONED',hours:24,encryption:'NONE'};
    })];
    const fixtures=[...westRows,eastShared];
    await empty(east);await empty(west);
    for(const f of fixtures){
      const opts=f.mode==='ON_DEMAND'?{StreamModeDetails:{StreamMode:'ON_DEMAND'}}:{ShardCount:2};
      await native(f.region,'CreateStream',{StreamName:f.name,...opts});owned.push(f);
      await actualDetail(f);
    }
    await native(west,'IncreaseStreamRetentionPeriod',{StreamARN:westShared.arn,RetentionPeriodHours:westShared.hours});
    await native(west,'StartStreamEncryption',{StreamName:name,EncryptionType:'KMS',KeyId:'alias/aws/kinesis'});
    for(const f of [eastShared,westShared]) {
      const saved=await actualDetail(f);
      assert.deepEqual([saved.StreamModeDetails.StreamMode,saved.RetentionPeriodHours,saved.EncryptionType],[f.mode,f.hours,f.encryption]);
    }

    const calls=[];
    const unexpectedTransports=[];
    function mount(route,homeOnly=false) {
      const logger=new VirtualConsole().on('jsdomError',e=>faults.push(e.message));
      const dom=new JSDOM(html.toString('utf8'),{url:origin+consolePath+route,runScripts:'outside-only',pretendToBeVisual:true,virtualConsole:logger});
      const window=dom.window,document=window.document;windows.push(window);
      Object.assign(window,{TextEncoder,TextDecoder,Headers,Request,Response,scrollTo(){},
        matchMedia:query=>({matches:false,media:query,addListener(){},removeListener(){},addEventListener(){},removeEventListener(){}}),
        ResizeObserver:class{observe(){} unobserve(){} disconnect(){}},IntersectionObserver:class{observe(){} unobserve(){} disconnect(){}}});
      window.HTMLElement.prototype.scrollIntoView=function(){};
      window.localStorage.setItem('tenkacloud-simulator-locale','en');
      window.fetch=async(path,init={})=>{
        try {
          const url=new URL(path,origin), headers=new Headers(init.headers), method=init.method??'GET';
          assert.equal(url.origin,origin);assert.equal(url.search,'');
          assert.ok(!headers.has('Cookie')&&!headers.has('Authorization')&&!headers.has('X-Simulator-Token'));
          if([capsPath,catalogPath].includes(url.pathname)){
            assert.equal(method,'GET');if(homeOnly)assert.equal(url.pathname,capsPath);
            const out=await request(url,{method,headers});assert.equal(out.status,200);
            calls.push({kind:url.pathname===capsPath?'capabilities':'descriptor',hash:window.location.hash});return out;
          }
          assert.ok(!homeOnly);assert.equal(url.pathname,'/');assert.equal(method,'POST');assert.equal(headers.get('Content-Type'),media);
          assert.equal(headers.get('X-Simulator-Principal'),owner);
          const region=headers.get('X-Simulator-Region'), op=headers.get('X-Amz-Target'), input=JSON.parse(init.body);
          assert.ok([east,west].includes(region));
          assert.ok([target('ListStreams'),target('DescribeStreamSummary')].includes(op),'configuration browsing must not request record operations automatically');
          if(op===target('ListStreams')){
            if(window.location.hash.startsWith('#/kinesis')){
              assert.deepEqual(Object.keys(input).sort(),input.NextToken?['Limit','NextToken']:['Limit']);assert.equal(input.Limit,25);
            } else {assert.equal(window.location.hash,'#/catalog');assert.deepEqual(input,{});}
          } else {
            assert.deepEqual(Object.keys(input),['StreamARN']);assert.ok(fixtures.some(f=>f.region===region&&f.arn===input.StreamARN));
          }
          const call={kind:'native',op,region,input,hash:window.location.hash};calls.push(call);
          // Forward actual outcomes only; a reply already received from the
          // local binary can still arrive at a view after its navigation signal.
          const out=await request(url,{method,headers,body:init.body});assert.equal(out.status,200);
          call.output=await out.clone().json();
          if(holdWest&&!holdWest.arrived&&op===target('DescribeStreamSummary')&&input.StreamARN===westShared.arn){
            holdWest.arrived=call;await holdWest.release.promise;holdWest.delivered=true;
          }
          return out;
        } catch(e){if(e.name!=='AbortError')faults.push(e.message);throw e;}
      };
      for(const alternate of ['XMLHttpRequest','WebSocket','EventSource'])window[alternate]=()=>{unexpectedTransports.push(alternate);throw Error('unsupported connection');};
      window.eval(app.toString('utf8'));return {window,document};
    }
    const {window:w,document:dome}=mount('#/home?region='+west);
    const all=(selector,scope=dome)=>[...scope.querySelectorAll(selector)];
    const visible=el=>!el.closest('[hidden],[aria-hidden="true"]');
    const control=(expected,scope=dome)=>{
      // The real TopNavigation Services trigger is present in JSDOM even
      // when the responsive measuring tree is marked aria-hidden.
      if(expected==='Services')return scope.querySelector('button[aria-label="Services"]:enabled');
      return all('button,a,[role="menuitemcheckbox"]',scope).find(n=>visible(n)&&!n.disabled&&label(n)===expected);
    };
    const click=async(expected,scope)=> (await ready(()=>control(expected,scope),'missing control '+expected)).click();
    const ready=(f,msg)=>waitFor(()=>{if(faults.length)throw Error(faults.join('; '));return f();},msg,
      ()=>({hash:w.location.hash,text:dome.body.textContent.slice(0,420),calls:calls.slice(-4),faults}));
    const head=(title,tag='h1')=>all(tag).some(e=>e.textContent.trim()===title);
    const settings=()=>all('h2').find(e=>e.textContent.trim()==='Configuration')?.closest('section')??dome.body;
    const row=f=>all('tr').find(e=>all('td',e).some(td=>td.textContent.trim()===f.arn));
    const nativeCalls=(from=0)=>calls.slice(from).filter(c=>c.kind==='native');
    const menu=()=>dome.getElementById('cloud-service-catalog');
    const menuResults=()=>all('.aws-service-results [role="menuitem"]').map(label);
    async function utility(triggerName,choice) {
      const pick=pred=>all('.aws-console-top-navigation button,[role="menuitem"]').find(el=>el.getAttribute('aria-hidden')!=='true'&&!el.disabled&&pred(el));
      const trigger=await ready(()=>pick(el=>label(el)===triggerName||el.textContent.trim()===triggerName),'utility '+triggerName);
      trigger.click();
      (await ready(()=>pick(el=>el!==trigger&&el.textContent.trim()===choice),'utility choice '+choice)).click();
    }
    function input(element,value){element.focus();Object.getOwnPropertyDescriptor(w.HTMLInputElement.prototype,'value').set.call(element,value);
      element.dispatchEvent(new w.InputEvent('input',{bubbles:true,inputType:'insertText',data:value}));element.dispatchEvent(new w.Event('change',{bubbles:true}));}
    async function selectActor(next){
      await utility('Account menu','Choose identity');
      const dialog=await ready(()=>all('[role="dialog"]').find(e=>e.textContent.includes('Choose identity')&&e.querySelector('input')),'actual identity dialog');
      input(dialog.querySelector('input'),next);await click('Choose identity',dialog);
    }
    async function inventory(region,from,hasMany){
      const selected=region===west?westShared:eastShared;
      await ready(()=>w.location.hash===href(region)&&head(product)&&row(selected)&&(!hasMany||row(westRows[25])),'regional mounted stream inventory');
      const page=nativeCalls(from);
      assert.deepEqual(page.map(x=>[x.op,x.region]),Array.from({length:hasMany?2:1},()=>[target('ListStreams'),region]));
      assert.deepEqual(page[0].input,{Limit:25});
      if(hasMany){
        assert.equal(page[0].output.StreamSummaries.length,25);assert.equal(page[0].output.HasMoreStreams,true);
        assert.ok(page[0].output.NextToken);assert.deepEqual(page[1].input,{Limit:25,NextToken:page[0].output.NextToken});
        assert.deepEqual(page[1].output.StreamSummaries.map(e=>e.StreamARN),[westRows[25].arn]);assert.equal(page[1].output.HasMoreStreams,false);
        assert.ok(!dome.body.textContent.includes('This list is not complete.'));
      } else assert.deepEqual(page[0].output.StreamSummaries.map(e=>e.StreamARN),[eastShared.arn]);
      assert.ok(!row(region===west?eastShared:westShared));
    }
    async function details(f,from){
      await ready(()=>head('Configuration','h2')&&settings().textContent.includes(f.hours+' hours')&&settings().textContent.includes(f.encryption),'exact regional saved configuration');
      const get=nativeCalls(from);
      assert.equal(get.length,1);assert.deepEqual([get[0].region,get[0].op,get[0].input],[f.region,target('DescribeStreamSummary'),{StreamARN:f.arn}]);
      const saved=get[0].output.StreamDescriptionSummary;assert.equal(saved.StreamARN,f.arn);assert.equal(saved.StreamCreationTimestamp,f.created);
      assert.deepEqual([saved.StreamModeDetails.StreamMode,saved.RetentionPeriodHours,saved.EncryptionType],[f.mode,f.hours,f.encryption]);
      assert.ok(settings().textContent.includes(f.arn));assert.ok(settings().textContent.includes(f.mode==='ON_DEMAND'?'On-demand':'Provisioned'));
      assert.ok(!settings().textContent.includes(f.region===west?eastShared.arn:westShared.arn));
    }
    const openShared=()=>click('View stream configuration: '+name);
    await ready(()=>all('.console-home-service a').filter(e=>e.textContent.trim()===product).length===1,'one real Home landing');
    assert.equal(all('.console-home-service a').find(e=>e.textContent.trim()===product).getAttribute('href'),href(west));
    await click('Services');await ready(()=>menu()&&menuResults().includes(product),'one All services product');
    assert.deepEqual(menuResults().filter(x=>/kinesis/i.test(x)),[product]);
    await click('Analytics',menu());assert.deepEqual(menuResults(),[product]);
    await click('Add to favorites: '+product,menu());
    assert.deepEqual(JSON.parse(w.localStorage.getItem('tenkacloud.console.awsFavorites.v1')),['kinesis']);
    assert.deepEqual(nativeCalls(),[],'menu/favorite discovery is not a resource operation');
    const hist=w.history.length;
    let from=calls.length;await click(product,menu());await inventory(west,from,true);
    assert.equal(w.history.length,hist+1);
    const nav=await ready(()=>all('nav a').find(n=>label(n)==='Data streams'),'regional sidebar route');assert.equal(nav.getAttribute('href'),href(west));
    assert.ok(!head('Stream records','h2'),'record actions require a selected stream');
    assert.ok(!/Create data stream|Data Viewer|Shard count|Monitoring/.test(dome.body.textContent));
    from=calls.length;await openShared();await details(westShared,from);
    assert.ok(head('Stream records','h2') && control('Load shards'),'selected stream advertises manual shard reads');
    assert.ok(all('button').some(el=>visible(el)&&label(el)==='Put record'&&el.disabled),'encrypted streams cannot accept a producer write');
    from=calls.length;await click('Back to data streams');await ready(()=>row(westShared),'original list retained after detail');
    assert.deepEqual(nativeCalls(from),[]);

    holdWest={release:deferred()};await openShared();await ready(()=>holdWest.arrived,'already-arrived real West detail');
    from=calls.length;await utility(west,east);await inventory(east,from,false);assert.equal(w.history.length,hist+1);
    from=calls.length;await openShared();await details(eastShared,from);
    holdWest.release.resolve();await ready(()=>holdWest.delivered,'late West detail returned');await sleep(60);
    assert.ok(settings().textContent.includes(eastShared.arn));assert.ok(!dome.body.textContent.includes(westShared.arn));
    from=calls.length;await click('Data streams');await inventory(east,from,false);
    w.history.back();await ready(()=>head('Console Home')&&w.location.hash==='#/home?region='+west,'browser Back retains original Home');
    from=calls.length;w.history.forward();await inventory(east,from,false);

    const savedView=mount(href(west));
    await ready(()=>[...savedView.document.querySelectorAll('tr')].some(n=>n.textContent.includes(westRows[25].arn)),'fresh West bookmark two pages');
    savedView.window.close();
    from=calls.length;await selectActor('fixture-viewer');
    await ready(()=>head('Console unavailable')&&w.location.hash===href(east),'owner-selected ordinary actor refused');
    assert.equal(calls.slice(from).filter(c=>c.kind!=='capabilities').length,0);
    await selectActor(owner);await inventory(east,from,false);

    from=calls.length;w.location.hash='#/kinesis?region='+west+'&region=eu-west-1';
    await ready(()=>head('Console unavailable'),'ambiguous Kinesis bookmark refused');
    assert.ok(all('.aws-console-top-navigation button').some(el=>label(el)===east||el.textContent.trim()===east),'malformed bookmark changed global Region');
    assert.deepEqual(calls.slice(from),[],'malformed bookmark must not fetch descriptors or native data');
    const cold=mount('#/kinesis?region='+west+'&extra=1',true);
    await ready(()=>[...cold.document.querySelectorAll('h1')].some(n=>n.textContent.trim()==='Console unavailable'),'cold malformed Kinesis bookmark refused');
    assert.ok([...cold.document.querySelectorAll('.aws-console-top-navigation button')].some(el=>label(el)===east||el.textContent.trim()===east));
    cold.window.close();
    const search=await ready(()=>dome.querySelector('input[aria-label="Search services in AWS"]'),'global search');input(search,'Kinesis');
    await ready(()=>menu()&&menuResults().includes(product),'canonical Kinesis search result');assert.deepEqual(menuResults(),[product]);
    from=calls.length;await click(product,menu());await inventory(east,from,false);

    await click('Services');await ready(()=>menu()&&menuResults().includes('Service catalog'),'ordinary catalog remains available');
    await click('Service catalog',menu());await ready(()=>w.location.hash==='#/catalog','ordinary catalog canonical route');
    const picker=await ready(()=>all('button').find(el=>visible(el)&&el.textContent.trim().includes('Account Management')),'ordinary Catalog selector');
    picker.dispatchEvent(new w.MouseEvent('mousedown',{bubbles:true,cancelable:true,button:0}));
    input(await ready(()=>dome.querySelector('input[role="combobox"]'),'ordinary Catalog search input'),product);
    const choice=await ready(()=>all('[role="option"]').find(el=>el.textContent.trim().startsWith(product)),'existing native Kinesis catalog option');
    from=calls.length;choice.dispatchEvent(new w.MouseEvent('mouseup',{bubbles:true,button:0}));
    await ready(()=>nativeCalls(from).some(c=>c.op===target('ListStreams')&&c.output)&&row(eastShared),'generic Kinesis still lists actual native streams');
    await ready(()=>control('Create stream'),'ordinary Catalog retains native Create affordance without invoking it');
    assert.deepEqual(nativeCalls(from).map(c=>[c.region,c.op,c.input]),[[east,target('ListStreams'),{}]]);
    assert.deepEqual(faults,[]);assert.deepEqual(unexpectedTransports,[]);
    receipt={runtime:revision,binarySha,appSha,menu:'Analytics + Home + favorite + exact search',westInventory:[25,1],eastInventory:[1],
      nativeUIReads:nativeCalls().length,lateRealReplyRetired:true,invalidHashUnaffectedRegion:true,selectedActorRefused:true,genericCatalogNativeRead:true,
      uiWrites:0};
    console.log('verified mounted read-only '+JSON.stringify(receipt));
  }catch(e){failure=e;}
  finally {
    holdWest?.release.resolve();for(const w of windows)w.close();
    const cleanup=[];
    try {
      for(const row of owned.reverse()){
        try{
          const current=(await native(row.region,'DescribeStreamSummary',{StreamARN:row.arn})).StreamDescriptionSummary;
          assert.equal(current.StreamARN,row.arn);assert.equal(current.StreamName,row.name);
          if(row.created!==undefined)assert.equal(current.StreamCreationTimestamp,row.created);
          await native(row.region,'DeleteStream',{StreamARN:row.arn});
          const absent=await native(row.region,'DescribeStreamSummary',{StreamARN:row.arn},400);
          assert.equal(absent.__type.split('#').at(-1),'ResourceNotFoundException');
        }catch(e){cleanup.push(e);}
      }
      if(native){
        for(const region of [east,west])try{
          assert.deepEqual(await native(region,'ListStreams',{}),{HasMoreStreams:false,StreamNames:[],StreamSummaries:[]});
        }catch(e){cleanup.push(e);}
      }
    } finally {
      if(child?.pid&&child.exitCode===null&&child.signalCode===null){child.kill('SIGTERM');const stop=setTimeout(()=>child.kill('SIGKILL'),2500);try{await exit;}finally{clearTimeout(stop);}}
      await rm(state,{recursive:true,force:true});
    }
    if(cleanup.length)throw new AggregateError([...(failure?[failure]:[]),...cleanup],'native fixture cleanup not proven');
  }
  if(failure)throw failure;
  assert.ok(receipt);assert.equal(owned.length,27);
  console.log('PASS exact served JSDOM and authenticated loopback local configuration, 27 exact fixture deletions and both regional inventories empty. No Chrome/live cloud/data plane.');
})().catch(e=>{console.error(e);process.exitCode=1;});
