// Opt-in mounted Stage regression against a disposable real authenticated
// simulator. The view is bundled from this checkout, not the fixture binary.
const assert = require('node:assert/strict');
const test = require('node:test');
const {spawn} = require('node:child_process');
const {randomBytes, createHash} = require('node:crypto');
const {mkdtemp, readFile, rm, writeFile} = require('node:fs/promises');
const {join, resolve, isAbsolute} = require('node:path');
const {tmpdir} = require('node:os');
const {createRequire} = require('node:module');
const {setTimeout: delay} = require('node:timers/promises');
const {JSDOM, VirtualConsole} = require(process.env.JSDOM_MODULE || 'jsdom');
const consoleDir = resolve(__dirname, '../../tools/console');
const {build} = createRequire(join(consoleDir, 'package.json'))('esbuild');
const east = 'us-east-1', west = 'us-west-2', owner = 'simulator-admin', reader = 'api-stage-reader';
const restapis = '/restapis', caps = '/_simulator/v1/capabilities', login = '/_simulator/login';
const policy = '/_simulator/v1/iam/principals/' + reader + '/policy';
const apiPath = id => restapis + '/' + id;
const until = async (condition, why) => {
  for (const end = Date.now() + 6000; Date.now() < end;) {
    const found = condition();
    if (found) return found;
    await delay(20);
  }
  assert.fail(why);
};

test('opening a REST stage reads only its saved deployment, preserving stage and IAM behavior', {timeout:35000}, async () => {
  const binary = process.env.SIMULATOR_BINARY, digest = process.env.SIMULATOR_BINARY_SHA256;
  assert.ok(isAbsolute(binary || '') && /^[a-f0-9]{64}$/.test(digest || ''), 'pin the local simulator executable');
  assert.equal(createHash('sha256').update(await readFile(binary)).digest('hex'), digest);
  const bundle = (await build({absWorkingDir:consoleDir,bundle:true,platform:'browser',format:'iife',write:false,
    define:{'process.env.NODE_ENV':'"production"'},loader:{'.css':'empty'},stdin:{resolveDir:consoleDir,contents:
    "import React from 'react';import {createRoot} from 'react-dom/client';import {LocaleProvider} from './src/i18n.jsx';"
    +"import View from './src/apigateway.jsx';const root=createRoot(document.getElementById('root'));"
    +"window.mount=(region,principal,request)=>root.render(React.createElement(LocaleProvider,{},React.createElement(View,"
    +"{key:region+'|'+principal,region,request,invokeRequest:window.noInvoke,onSaving:window.saving})));window.unmount=()=>root.unmount();"}})).outputFiles[0].text;
  const dir = await mkdtemp(join(tmpdir(), 'tcs-api-stage-dom-'));
  const token = randomBytes(32).toString('hex'), tokenFile = join(dir, 'fixture-token');
  const allowed = /^\/restapis(?:\/[a-f0-9]{10}(?:\/(?:resources(?:\/[a-f0-9]{10}\/methods\/GET(?:\/integration)?)?|deployments(?:\/[a-f0-9]{10})?|stages(?:\/(?:prod|preview))?))?)?$/;
  let proc, exited, origin, cookie, win, hold;
  const created = [];
  async function raw(path, {method='GET', headers={}, body, signal}={}, session=cookie) {
    assert.ok([caps,login,policy].includes(path) || allowed.test(path), path);
    const target = new URL(path, origin);
    assert.equal(target.href, origin + path);
    const sent = new Headers(headers);
    sent.set('Origin', origin);
    if (session) sent.set('Cookie', session);
    // Bridge JSDOM cancellation to Node fetch without swapping DOM globals.
    const ctrl = new AbortController(), abort = () => ctrl.abort();
    if (signal?.aborted) abort(); else signal?.addEventListener('abort', abort, {once:true});
    try {
      return await fetch(target, {method,headers:sent,body,redirect:path===login?'manual':'error',
        signal:AbortSignal.any([ctrl.signal,AbortSignal.timeout(4000)])});
    } finally {
      signal?.removeEventListener('abort', abort);
    }
  }
  const routing = (region, principal=owner) => ({'X-Simulator-Service':'apigateway','X-Simulator-Region':region,'X-Simulator-Principal':principal});
  async function native(region, path, method='GET', code=200, value) {
    const reply = await raw(path, {method,headers:{...routing(region),'Content-Type':'application/json'},body:value===undefined?undefined:JSON.stringify(value)});
    assert.equal(reply.status, code, method + ' ' + path + ' in ' + region);
    return code===202 ? reply.arrayBuffer() : reply.json();
  }
  async function seed(region, name) {
    const api = await native(region, restapis, 'POST', 201, {name,endpointConfiguration:{types:['REGIONAL']}});
    const path = apiPath(api.id); created.push([region,path]);
    const method = path + '/resources/' + api.rootResourceId + '/methods/GET';
    await native(region, method, 'PUT', 201, {authorizationType:'NONE'});
    // Only the saved proxy configuration is needed. No function, role or guest is invoked.
    const uri = 'arn:aws:apigateway:' + region + ':lambda:path/2015-03-31/functions/arn:aws:lambda:' +
      region + ':000000000000:function:metadata-fixture/invocations';
    await native(region, method + '/integration', 'PUT', 201, {type:'AWS_PROXY',httpMethod:'POST',uri});
    return path;
  }
  async function deployment(region, path, stageName, description) {
    const result = await native(region, path+'/deployments', 'POST', 201, {description});
    await delay(20);
    const stage = await native(region, path+'/stages', 'POST', 201, {stageName,deploymentId:result.id});
    assert.equal(stage.deploymentId, result.id);
    assert.notEqual(result.createdDate, stage.createdDate, 'test must distinguish deployment from stage creation times');
    const active = path + '/deployments/' + result.id;
    assert.deepEqual(await native(region, active), result);
    return {path:active, value:result};
  }
  try {
    await writeFile(tokenFile, token + '\n', {mode:0o600});
    proc = spawn(binary, ['--listen','127.0.0.1:0','--state',join(dir,'state.sqlite'),'--token-file',tokenFile],
      {cwd:dir,env:{HOME:dir,TMPDIR:dir,PATH:'/nonexistent'},stdio:['ignore','pipe','ignore']});
    let stdout = '', launchError;
    exited = new Promise(done => {
      proc.once('exit', done);
      proc.once('error', error => {launchError=error;done(-1);});
    });
    proc.stdout.on('data', data => {stdout=(stdout+data).slice(-8192);});
    origin = await until(() => {
      if (launchError) throw launchError;
      assert.equal(proc.exitCode,null);
      return /^AWS simulation endpoint (http:\/\/127\.0\.0\.1:[1-9][0-9]*)$/m.exec(stdout)?.[1];
    }, 'numeric loopback report');
    const signedIn = await raw(login,{method:'POST',body:new URLSearchParams({token})},'');
    assert.equal(signedIn.status,303);
    const [session] = signedIn.headers.getSetCookie();
    assert.match(session,/; HttpOnly(?:;|$)/i); await signedIn.arrayBuffer();
    cookie = session.split(';',1)[0];
    const capabilities = await (await raw(caps)).json();
    assert.ok(['GetRestApis','GetResources','GetStage','GetDeployment'].every(op=>capabilities.services.apigateway.operations.includes(op)));

    const api = await seed(east,'Stage lookup fixture'), peer = await seed(west,'Stage lookup fixture');
    const primary = await deployment(east,api,'prod','Release notes <current>');
    const preview = await deployment(east,api,'preview','');
    const western = await deployment(west,peer,'prod','Western release');
    const unauthenticated = await raw(primary.path,{headers:routing(east)},'');
    assert.equal(unauthenticated.status,401); await unauthenticated.arrayBuffer();

    const updated = await raw(policy,{method:'PUT',headers:{'X-Simulator-Token':token,'Content-Type':'application/json'},
      body:JSON.stringify({Version:'2012-10-17',Statement:[{Effect:'Allow',Action:'apigateway:GET',
        Resource:[restapis,api+'/resources',api+'/stages/prod'].map(path=>'arn:aws:apigateway:'+east+'::'+path)}]})},'');
    assert.equal(updated.status,200); await updated.arrayBuffer();
    const deny = await raw(primary.path,{headers:routing(east,reader)});
    assert.equal(deny.status,403); await deny.arrayBuffer();

    const faults = [], calls = [], saving = [], invokes = [];
    win = new JSDOM('<div id="root"></div>',{url:origin+'/_simulator/console/',runScripts:'outside-only',pretendToBeVisual:true,
      virtualConsole:new VirtualConsole().on('jsdomError',err=>faults.push(err.message)).on('error',()=>faults.push('console error'))}).window;
    Object.assign(win,{TextEncoder,TextDecoder,scrollTo(){},saving:value=>saving.push(value),
      noInvoke:(...args)=>{invokes.push(args);throw Error('the metadata test must never invoke a stage');},
      ResizeObserver:class {observe(){} unobserve(){} disconnect(){}},
      matchMedia:media=>({matches:false,media,addEventListener(){},removeEventListener(){},addListener(){},removeListener(){}})});
    win.HTMLElement.prototype.scrollIntoView = () => {};
    win.eval(bundle);
    const doc = win.document;
    const pick = (selector,value) => [...doc.querySelectorAll(selector)].find(el=>el.textContent.trim()===value);
    const action = (selector,value) => until(() => {
      const el=pick(selector,value);return el&&!el.disabled&&el.getAttribute('aria-disabled')!=='true'&&el;
    }, 'active ' + value);
    const field = label => pick('label',label)?.control;
    const text = value => doc.body.textContent.includes(value);
    const date = () => doc.querySelector('time')?.getAttribute('datetime');
    const timestamp = v => new Date(Math.round(v.createdDate*1000)).toISOString();
    const metadata = () => calls.filter(c=>c.path.includes('/deployments/'));
    async function openStage(name) {
      const input = await until(()=>field('Stage name'), 'stage lookup input');
      Object.getOwnPropertyDescriptor(win.HTMLInputElement.prototype,'value').set.call(input,name);
      input.dispatchEvent(new win.Event('input',{bubbles:true}));
      (await action('button','Open stage')).click();
    }
    async function openView(region, principal, request) {
      win.mount(region,principal,request);
      (await action('a','Stage lookup fixture')).click();
      (await action('[role="tab"]','Stages')).click();
      await action('button','Open stage');
    }
    function adapter(region,principal) {
      return async (path,options={}) => {
        assert.equal(options.method,'GET','stage inspection must not mutate');
        const headers = new Headers(options.headers);
        assert.equal(headers.get('X-Simulator-Service'),'apigateway');
        assert.equal(headers.get('X-Simulator-Region'),region);
        headers.set('X-Simulator-Principal',principal);
        const reply = await raw(path,{...options,headers});
        calls.push({path,region,principal,status:reply.status});
        if (hold?.path===path && !hold.arrived) {
          const pending=hold;pending.signal=options.signal;pending.arrived=true;
          assert.equal(reply.status,200);
          // Return the genuine response late even though fetch has completed.
          await new Promise(release=>{pending.release=release;});
        }
        if (!reply.ok) {await reply.arrayBuffer();throw Error('Fixture request refused: '+reply.status);}
        return reply;
      };
    }

    const easternOwner=adapter(east,owner);
    await openView(east,owner,easternOwner);
    assert.equal(metadata().length,0); assert.equal(pick('h3','Active deployment'),undefined);
    await openStage('prod');
    await action('button','Invoke stage');
    assert.ok(text(primary.value.id),'saved Stage is already open');
    await until(()=>text(primary.value.description)&&date()===timestamp(primary.value),'saved active deployment description and creation time');
    assert.ok(pick('h3','Active deployment')); assert.ok(pick('button','Invoke stage')); assert.ok(field('Request path'));
    assert.equal(doc.querySelector('current'),null,'deployment description is plain text');
    assert.deepEqual(metadata(),[{path:primary.path,region:east,principal:owner,status:200}]);

    (await action('[role="tab"]','Resources')).click();
    await until(()=>!pick('h3','Active deployment'),'leaving Stages unmounts metadata');
    hold={path:primary.path};
    (await action('[role="tab"]','Stages')).click();
    await until(()=>hold.arrived,'old deployment body in flight');
    await openStage('preview');
    await until(()=>date()===timestamp(preview.value)&&text('No description'),'new stage displays only its own metadata');
    assert.ok(hold.signal?.aborted);
    hold.release(); hold=null;
    await delay(40);
    assert.equal(date(),timestamp(preview.value)); assert.ok(!text(primary.value.description));

    const westernOwner=adapter(west,owner);
    await openView(west,owner,westernOwner);
    assert.ok(!doc.querySelector('time'));
    await openStage('prod');
    await until(()=>text(western.value.description)&&date()===timestamp(western.value),'west stage displays its own saved data');
    assert.ok(!text(primary.value.description));

    const restricted=adapter(east,reader);
    await openView(east,reader,restricted);
    await openStage('prod');
    await until(()=>text('Deployment details unavailable.'),'real native 403 remains a nested error');
    assert.equal(doc.querySelector('time'),null);assert.ok(!text(primary.value.description));
    assert.ok(pick('button','Invoke stage'));assert.ok(field('Request path'));
    assert.deepEqual(metadata().map(c=>[c.path,c.region,c.principal,c.status]),[
      [primary.path,east,owner,200], [primary.path,east,owner,200], [preview.path,east,owner,200],
      [western.path,west,owner,200], [primary.path,east,reader,403],
    ]);
    assert.deepEqual(saving,[true,false,true,false,true,false,true,false],'only the existing Open stage action changes busy state');
    assert.deepEqual(invokes,[]);assert.deepEqual(faults,[]);
  } finally {
    try {
      hold?.release?.();
      if (win) {win.unmount();win.close();}
      for(const [region,path] of created) {
        await native(region,path,'DELETE',202);
        await native(region,path,'GET',404);
      }
    } finally {
      try {
        if (proc?.pid) {
          proc.kill('SIGTERM');
          const alarm=setTimeout(()=>proc.kill('SIGKILL'),3000);
          try { assert.equal(await exited,0,'fixture stopped cleanly'); } finally { clearTimeout(alarm); }
        }
      } finally {await rm(dir,{recursive:true,force:true});}
    }
  }
});
