const descriptors = '/_simulator/v1/catalog/gcp';
const endpoint = '/_simulator/providers/gcp/firebaseapphosting/';
const wire = 'v1/projects/{projectsId}/locations/{locationsId}/backends';
const listID = 'projects.locations.backends.list', getID = 'projects.locations.backends.get';
const printableSegment = /^[a-z0-9][a-z0-9-]*$/;
const backendID = /^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$/;
// Keep parent segments opaque, and allow the documented GitRepositoryLink
// ID punctuation. This is resource-name shape only, not a lookup or decode.
const repositoryName = /^projects\/[^\s/?#]+\/locations\/[^\s/?#]+\/connections\/[^\s/?#]+\/gitRepositoryLinks\/[A-Za-z0-9._~%!$&'()*+,;=@-]+$/;
const matched = (value,pattern) => typeof value === 'string' && pattern.exec(value)?.[0]===value;
const object = value => value!==null && typeof value==='object' && !Array.isArray(value);

export function appHostingSourceParent(project,location,api,collection,path) {
  const list=collection?.methods?.list,get=collection?.methods?.get;
  return path===descriptors && matched(project,printableSegment) && matched(location,printableSegment) && location!=='global' &&
    api?.name==='firebaseapphosting' && api.version==='v1' && api.scope==='location' && api.endpoint===endpoint &&
    Array.isArray(api.methods) && api.methods.includes(listID) && api.methods.includes(getID) &&
    collection?.id==='backends' && collection.schema==='Backend' && !collection.parent && !collection.shortName && !collection.implicit &&
    list?.id===listID && list.httpMethod==='GET' && list.path===wire && list.items==='backends' &&
    get?.id===getID && get.httpMethod==='GET' && get.path===wire+'/{backendsId}'
    ? 'projects/'+project+'/locations/'+location : null;
}

// Admit only a real listed regional object, not guessed IDs, foreign
// resources or the next incarnation of a recreated backend with the same name.
export function appHostingSourceIdentity(parent,resource) {
  if (!parent || !object(resource) || typeof resource.name!=='string' || typeof resource.uid!=='string' || !resource.uid) return null;
  const prefix=parent+'/backends/';
  return resource.name.startsWith(prefix) && matched(resource.name.slice(prefix.length),backendID)
    ? {name:resource.name,uid:resource.uid} : null;
}

// The new pane must never own the full backend response or try to interpret
// the saved strings as links, filesystem paths, access or delivery state.
export function savedAppHostingSource(identity,value) {
  if (!identity || !object(value) || value.name!==identity.name || value.uid!==identity.uid) return null;
  if (!Object.hasOwn(value,'codebase')) return {kind:'unset'};
  const source=value.codebase;
  if (!object(source) || !Object.hasOwn(source,'repository') || !matched(source.repository,repositoryName) ||
      Object.hasOwn(source,'rootDirectory') && typeof source.rootDirectory!=='string') return {kind:'malformed'};
  return {kind:'saved',repository:source.repository,
    rootDirectory:Object.hasOwn(source,'rootDirectory') ? source.rootDirectory : null};
}
