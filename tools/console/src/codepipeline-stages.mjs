const object = value => value !== null && typeof value === 'object' && !Array.isArray(value);
const matches = (value,pattern) => typeof value === 'string' && pattern.exec(value)?.[0] === value;
const namePattern = /^[A-Za-z0-9.@_-]{1,100}$/;
const providerPattern = /^[A-Za-z0-9_-]{1,35}$/;
const versionPattern = /^[A-Za-z0-9_-]{1,9}$/;
const categories = new Set(['Source','Build','Deploy','Test','Invoke','Approval','Compute']);

export function codePipelineIdentity(row) {
  if (!object(row) || !matches(row.name,namePattern) || !Number.isSafeInteger(row.version) || row.version<1) return null;
  return {name:row.name,version:row.version};
}

// Only the existing native CodePipeline list -> current declaration pair.
// The catalog's normal signed-in transport and native IAM still own access.
export function codePipelineStagesAvailable(service,resource) {
  const list=resource?.operations?.list, read=resource?.operations?.read;
  return service?.model==='codepipeline' && service.serviceId==='CodePipeline' &&
    service.protocol==='json' && service.jsonVersion==='1.1' && service.targetPrefix==='CodePipeline_20150709' &&
    service.iamPrefix==='codepipeline' && !service.global &&
    Array.isArray(service.operations) && ['GetPipeline','ListPipelines'].every(op=>service.operations.includes(op)) &&
    resource?.kind==='pipeline' && resource.nameWire==='name' && !resource.parent &&
    list?.name==='ListPipelines' && list.method==='POST' && list.uri==='/' &&
    list.items==='pipelines' && list.itemName==='name' &&
    read?.name==='GetPipeline' && read.method==='POST' && read.uri==='/' &&
    read.wrapper==='pipeline' && read.lookup==='name' && read.lookupKey==='name' && !read.parent && !read.fixed;
}

// This is deliberately not a pipeline graph or evaluator. Preserve storage
// order and explicit runOrder, and project no commands, environment,
// provider configuration, credentials, artifacts or execution status.
export function codePipelineStages(pipeline,selected) {
  const identity=codePipelineIdentity(selected);
  if (!object(pipeline) || !identity || pipeline.name!==identity.name || pipeline.version!==identity.version ||
      !Array.isArray(pipeline.stages) || pipeline.stages.length<2) return null;
  const rows=[], stageNames=new Set();
  for (const [index,stage] of pipeline.stages.entries()) {
    if (!object(stage) || !matches(stage.name,namePattern) || stageNames.has(stage.name) ||
        !Array.isArray(stage.actions) || !stage.actions.length) return null;
    stageNames.add(stage.name);
    const actions=[], actionNames=new Set();
    for (const action of stage.actions) {
      const type=action?.actionTypeId;
      if (!object(action) || !matches(action.name,namePattern) || actionNames.has(action.name) ||
          !object(type) || type.owner!=='AWS' || !categories.has(type.category) ||
          (index===0)!==(type.category==='Source') ||
          !matches(type.provider,providerPattern) || !matches(type.version,versionPattern)) return null;
      const hasRunOrder = Object.hasOwn(action,'runOrder');
      const runOrder = hasRunOrder ? action.runOrder : null;
      if (hasRunOrder && (!Number.isSafeInteger(runOrder) || runOrder<1 || runOrder>999)) return null;
      actionNames.add(action.name);
      actions.push({name:action.name,category:type.category,provider:type.provider,runOrder});
    }
    rows.push({name:stage.name,actions});
  }
  return rows;
}
