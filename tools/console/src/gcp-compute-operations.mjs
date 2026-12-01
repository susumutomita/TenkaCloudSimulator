const endpoint='/_simulator/providers/gcp/compute/compute/v1/';
const publicEndpoint='https://www.googleapis.com/compute/v1/';
const projectID=/^[a-z][a-z0-9-]{4,28}[a-z0-9]$/;
const operationName=/^operation-[0-9]{1,19}-[a-f0-9]{16}$/;
const decimalID=/^[1-9][0-9]{0,19}$/;
const rfc3339=/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,9})?(?:Z|[+-]\d{2}:\d{2})$/;
const statuses=new Set(['PENDING','RUNNING','DONE']);
const methods=['globalOperations.list','globalOperations.get'];
const pageSize=20;
const timestamp=value=>typeof value==='string' && rfc3339.test(value) && Number.isFinite(Date.parse(value));
const token=value=>typeof value==='string' && value.length<=2048;

export function hasComputeGlobalOperations(project,api) {
  return typeof project==='string' && projectID.test(project) && api?.name==='compute' && api.version==='v1'
    && api.endpoint===endpoint && Array.isArray(api.methods) && methods.every(method=>api.methods.includes(method));
}

export function computeGlobalOperations(request,project,api) {
  if (!hasComputeGlobalOperations(project,api)) throw Error('Global operations are not available.');
  const localScope='projects/'+encodeURIComponent(project)+'/global/';
  const collection=endpoint+localScope+'operations';
  const targetScope=publicEndpoint+localScope;
  function operation(row) {
    if (!row || typeof row.name!=='string' || !operationName.test(row.name)
        || row.kind!=='compute#operation' || row.selfLink!==targetScope+'operations/'+row.name
        || row.region!==undefined || row.zone!==undefined || typeof row.id!=='string' || !decimalID.test(row.id)
        || typeof row.operationType!=='string' || !/^[a-z][a-zA-Z0-9]{0,127}$/.test(row.operationType)
        || !statuses.has(row.status) || typeof row.targetLink!=='string' || !row.targetLink.startsWith(targetScope)
        || !/^[a-zA-Z][a-zA-Z0-9]*\/[a-zA-Z0-9_-]+$/.test(row.targetLink.slice(targetScope.length))
        || !timestamp(row.insertTime) || (row.startTime!==undefined&&!timestamp(row.startTime))
        || (row.endTime!==undefined&&!timestamp(row.endTime))
        || (row.targetId!==undefined&&(typeof row.targetId!=='string'||!decimalID.test(row.targetId)))) {
      throw Error('Invalid saved Global operation.');
    }
    return {name:row.name,id:row.id,operationType:row.operationType,status:row.status,
      target:row.targetLink.slice(targetScope.length),targetLink:row.targetLink,targetId:row.targetId,
      insertTime:row.insertTime,startTime:row.startTime,endTime:row.endTime};
  }
  async function read(path,signal) {
    signal.throwIfAborted();
    const response=await request(path,{method:'GET',signal,cache:'no-store',credentials:'same-origin',redirect:'error'});
    signal.throwIfAborted();
    if (!response.ok || response.status!==200) throw Error('Global operation read failed.');
    const result=await response.json();
    signal.throwIfAborted();
    return result;
  }
  return {
    async list(pageToken,signal) {
      if (!token(pageToken)) throw Error('Invalid Global operations page token.');
      const query=new URLSearchParams({maxResults:String(pageSize)});
      if (pageToken) query.set('pageToken',pageToken);
      const result=await read(collection+'?'+query,signal);
      if (result?.kind!=='compute#operationList' || !Array.isArray(result.items)||result.items.length>pageSize) {
        throw Error('Invalid Global operation list.');
      }
      const items=result.items.map(operation);
      if (new Set(items.map(item=>item.name)).size!==items.length) throw Error('Repeated operation in Global list.');
      const next=result.nextPageToken;
      if (next!==undefined && (!token(next) || !next || next===pageToken)) throw Error('Invalid next Global operations page token.');
      return {items,nextPageToken:next||''};
    },
    async get(name,signal) {
      if (typeof name!=='string' || !operationName.test(name)) throw Error('Invalid Global operation name.');
      const result=operation(await read(collection+'/'+name,signal));
      if (result.name!==name) throw Error('Unexpected saved Global operation.');
      return result;
    },
  };
}
