import assert from 'node:assert/strict';
import {readFile} from 'node:fs/promises';
import vm from 'node:vm';
import test from 'node:test';

const source = await readFile(new URL('../../internal/server/apidocs/cognito-password-init.js',import.meta.url),'utf8');
const origin = 'http://127.0.0.1:12345';
const signup = JSON.stringify({ClientId:'@selected-client',Username:'@selected-user',Password:'@entered-password'});
function input() {
  const node = new EventTarget();
  node.value = '';
  return node;
}
async function reference() {
  const fields = Object.fromEntries(['client','username','password','discard','session-status','selection'].map(id=>[id,input()]));
  const calls = [];
  let send, principal="learner";
  const context = {URL, Request, Response, AbortController, AbortSignal, window:new EventTarget(),
    location:new URL(origin + '/_simulator/docs/cognito-password.html'), document:{getElementById:id=>fields[id]},
    SimulatorAWSJSONRenderer:()=>({}), Scalar:{createApiReference:(_selector,options)=>{send=options.customFetch;}},
    fetch:async (_url,options)=>{
      if (_url === '/_simulator/v1/capabilities') return Response.json({principal,identitySelection:false,
        services:{'cognito-idp':{scalar:true,passwordClient:{scalar:true},operations:['SignUp','InitiateAuth','GetUser','RevokeToken']}}},
        {headers:{'X-Simulator-Authentication':'required'}});
      if (!options.method) return Response.json({});
      calls.push(JSON.parse(options.body));
      return Response.json({UserConfirmed:false,UserSub:'00000000-0000-4000-8000-000000000001'});
    }};
  await vm.runInNewContext(source,context);
  function select(client,user,pwd) {
    for (const [id,value] of [['client',client],['username',user],['password',pwd]]) {
      fields[id].value=value; fields[id].dispatchEvent(new Event('input'));
    }
  }
  function streaming() {
    let stream;
    const pending = send(new Request(origin+'/',{method:'POST',duplex:'half',
      headers:{'X-Amz-Target':'AWSCognitoIdentityProviderService.SignUp'},
      body:new ReadableStream({start(controller){stream=controller;}})}));
    return {pending, finish(){stream.enqueue(new TextEncoder().encode(signup));stream.close();}};
  }
  return {fields,calls,select,streaming,actor:value=>{principal=value;}};
}

test('a request body completing after a selection change cannot submit against the new client', async () => {
  const r=await reference();
  r.select('first','a','first-input');
  const submit=r.streaming();
  r.select('second','b','second-input');
  submit.finish();
  await assert.rejects(submit.pending);
  assert.deepEqual(r.calls,[]);
  assert.equal(r.fields.password.value,'second-input');
});

test('an accepted send uses the password entered at click while retaining any subsequently entered value', async () => {
  const r=await reference();
  r.select('first','a','first-input');
  const submit=r.streaming();
  r.fields.password.value='next-input';
  submit.finish();
  assert.equal((await submit.pending).status,200);
  assert.deepEqual(r.calls,[{ClientId:'first',Username:'a',Password:'first-input'}]);
  assert.equal(r.fields.password.value,'next-input');
});


test('a different authenticated participant invalidates the reference before any native submission', async () => {
  const r=await reference();
  r.select('client','a','private-input');
  r.actor('other-learner');
  const submit=r.streaming();
  submit.finish();
  await assert.rejects(submit.pending);
  assert.deepEqual(r.calls,[]);
  assert.equal(r.fields.password.value,'');
  assert.equal(r.fields.selection.disabled,true);
});
