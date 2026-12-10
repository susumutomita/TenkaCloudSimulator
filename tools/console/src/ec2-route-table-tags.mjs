import {loadEC2RouteTablePages,readEC2RouteTableReply} from './ec2-route-table-pages.mjs';
import {nativeRouteTableFailure,vpcNativeRouteTablesAvailable} from './ec2-native-route-tables.mjs';

// Standalone tags are offered only for a custom route table of an EC2-managed
// VPC: the server keeps the main table untagged and refuses CloudFormation rows.
const profile='single-native-custom-route-table';
const tableShape=/^rtb-[0-9a-f]{17}$/;
const vpcShape=/^vpc-[0-9a-f]{17}$/;
const regionShape=/^[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+$/;
const ns='http://ec2.amazonaws.com/doc/2016-11-15/';
const bytes=new TextEncoder();
const exact=(value,pattern)=>typeof value==='string'&&pattern.exec(value)?.[0]===value;
const tagLimit='Route table tag limit reached.';
const tagError=()=>{throw Error('Could not verify the saved tags for this route table.');};
const xml=text=>new DOMParser().parseFromString(text,'application/xml');
const scopes=new WeakMap();

export function routeTableTagsAvailable(capabilities,authenticationRequired) {
  const ec2=capabilities?.services?.ec2, operations=ec2?.operations;
  return vpcNativeRouteTablesAvailable(capabilities,authenticationRequired)&&ec2.routeTableTagMutationProfile===profile&&
    Array.isArray(operations)&&['DescribeRouteTables','CreateTags','DeleteTags'].every(id=>operations.includes(id));
}

// The details page shows the editor for a custom table it has read from a
// confirmed EC2-managed VPC; anything else keeps the read-only tag table.
export function routeTableTagTarget(table,owner,main) {
  return main==='no'&&owner?.managedBy==='ec2'&&owner.id===table?.vpc&&exact(table?.id,tableShape)&&!table.mainAssociation?
    Object.freeze({id:table.id,vpc:table.vpc,managedBy:'ec2'}):null;
}

export const validRouteTableTagKey=key=>typeof key==='string'&&key.length>0&&bytes.encode(key).length<=128&&!/^aws:/i.test(key)&&
  !/[\u0000-\u0008\u000b\u000c\u000e-\u001f\ud800-\udfff￾￿]/u.test(key);
export const validRouteTableTagValue=value=>typeof value==='string'&&bytes.encode(value).length<=256&&
  !/[\u0000-\u0008\u000b\u000c\u000e-\u001f\ud800-\udfff￾￿]/u.test(value);

function tagScope(request,region,target) {
  if (typeof request!=='function'||!exact(region,regionShape)||region.length>32||!exact(target?.id,tableShape)||
      !exact(target.vpc,vpcShape)||target.managedBy!=='ec2') tagError();
  return Object.freeze({request,region,id:target.id,vpc:target.vpc});
}

async function readTags(scope,{signal,parse=xml}={}) {
  const {tables}=await loadEC2RouteTablePages(scope.request,scope.region,{signal,exactID:scope.id,parse});
  const table=tables[0];
  // The main association, routes and subnet associations are separate saved
  // rows; the editor only needs this table to stay a custom table of the VPC.
  if (tables.length!==1||table.id!==scope.id||table.vpc!==scope.vpc||table.mainAssociation) tagError();
  const snapshot=Object.freeze({id:table.id,vpc:table.vpc,managedBy:'ec2',tags:Object.freeze(table.tags.map(tag=>Object.freeze({...tag})))});
  scopes.set(snapshot,scope);
  return snapshot;
}

export const loadRouteTableTagSnapshot=async (request,region,target,options)=>readTags(tagScope(request,region,target),options);

async function send(scope,action,params,{signal,parse=xml}={}) {
  signal?.throwIfAborted();
  const response=await scope.request('/',{method:'POST',credentials:'same-origin',redirect:'error',signal,
    headers:{'Content-Type':'application/x-www-form-urlencoded','X-Simulator-Service':'ec2','X-Simulator-Region':scope.region},
    body:new URLSearchParams({Action:action,Version:'2016-11-15',...params})});
  signal?.throwIfAborted();
  if (!response?.ok) throw Error((response?.status??0)+': Route table tag request failed.');
  const document=parse(await readEC2RouteTableReply(response,signal,64*1024)), root=document?.documentElement;
  if (document?.doctype||root?.namespaceURI!==ns||root.localName!==action+'Response') tagError();
  const values=[...root.children];
  if (values.length!==2||!values.some(node=>node.localName==='requestId'&&node.textContent.trim())||
      values.find(node=>node.localName==='return')?.textContent!=='true') tagError();
}

export async function changeRouteTableTag(request,region,target,snapshot,change,options={}) {
  const scope=tagScope(request,region,target), prior=scopes.get(snapshot);
  const {kind,key,value}=change??{};
  if (!prior||Object.keys(scope).some(field=>scope[field]!==prior[field])||!validRouteTableTagKey(key)||
      !(kind==='remove'&&value===undefined||kind==='upsert'&&validRouteTableTagValue(value))) tagError();
  const find=found=>found.tags.find(tag=>tag.key===key)?.value;
  const others=found=>JSON.stringify(found.tags.filter(tag=>tag.key!==key));
  const previous=find(snapshot);
  if (kind==='remove'&&previous===undefined) tagError();
  const fresh=await readTags(scope,options);
  if (find(fresh)!==previous) tagError();
  if (kind==='upsert'&&previous===value) return fresh;
  if (kind==='upsert'&&previous===undefined&&fresh.tags.length>=50) throw Error(tagLimit);
  // A delete always names the last observed exact value, including an empty
  // one, so it never becomes a key-only removal of a newer value.
  await send(scope,kind==='upsert'?'CreateTags':'DeleteTags',
    {'ResourceId.1':scope.id,'Tag.1.Key':key,'Tag.1.Value':kind==='remove'?previous:value},options);
  const saved=await readTags(scope,options);
  if (find(saved)!==(kind==='remove'?undefined:value)||others(saved)!==others(fresh)) tagError();
  return saved;
}

export function routeTableTagFailure(error) {
  if (error?.message===tagLimit) return 'tag-limit';
  return nativeRouteTableFailure(error)==='denied'?'denied':'unconfirmed';
}
