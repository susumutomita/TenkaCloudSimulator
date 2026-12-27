// FSx UpdateFileSystem accepts a patch, not the full LustreConfiguration from DescribeFileSystems.
const time='(?:[01][0-9]|2[0-3]):[0-5][0-9]';
const patterns={
  WeeklyMaintenanceStartTime:new RegExp('^[1-7]:'+time+'$'),
  DailyAutomaticBackupStartTime:new RegExp('^'+time+'$'),
  AutomaticBackupRetentionDays:/^(?:[0-9]|[1-8][0-9]|90)$/,
  DataCompressionType:/^(?:NONE|LZ4)$/,
};
const backupFields=['DailyAutomaticBackupStartTime','AutomaticBackupRetentionDays'];
export const persistent=configuration=>['PERSISTENT_1','PERSISTENT_2'].includes(configuration?.DeploymentType);

export function lustreSettings(file) {
  const config=file?.LustreConfiguration;
  return file?.FileSystemType==='LUSTRE'&&/^fs-[a-f0-9]{17}$/.test(file.FileSystemId)&&
    (persistent(config)||['SCRATCH_1','SCRATCH_2'].includes(config?.DeploymentType)) ? config : null;
}

export function lustrePatch(config,edits) {
  const changes={},errors=[];
  for (const [name,value] of Object.entries(edits)) {
    if (!Object.hasOwn(patterns,name)||typeof value!=='string'||(backupFields.includes(name)&&!persistent(config))) {
      errors.push(name);
    } else if (value!==String(config[name]??'')) {
      if (!patterns[name].test(value)||value.trim()!==value) errors.push(name);
      else changes[name]=name==='AutomaticBackupRetentionDays'?Number(value):value;
    }
  }
  return {changes,errors};
}

function verify(file,id,expected) {
  const config=lustreSettings(file);
  if (!config||file.FileSystemId!==id||expected&&['DeploymentType',...Object.keys(patterns)].some(key=>config[key]!==expected[key]))
    throw Error('Unconfirmed Lustre settings');
  return file;
}

export async function saveLustreSettings(request,region,file,edits,signal) {
  const id=file.FileSystemId,config=lustreSettings(file);
  if (!config) throw Error('Invalid Lustre file system');
  async function call(operation,input) {
    signal.throwIfAborted();
    const response=await request('/',{method:'POST',signal,redirect:'error',credentials:'same-origin',
      headers:{'Content-Type':'application/x-amz-json-1.1','X-Simulator-Region':region,
        'X-Amz-Target':'AWSSimbaAPIService_v20180301.'+operation},body:JSON.stringify(input)});
    if (!response.ok) throw Error(String(response.status));
    const result=await response.json();
    signal.throwIfAborted();
    return result;
  }
  async function read(expected) {
    const result=await call('DescribeFileSystems',{FileSystemIds:[id]});
    if (!Array.isArray(result?.FileSystems)||result.FileSystems.length!==1||result.NextToken) throw Error('Incomplete FSx response');
    return verify(result.FileSystems[0],id,expected);
  }
  if (!edits) return read();
  const {changes,errors}=lustrePatch(config,edits);
  if (errors.length||!Object.keys(changes).length) throw Error('Invalid Lustre change');
  await read(config);
  const updated=await call('UpdateFileSystem',{FileSystemId:id,LustreConfiguration:changes});
  const expected={...config,...changes};
  verify(updated?.FileSystem,id,expected);
  return read(expected);
}
