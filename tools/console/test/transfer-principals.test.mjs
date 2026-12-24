import assert from 'node:assert/strict';
import {test} from 'node:test';
import {accessRow,listPrincipals,loadPrincipals,sftpCommand,transferPrincipalOperations,transferServer,userRow} from '../src/transfer-principals.mjs';

const region='us-east-1';
const id='s-0123456789abcdef0';
const arn=`arn:aws:transfer:us-east-1:000000000000:server/${id}`;
const service={model:'transfer',operations:['DescribeServer',...transferPrincipalOperations]};
const detail={ServerId:id,Arn:arn,IdentityProviderType:'SERVICE_MANAGED'};
const server={id,provider:'SERVICE_MANAGED'};
const user=name=>({Arn:`arn:aws:transfer:us-east-1:000000000000:user/${id}/${name}`,UserName:name,Role:'arn:aws:iam::000000000000:role/r',HomeDirectoryType:'PATH',HomeDirectory:'/b/'+name,SshPublicKeyCount:2});
const access=sid=>({ExternalId:sid,Role:'arn:aws:iam::000000000000:role/g',HomeDirectoryType:'LOGICAL'});

function recorder(...answers){
  const calls=[];
  const request=async(path,options)=>{
    calls.push({path,...options,body:JSON.parse(options.body)});
    const answer=answers.shift();
    if(!answer)throw Error('unexpected request');
    if(answer.status)return {ok:false,status:answer.status,json:async()=>{if(answer.broken)throw Error('not json');return answer.body}};
    return {ok:true,status:200,json:async()=>answer};
  };
  return {request,calls};
}

test('only a server of the selected Region with both list operations bound gets the panel',()=>{
  assert.deepEqual(transferServer(service,{kind:'server'},detail,region),server);
  assert.deepEqual(transferServer(service,{kind:'server'},{ServerId:id,Arn:arn},region),{id,provider:''});
  assert.equal(transferServer({...service,operations:['DescribeServer','ListUsers']},{kind:'server'},detail,region),null);
  assert.equal(transferServer({...service,operations:undefined},{kind:'server'},detail,region),null);
  assert.equal(transferServer({...service,model:'mgn'},{kind:'server'},detail,region),null);
  assert.equal(transferServer(service,{kind:'connector'},detail,region),null);
  assert.equal(transferServer(service,{kind:'server'},detail,'ap-northeast-1'),null);
  assert.equal(transferServer(service,{kind:'server'},null,region),null);
  for(const bad of [{...detail,ServerId:'s-1'},{...detail,ServerId:7},{...detail,Arn:undefined},{...detail,Arn:arn+'/x'},{...detail,Arn:arn.replace('transfer','mgn')},
    {...detail,Arn:arn.replace('server/','user/')},{...detail,Arn:'x'+arn},{...detail,Arn:arn.replace(id,'s-0123456789abcdef1')}])
    assert.equal(transferServer(service,{kind:'server'},bad,region),null,JSON.stringify(bad));
});

test('rows keep only values of the server they were asked for',()=>{
  assert.deepEqual(userRow(user('alice'),server),{key:'alice',name:'alice',role:'arn:aws:iam::000000000000:role/r',home:'/b/alice',type:'PATH',keys:2});
  assert.deepEqual(userRow({Arn:user('bob').Arn,UserName:'bob',SshPublicKeyCount:0},server),{key:'bob',name:'bob',role:'',home:'',type:'',keys:0});
  for(const bad of [null,{},{...user('alice'),UserName:''},{...user('alice'),UserName:'bob'},{...user('alice'),Arn:user('alice').Arn.replace(id,'s-0123456789abcdef1')},
    {...user('alice'),Arn:7},{...user('alice'),SshPublicKeyCount:undefined},{...user('alice'),SshPublicKeyCount:-1},{...user('alice'),SshPublicKeyCount:'2'}])
    assert.throws(()=>userRow(bad,server),/Invalid AWS Transfer Family user/,JSON.stringify(bad));
  assert.deepEqual(accessRow(access('S-1-5-21-7')),{key:'S-1-5-21-7',name:'S-1-5-21-7',role:'arn:aws:iam::000000000000:role/g',home:'',type:'LOGICAL'});
  for(const bad of [null,{},{ExternalId:7},{ExternalId:'group'},{ExternalId:'S-1-5 x'}])
    assert.throws(()=>accessRow(bad),/Invalid AWS Transfer Family access/,JSON.stringify(bad));
});

test('every page is read with the NextToken of the page before it, and the first page sends none',async()=>{
  const {request,calls}=recorder({ServerId:id,Users:[user('u1')],NextToken:'t1'},{ServerId:id,Users:[user('u2')],NextToken:'t2'},{ServerId:id,Users:[user('u3')]});
  const rows=await listPrincipals(request,region,server,'user',undefined);
  assert.deepEqual(rows.map(row=>row.name),['u1','u2','u3']);
  assert.deepEqual(calls.map(call=>call.body),[{ServerId:id},{ServerId:id,NextToken:'t1'},{ServerId:id,NextToken:'t2'}]);
  for(const call of calls){
    assert.equal(call.path,'/');assert.equal(call.method,'POST');assert.equal(call.redirect,'error');
    assert.deepEqual(call.headers,{'Content-Type':'application/x-amz-json-1.1','X-Simulator-Service':'transfer','X-Simulator-Region':region,'X-Amz-Target':'TransferService.ListUsers'});
  }
  const accesses=recorder({ServerId:id,Accesses:[access('S-1-1')],NextToken:'a1'},{ServerId:id,Accesses:[access('S-1-2')],NextToken:null});
  assert.deepEqual((await listPrincipals(accesses.request,region,server,'access',undefined)).map(row=>row.name),['S-1-1','S-1-2']);
  assert.deepEqual(accesses.calls.map(call=>[call.headers['X-Amz-Target'],call.body]),[['TransferService.ListAccesses',{ServerId:id}],['TransferService.ListAccesses',{ServerId:id,NextToken:'a1'}]]);
  assert.deepEqual(await listPrincipals(recorder({ServerId:id,Users:[]}).request,region,server,'user',undefined),[]);
});

test('a malformed list is refused instead of shown',async()=>{
  for(const answers of [[{ServerId:id}],[{ServerId:'s-0123456789abcdef1',Users:[]}],[[]],[{ServerId:id,Users:{}}],[{ServerId:id,Accesses:[]}],
    [{ServerId:id,Users:[user('u1')],NextToken:''}],[{ServerId:id,Users:[user('u1')],NextToken:7}],[{ServerId:id,Users:[],NextToken:'t'}],
    [{ServerId:id,Users:[user('u1')],NextToken:'t'},{ServerId:id,Users:[user('u2')],NextToken:'t'}],
    [{ServerId:id,Users:[user('u1')],NextToken:'t'},{ServerId:id,Users:[user('u1')]}],[{ServerId:id,Users:[{UserName:'x'}]}]])
    await assert.rejects(listPrincipals(recorder(...answers).request,region,server,'user',undefined),/Invalid AWS Transfer Family|listed a row twice/,JSON.stringify(answers));
  const endless=async(path,options)=>{const n=(JSON.parse(options.body).NextToken||'0').slice(1)|0;return {ok:true,status:200,json:async()=>({ServerId:id,Users:[user('u'+n)],NextToken:'t'+(n+1)})}};
  await assert.rejects(listPrincipals(endless,region,server,'user',undefined),/more pages than a server can hold/);
});

test('an API error is reported with the message of the service',async()=>{
  await assert.rejects(listPrincipals(recorder({status:400,body:{__type:'ResourceNotFoundException',Message:'Unknown server '+id+'.'}}).request,region,server,'user',undefined),{message:'Unknown server '+id+'.'});
  await assert.rejects(listPrincipals(recorder({status:403,body:{__type:'AccessDeniedException'}}).request,region,server,'access',undefined),{message:'AWS Transfer Family returned HTTP 403.'});
  await assert.rejects(listPrincipals(recorder({status:502,broken:true}).request,region,server,'user',undefined),{message:'AWS Transfer Family returned HTTP 502.'});
});

test('each list keeps its own error: a loaded list does not hide the failure of the other',async()=>{
  let users,accesses;
  const signal=new AbortController().signal;
  await Promise.all([
    loadPrincipals(recorder({status:500,body:{Message:'users failed'}}).request,region,server,'user',signal,next=>{users=next}),
    loadPrincipals(recorder({ServerId:id,Accesses:[access('S-1-1')]}).request,region,server,'access',signal,next=>{accesses=next})]);
  assert.deepEqual(users,{rows:[],error:'users failed',loading:false});
  assert.deepEqual(accesses.rows.map(row=>row.name),['S-1-1']);
  assert.equal(accesses.error,'');assert.equal(accesses.loading,false);
});

test('a load for the previous server that resolves last never replaces the rows or the error of the current one',async()=>{
  const states=[];
  const set=next=>states.push(next);
  const gates={};
  const slow=label=>async()=>{await new Promise(resolve=>{gates[label]=resolve});
    return label==='old-error'?{ok:false,status:500,json:async()=>({Message:'old failure'})}:{ok:true,status:200,json:async()=>({ServerId:id,Users:[user(label)]})}};
  for(const label of ['old','old-error']){
    states.length=0;
    const previous=new AbortController(), current=new AbortController();
    const first=loadPrincipals(slow(label),region,server,'user',previous.signal,set);
    // The selection changes: the effect cleanup aborts the load and a new one starts.
    previous.abort();
    const second=loadPrincipals(slow('new'),region,server,'user',current.signal,set);
    await Promise.resolve();
    gates.new();await second;
    gates[label]();await first;
    assert.deepEqual(states.map(state=>[state.loading,state.error,state.rows.map(row=>row.name)]),[[true,'',[]],[true,'',[]],[false,'',['new']]],label);
  }
});

test('an SFTP command needs the port of the server and a user name that a shell takes as it is',()=>{
  const port={protocol:'sftp',resource:'arn:aws:transfer:us-east-1:000000000000:server/'+id,address:'127.0.0.1',port:2022};
  assert.equal(sftpCommand('ana@corp.example',{id},[{...port,protocol:'nfs'},port]),'sftp -P 2022 ana@corp.example@127.0.0.1');
  assert.equal(sftpCommand('ana',{id:'s-0'},[port]),'');
  for(const name of ['-oProxyCommand=a','a b','a;b','$(a)'])assert.equal(sftpCommand(name,{id},[port]),'',name);
});
