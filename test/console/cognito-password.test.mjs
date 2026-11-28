import assert from 'node:assert/strict';
import test from 'node:test';
import {cognitoPasswordAvailable, passwordClient} from '../../tools/console/src/cognito-password.mjs';

const sub = '01900000-0000-4000-8000-000000000001';
const signal = () => new AbortController().signal;
const grant = {AuthenticationResult:{TokenType:'Bearer', ExpiresIn:3600, AccessToken:'access',
  IdToken:'identity', RefreshToken:'refresh'}};
function transport(outputs) {
  const calls = [];
  const client = passwordClient(async (path, opts) => {
    assert.equal(path, '/');
    assert.equal(opts.method, 'POST');
    assert.equal(opts.credentials, 'same-origin');
    assert.equal(opts.redirect, 'error');
    assert.deepEqual(Object.keys(opts.headers).sort(), ['Content-Type','X-Amz-Target']);
    assert.equal(opts.headers['Content-Type'], 'application/x-amz-json-1.1');
    calls.push({operation:opts.headers['X-Amz-Target'], input:JSON.parse(opts.body)});
    const [status, value] = outputs.shift();
    return new Response(JSON.stringify(value), {status});
  });
  return {client, calls};
}

test('signup, sign-in, refresh, current user and revocation use the participant transport', async () => {
  const renewed = {AuthenticationResult:{...grant.AuthenticationResult, AccessToken:'next-access'}};
  delete renewed.AuthenticationResult.RefreshToken;
  const {client, calls} = transport([[200,{UserConfirmed:false, UserSub:sub}], [200,grant], [200,renewed],
    [200,{Username:'user',UserAttributes:[{Name:'sub',Value:sub}]}], [200,{}]]);
  assert.equal(await client.signUp('client','user','input',signal()), sub);
  const first = await client.signIn('client','user','input',signal());
  assert.deepEqual(first, {access:'access',refresh:'refresh'});
  const second = await client.renew('client',first.refresh,signal());
  assert.deepEqual(second, {access:'next-access',refresh:'refresh'});
  assert.deepEqual(await client.current(second.access,signal()), {username:'user',sub});
  await client.revoke('client',second.refresh,signal());
  assert.deepEqual(calls.map(c => c.operation), ['SignUp','InitiateAuth','InitiateAuth','GetUser','RevokeToken']
    .map(op => 'AWSCognitoIdentityProviderService.' + op));
  assert.deepEqual(calls[2].input, {ClientId:'client',AuthFlow:'REFRESH_TOKEN_AUTH',AuthParameters:{REFRESH_TOKEN:'refresh'}});
  assert.deepEqual(calls[4].input, {ClientId:'client',Token:'refresh'});
});

test('refusal keeps the native type and drops server text, malformed successful replies cannot create identity', async () => {
  const {client} = transport([[400,{__type:'UserNotConfirmedException',message:'private detail'}],
    [200,{...grant, AuthenticationResult:{...grant.AuthenticationResult, IdToken:'access'}}],
    [200,grant],[200,{Username:'user',UserAttributes:[{Name:'sub',Value:sub},{Name:'sub',Value:sub}]}],
    [200,{UserConfirmed:true,UserSub:sub}],[200,{success:true}]]);
  await assert.rejects(client.signIn('cid','user','input',signal()), e =>
    e.message === 'UserNotConfirmedException' && e.definitive && e.status === 400);
  await assert.rejects(client.signIn('cid','user','input',signal()), /InvalidResponse/);
  await assert.rejects(client.renew('cid','refresh',signal()), /InvalidResponse/);
  await assert.rejects(client.current('access',signal()), /InvalidResponse/);
  await assert.rejects(client.signUp('cid','user','input',signal()), /InvalidResponse/);
  await assert.rejects(client.revoke('cid','refresh',signal()), /InvalidResponse/);
});

test('an already retired operation cannot send a request or publish identity', async () => {
  const {client,calls} = transport([]);
  await assert.rejects(client.current('access', AbortSignal.abort()), e => e.name === 'AbortError');
  assert.equal(calls.length,0);
});

test('service discovery requires all four actions, both flows and an enabled participant panel', () => {
  const ops = ['SignUp','InitiateAuth','GetUser','RevokeToken'];
  const flows = ['USER_PASSWORD_AUTH','REFRESH_TOKEN_AUTH'];
  function available(operations, flowNames=flows, console=true) {
    return cognitoPasswordAvailable({services:{'cognito-idp':{console,signIn:true,operations,
      passwordClient:{flows:flowNames,console}}}});
  }
  assert.equal(available(ops),true);
  for (const op of ops) assert.equal(available(ops.filter(v=>v!==op)),false);
  for (const flow of flows) assert.equal(available(ops,flows.filter(v=>v!==flow)),false);
  assert.equal(available(ops,flows,false),false);
});


test('native RevokeToken acknowledges with an empty 200 body', async () => {
  const api = passwordClient(async () => new Response(null,{status:200}));
  await api.revoke('client','refresh',signal());
  await assert.rejects(api.signIn('client','user','input',signal()));
});
