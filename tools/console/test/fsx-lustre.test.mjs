import assert from 'node:assert/strict';
import test from 'node:test';
import {lustrePatch,lustreSettings,saveLustreSettings} from '../src/fsx-lustre.mjs';

const id='fs-0a1b2c3d4e5f60718',region='us-west-2';
const config={DeploymentType:'PERSISTENT_2',AutomaticBackupRetentionDays:7,PerUnitStorageThroughput:125};
const file={FileSystemId:id,FileSystemType:'LUSTRE',LustreConfiguration:config};
const edits={WeeklyMaintenanceStartTime:'7:23:59',DataCompressionType:'LZ4',AutomaticBackupRetentionDays:'0'};
const changes={...edits,AutomaticBackupRetentionDays:0};
const updated={...file,LustreConfiguration:{...config,...changes}};
const list=file=>({FileSystems:[file]});

test('FSx settings validate deployment, UTC windows, explicit zero and the saved file system across reads',async()=>{
  assert.equal(lustreSettings({...file,FileSystemType:'OPENZFS'}),null);
  const scratch={DeploymentType:'SCRATCH_1'};
  assert.deepEqual(lustrePatch(scratch,{AutomaticBackupRetentionDays:'0',DailyAutomaticBackupStartTime:'00:00'}).errors,
    ['AutomaticBackupRetentionDays','DailyAutomaticBackupStartTime']);
  assert.deepEqual(lustrePatch(config,{AutomaticBackupRetentionDays:'7',DailyAutomaticBackupStartTime:'00:00'}),
    {changes:{DailyAutomaticBackupStartTime:'00:00'},errors:[]});
  for (const input of [{AutomaticBackupRetentionDays:'91'},{AutomaticBackupRetentionDays:''},{DataCompressionType:'GZIP'},
    {WeeklyMaintenanceStartTime:'0:00:00'},{WeeklyMaintenanceStartTime:'1:24:00'},{DailyAutomaticBackupStartTime:'09:60'}])
    assert.equal(lustrePatch(config,input).errors.length,1);
  const run=(...answers)=>{
    const calls=[],signal=new AbortController().signal;
    async function request(path,init) {
      assert.equal(path,'/');assert.equal(init.method,'POST');assert.equal(init.signal,signal);
      assert.equal(init.headers['X-Simulator-Region'],region);
      assert.equal(init.headers['Content-Type'],'application/x-amz-json-1.1');
      calls.push([init.headers['X-Amz-Target'],JSON.parse(init.body)]);
      const answer=answers.shift();
      return answer===403?new Response('',{status:403}):Response.json(answer);
    }
    return {calls,result:saveLustreSettings(request,region,file,edits,signal)};
  };
  const ok=run(list(file),{FileSystem:updated},list(updated));
  assert.deepEqual(await ok.result,updated);
  const read=['AWSSimbaAPIService_v20180301.DescribeFileSystems',{FileSystemIds:[id]}];
  assert.deepEqual(ok.calls,[read,['AWSSimbaAPIService_v20180301.UpdateFileSystem',{FileSystemId:id,LustreConfiguration:changes}],read]);
  for (const answers of [[list(updated)],[403],[list(file),{FileSystem:file}],[list(file),{FileSystem:updated},list(file)],
    [list(file),{FileSystem:updated},list({...updated,FileSystemId:'fs-0a1b2c3d4e5f60719'})]]) {
    const rejected=run(...answers);
    await assert.rejects(rejected.result,/Unconfirmed|403/);
    assert.equal(rejected.calls.length,answers.length);
  }
});
