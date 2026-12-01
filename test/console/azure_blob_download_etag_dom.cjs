// Opt-in authenticated named local SQLite fixture; no external Azure connection.
// JSDOM_MODULE=/absolute/jsdom SIMULATOR_BINARY=/absolute/binary
//   node --test test/console/azure_blob_download_etag_dom.cjs
const assert = require('node:assert/strict');
const {spawn} = require('node:child_process');
const {once} = require('node:events');
const {randomBytes} = require('node:crypto');
const {mkdtemp, writeFile, rm} = require('node:fs/promises');
const {tmpdir} = require('node:os');
const path = require('node:path');
const {createRequire} = require('node:module');
const test = require('node:test');
const {setTimeout: sleep} = require('node:timers/promises');

const root = path.resolve(__dirname, '../../tools/console');
const {build} = createRequire(path.join(root, 'package.json'))('esbuild');
const {JSDOM} = require(process.env.JSDOM_MODULE || 'jsdom');
const version = '2023-11-03', account = '/_simulator/providers/azure/tenkacloudlocal';
const container = account + '/selected-version', containerURI = container + '?restype=container';
const name = 'reports/plan #1.txt', blob = container + '/' + name.split('/').map(encodeURIComponent).join('/');
const initial = Uint8Array.of(0,1,254,255), replacement = Uint8Array.of(255,77,0,1,2);
async function until(read, label, timeout = 6000) {
  for (const end = Date.now() + timeout; Date.now() < end;) {
    const result = read();
    if (result) return result;
    await sleep(20);
  }
  assert.fail(label);
}

test('Azure Blob download saves only the selected list revision, never a same-name replacement', {timeout: 35000}, async () => {
  const binary = process.env.SIMULATOR_BINARY;
  assert.ok(path.isAbsolute(binary || ''), 'Use an absolute SIMULATOR_BINARY');
  const script = (await build({absWorkingDir:root, bundle:true, format:'iife', platform:'browser', write:false,
    define:{'process.env.NODE_ENV':'"production"'}, loader:{'.css':'empty'}, stdin:{resolveDir:root, contents:
      "import React from 'react'; import {createRoot} from 'react-dom/client'; import View from './src/azure-blob.jsx';"+
      "const app=createRoot(document.querySelector('#root')); app.render(React.createElement(View,{request:window.localRequest}));"+
      "window.unmount=()=>app.unmount();"}})).outputFiles[0].text;
  const temp = await mkdtemp(path.join(tmpdir(), 'azure-download-etag-'));
  let child, exit, window, remove, err, cleanup;
  try {
    const token = randomBytes(32).toString('hex');
    await writeFile(path.join(temp,'fixture-token'), token + '\n', {mode:0o600});
    child = spawn(binary, ['--listen','127.0.0.1:0','--state','state.sqlite','--token-file','fixture-token'],
      {cwd:temp, env:{PATH:'/nonexistent',HOME:temp,TMPDIR:temp}, stdio:['ignore','pipe','ignore']});
    exit = once(child,'exit'); exit.catch(()=>{});
    let output = '', launchError;
    child.once('error', error => { launchError = error; });
    child.stdout.setEncoding('utf8').on('data', part => { output = (output+part).slice(-8192); });
    const origin = await until(() => {
      if (launchError) throw launchError;
      assert.equal(child.exitCode, null, 'Native fixture stays up');
      return /^AWS simulation endpoint (http:\/\/127\.0\.0\.1:[1-9][0-9]*)$/m.exec(output)?.[1];
    }, 'Native numeric loopback not found');
    const raw = (url, options = {}) => fetch(url, {...options, redirect:'error', signal:options.signal
      ? AbortSignal.any([options.signal,AbortSignal.timeout(4000)]) : AbortSignal.timeout(4000)});
    const forbidden = await raw(origin+containerURI,{method:'HEAD',headers:{'x-ms-version':version}});
    assert.equal(forbidden.status,401);
    const login = await fetch(origin+'/_simulator/login',{method:'POST',headers:{Origin:origin},
      body:new URLSearchParams({token}),redirect:'manual',signal:AbortSignal.timeout(4000)});
    assert.equal(login.status,303);
    const cookie = login.headers.getSetCookie()[0]?.split(';')[0];
    assert.ok(cookie,'Authenticated firewall test fixture received a session');
    const native = (uri, options = {}) => {
      const url = new URL(uri, origin), headers = new Headers(options.headers);
      assert.equal(url.origin, origin);
      assert.ok([account,container,blob].includes(url.pathname),'Only exact fixture account/container/blob are reachable');
      headers.set('Cookie', cookie); headers.set('Origin', origin); headers.set('x-ms-version', version);
      return raw(url, {...options, headers});
    };
    assert.equal((await native(containerURI,{method:'PUT'})).status,201);
    remove = async () => {
      assert.equal((await native(containerURI,{method:'DELETE'})).status,202);
      assert.equal((await native(blob,{method:'HEAD'})).status,404);
    };
    const put = async (bytes, condition) => {
      const response = await native(blob,{method:'PUT',headers:{'x-ms-blob-type':'BlockBlob','Content-Type':'text/html',...condition},body:bytes});
      assert.equal(response.status,201);
      const tag = response.headers.get('etag');
      assert.match(tag,/^"[^"]+"$/);
      assert.equal((await native(blob,{method:'HEAD'})).headers.get('etag'),tag);
      return tag;
    };
    const firstTag = await put(initial,{'If-None-Match':'*'});
    window = new JSDOM('<div id="root"></div>',{url:origin+'/',runScripts:'outside-only',pretendToBeVisual:true}).window;
    Object.assign(window,{TextDecoder,TextEncoder,AbortController,Blob});
    window.localStorage.setItem('tenkacloud-simulator-locale','en');
    const calls = [], saves = [], objectURLs = new Map(), doc = window.document;
    window.URL.createObjectURL = content => {
      const url = 'blob:'+origin+'/fixture-'+objectURLs.size;
      objectURLs.set(url,content); return url;
    };
    window.URL.revokeObjectURL = url => { objectURLs.delete(url); };
    window.HTMLAnchorElement.prototype.click = function () {
      assert.equal(this.download,'plan #1.txt','Only the basename is used');
      const data = objectURLs.get(this.href);
      assert.ok(data);
      assert.equal(data.type,'application/octet-stream');
      saves.push(data);
    };
    let listedTag, substituteETag = false;
    window.localRequest = async (uri, options) => {
      const url = new URL(uri,origin), headers = new Headers(options.headers);
      assert.equal(url.origin,origin);
      assert.equal(options.method || 'GET','GET');
      assert.ok(!headers.has('Cookie')&&!headers.has('Authorization')&&!headers.has('X-Simulator-Token'));
      const response = await native(uri,options);
      calls.push({path:url.pathname,tag:headers.get('if-match'),status:response.status,cache:options.cache});
      if (url.pathname === container && listedTag !== undefined) {
        const xml = await response.text();
        assert.match(xml,/<Etag>[^<]+<\/Etag>/);
        const newTag = listedTag === null ? '' : '<Etag>'+listedTag+'</Etag>';
        listedTag = undefined;
        return new Response(xml.replace(/<Etag>[^<]+<\/Etag>/,newTag),{status:response.status,headers:response.headers});
      }
      if (url.pathname === blob && substituteETag) {
        const altered = new Headers(response.headers);
        altered.set('etag',firstTag);
        return new Response(response.body,{status:response.status,headers:altered});
      }
      if (response.ok) return response;
      const code = new window.DOMParser().parseFromString(await response.text(),'application/xml').querySelector('Code')?.textContent;
      throw Error((code || response.status)+': Native fixture request failed');
    };
    window.eval(script);
    const button = (label, root = doc) => [...root.querySelectorAll('button')].find(node => node.textContent.trim() === label);
    const row = () => doc.querySelector('table[aria-label="Blobs"] tbody tr');
    const busy = () => doc.querySelector('table[aria-label="Blobs"]')?.getAttribute('aria-busy') !== 'false';
    const select = () => row().querySelector('input[type=checkbox]').click();
    const toolbar = () => button('↓ Download');
    const blobCalls = () => calls.filter(call => call.path === blob);
    const notice = () => doc.querySelector('main [role=alert]')?.textContent || doc.querySelector('[role=alert]')?.textContent;
    const open = await until(() => doc.querySelector('table[aria-label="Containers"] .azure-row-link'),'Native container is listed');
    open.dispatchEvent(new window.MouseEvent('click',{bubbles:true,cancelable:true}));
    await until(()=>row()&&!busy(),'Native blob is listed');
    select();
    await until(()=>toolbar()&&!toolbar().disabled,'Toolbar download is enabled after selection');
    toolbar().click();
    await until(()=>saves.length===1&&!busy(),'Matching selected revision creates a download');
    assert.deepEqual(new Uint8Array(await saves[0].arrayBuffer()),initial);

    const secondTag = await put(replacement,{'If-Match':firstTag});
    assert.notEqual(secondTag,firstTag);
    toolbar().click();
    await until(()=>blobCalls().length===2&&!busy(),'Stale toolbar download completes');
    assert.equal(saves.length,1,'A stale toolbar selection must not save overwritten bytes');
    assert.match(notice(),/changed after you selected it/i);
    assert.deepEqual(blobCalls(),[200,412].map(status=>({path:blob,tag:firstTag,status,cache:'no-store'})));

    const rowDownload = async () => {
      row().querySelector('.azure-blob-actions-trigger').click();
      const action = await until(()=>button('Download',row()),'Row Download action is visible');
      action.click();
    };
    await rowDownload();
    await until(()=>blobCalls().length===3&&!busy(),'Stale row download completes');
    assert.equal(saves.length,1,'A stale row action must not save overwritten bytes');
    assert.equal(blobCalls()[2].status,412);
    assert.equal(blobCalls()[2].tag,firstTag);
    async function refresh() {
      const before = calls.length;
      button('↻ Refresh').click();
      await until(()=>calls.length===before+1&&row()&&!busy(),'Refreshed exact list response');
    }
    await refresh();
    assert.ok(toolbar().disabled,'Refreshing retires the old selection');
    await rowDownload();
    await until(()=>saves.length===2&&!busy(),'Refreshed row downloads current saved bytes');
    assert.deepEqual(new Uint8Array(await saves[1].arrayBuffer()),replacement);
    assert.deepEqual(blobCalls()[3],{path:blob,tag:secondTag,status:200,cache:'no-store'});

    // Missing/non-strong list versions are rejected locally; synthetic
    // transport response below checks a separate failed-confirmation branch.
    for (const bad of [null,'*','W/&quot;weak&quot;']) {
      listedTag = bad;
      await refresh();
      select(); await until(()=>!toolbar().disabled,'Malformed list row still selectable');
      toolbar().click();
      await until(()=>notice()?.includes('version could not be confirmed')&&!busy(),'No usable list version is explicit');
      assert.equal(blobCalls().length,4);
      assert.equal(saves.length,2);
    }
    await refresh();
    substituteETag = true;
    await rowDownload();
    await until(()=>blobCalls().length===5&&!busy(),'Native response-integrity guard completed');
    assert.match(notice(),/version could not be confirmed/i);
    assert.equal(blobCalls()[4].tag,secondTag);
    assert.equal(saves.length,2,'A response with different ETag never saves its bytes');
    assert.equal((await native(blob,{method:'HEAD'})).headers.get('etag'),secondTag);
    assert.deepEqual(new Uint8Array(await (await native(blob)).arrayBuffer()),replacement);
  } catch (error) { err = error; }
  finally {
    window?.unmount?.(); window?.close();
    try { if (remove) await remove(); } catch (error) { cleanup = error; }
    finally {
      try {
        if (child?.pid) {
          if (child.exitCode === null && child.signalCode === null) child.kill('SIGTERM');
          const timer = setTimeout(()=>child.kill('SIGKILL'),4000);
          try { const [code] = await exit; assert.equal(code,0); } finally { clearTimeout(timer); }
        }
      } finally { await rm(temp,{recursive:true,force:true}); }
    }
  }
  if (cleanup) throw new AggregateError([...(err?[err]:[]),cleanup],'Native fixture cleanup failed');
  if (err) throw err;
});
