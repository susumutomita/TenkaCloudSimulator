import {createRequire} from 'node:module';
import {fileURLToPath} from 'node:url';
import {build} from 'esbuild';
import test from 'node:test';
import assert from 'node:assert/strict';
import {applicationScalingClient, matchesChange, operations, scalingTarget, scheduledAction, targetSettings, trackingPolicy} from '../src/application-autoscaling.mjs';

const require=createRequire(import.meta.url);
const table='workshop-table', region='us-west-2';
const scope=scalingTarget(table,'read');
const target={...scope,MinCapacity:5,MaxCapacity:8};
const metricForm={name:'read-capacity',namespace:'Workshop/Load',metric:'Percent',target:'50',
  scaleOut:'5',scaleIn:'15',disableIn:false};
const policy=trackingPolicy(table,metricForm);
const action=scheduledAction({name:'raise-min',time:'2028-02-29T12:03:04',minimum:'6',maximum:'8'});

function native(reply) {
  const calls=[];
  const client=applicationScalingClient(async (url,init)=>{
    assert.equal(url,'/');assert.equal(init.method,'POST');
    assert.equal(init.headers['X-Simulator-Region'],region);
    const [prefix,op]=init.headers['X-Amz-Target'].split('.');
    const db=prefix==='DynamoDB_20120810';
    assert.ok(db || prefix==='AnyScaleFrontendService');
    assert.equal(init.headers['Content-Type'],db?'application/x-amz-json-1.0':'application/x-amz-json-1.1');
    assert.equal(init.headers['X-Simulator-Service'],db?'dynamodb':'application-autoscaling');
    const body=JSON.parse(init.body);calls.push([op,body]);
    const result=reply(op,body,calls);
    return result instanceof Response?result:Response.json(result);
  },region);
  return {client,calls};
}
const signal=()=>new AbortController().signal;
function response(op,body) {
  switch(op) {
    case 'DescribeScalableTargets':
      assert.deepEqual(body,{ServiceNamespace:'dynamodb',ResourceIds:[scope.ResourceId],ScalableDimension:scope.ScalableDimension});
      return {ScalableTargets:[target]};
    case 'DescribeScalingPolicies': return {ScalingPolicies:[{...scope,...policy}]};
    case 'DescribeScheduledActions': return {ScheduledActions:[{...scope,...action}]};
    case 'DescribeScalingActivities':
      return body.NextToken?{ScalingActivities:[{...scope,ActivityId:'a2',StatusCode:'Successful'}]}:
        {ScalingActivities:[{...scope,ActivityId:'a1',StatusCode:'Successful'}],NextToken:'page-2'};
    case 'DescribeTable':
      assert.deepEqual(body,{TableName:table});
      return {Table:{TableName:table,TableId:'native-table-id',ProvisionedThroughput:{ReadCapacityUnits:7,WriteCapacityUnits:11}}};
    default:return {};
  }
}
test('native requests use the same region and table, read independently observed capacity, and consume complete pages',async()=>{
  const {client,calls}=native(response);
  const result=await client.read(table,'read',signal());
  assert.deepEqual(result.capacity,{ReadCapacityUnits:7,WriteCapacityUnits:11});
  assert.deepEqual(result.activities.map(r=>r.ActivityId),['a1','a2']);
  assert.deepEqual(calls.filter(([op])=>op==='DescribeScalingActivities').map(([,body])=>body),[scope,{...scope,NextToken:'page-2'}]);
  assert.ok(matchesChange(result,'RegisterScalableTarget',{MinCapacity:5,MaxCapacity:8}));
  assert.ok(matchesChange(result,'PutScalingPolicy',policy));
  assert.ok(matchesChange(result,'PutScheduledAction',action));
  assert.equal(matchesChange(result,'DeleteScalingPolicy',{PolicyName:policy.PolicyName}),false);
  assert.equal(matchesChange(result,'PutScheduledAction',{...action,Schedule:'at(2028-01-02T12:03:04)'}),false);
  for (const op of operations.filter(name=>!name.startsWith('Describe'))) await client.change(result,op,{},signal());
  assert.equal(new Set(calls.map(([op])=>op)).size,operations.length+1);
});
test('foreign rows, missing fields, cancellation and reused pagination tokens cannot publish a partial view',async()=>{
  for(const [broken,payload] of [['DescribeScalableTargets',{ScalableTargets:[{...target,ResourceId:'table/foreign'}]}],
      ['DescribeScalingActivities',{ScalingActivities:[],NextToken:'repeat'}],['DescribeScheduledActions',{ScheduledActions:[scope]}],
      ['DescribeTable',{Table:{TableName:table}}],['DescribeScalingPolicies',{ScalingPolicies:[scope]}]]) {
    const {client}=native((op,args)=>op===broken?payload:response(op,args));
    await assert.rejects(client.read(table,'read',signal()),/Unexpected native/);
  }
  const {client,calls}=native(response);
  const ctl=new AbortController();ctl.abort();
  await assert.rejects(client.read(table,'read',ctl.signal),{name:'AbortError'});assert.equal(calls.length,0);
});
test('empty native target still reads its real table; stale generation and denied authority prevent writes',async()=>{
  const {client,calls}=native((op,args)=>op==='DescribeScalableTargets'?{ScalableTargets:[]}:response(op,args));
  const result=await client.read(table,'read',signal());assert.equal(result.target,undefined);
  assert.deepEqual(calls.map(([op])=>op),['DescribeScalableTargets','DescribeTable']);
  await assert.rejects(client.change({...result,tableId:'old'},'RegisterScalableTarget',{},signal()),/table changed/);
  assert.equal(calls.at(-1)[0],'DescribeTable');
  const denied=native((op,args)=>op==='PutScalingPolicy'?Response.json({message:'Access denied'},{status:403}):response(op,args));
  await assert.rejects(denied.client.change(result,'PutScalingPolicy',policy,signal()),/Access denied/);
});
test('forms create official bounded payloads and reject invalid inputs locally',()=>{
  assert.throws(()=>scalingTarget('invalid table','read'));assert.throws(()=>scalingTarget(table,'other'));
  assert.deepEqual(targetSettings({minimum:'1',maximum:'40000'}),{MinCapacity:1,MaxCapacity:40000});
  assert.throws(()=>targetSettings({minimum:'4',maximum:'3'}));
  assert.equal(action.Schedule,'at(2028-02-29T12:03:04)');
  assert.throws(()=>scheduledAction({name:'a',time:'2027-02-29T12:03:04',minimum:'1',maximum:'2'}));
  assert.throws(()=>trackingPolicy(table,{...metricForm,scaleIn:'-1'}));
  assert.deepEqual(policy.TargetTrackingScalingPolicyConfiguration.CustomizedMetricSpecification.Dimensions,[{Name:'TableName',Value:table}]);
});

test('the catalog accepts an operation-only service descriptor and preserves resource defaults', async () => {
  const {outputFiles} = await build({
    absWorkingDir:fileURLToPath(new URL('..',import.meta.url)), bundle:true, platform:'node',format:'cjs',write:false,
    stdin:{contents:"export {catalogResource} from './src/catalog.jsx'",resolveDir:fileURLToPath(new URL('..',import.meta.url))},
    loader:{'.css':'empty'}, external:['react','react-dom','react/jsx-runtime'],define:{'process.env.NODE_ENV':'"production"'},
  });
  const entry={exports:{}};
  Function('require','module','exports',outputFiles[0].text)(require,entry,entry.exports);
  const choose=entry.exports.catalogResource;
  assert.equal(choose({model:'application-autoscaling',resources:null},''),undefined);
  assert.equal(choose(undefined,''),undefined);
  const resources=[{kind:'other'},{kind:'appBlock'}];
  assert.equal(choose({model:'appstream',resources},''),resources[1]);
  assert.equal(choose({model:'example',resources},'appBlock'),resources[1]);
  assert.equal(choose({model:'example',resources},''),resources[0]);
});
