import {parseEC2Error} from './ec2-response.mjs';
import {loadVpcNativeSecurityGroups,nativeSGFailure,vpcNativeSecurityGroupsAvailable} from './ec2-native-security-groups.mjs';

// Standalone tags are offered only for an EC2-managed security group of an
// EC2-managed VPC: the server refuses CloudFormation-owned groups.
const profile='single-native-security-group';
const groupShape=/^sg-[0-9a-f]{17}$/;
const vpcShape=/^vpc-[0-9a-f]{17}$/;
const regionShape=/^[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+$/;
const ns='http://ec2.amazonaws.com/doc/2016-11-15/';
const replyLimit=64*1024;
const bytes=new TextEncoder();
const exact=(value,pattern)=>typeof value==='string'&&pattern.exec(value)?.[0]===value;
const tagLimit='Security group tag limit reached.';
const tagError=()=>{throw Error('Could not verify the saved tags for this security group.');};
const xml=text=>new DOMParser().parseFromString(text,'application/xml');
const scopes=new WeakMap();

export function securityGroupTagsAvailable(capabilities,authenticationRequired) {
  const ec2=capabilities?.services?.ec2, operations=ec2?.operations;
  return vpcNativeSecurityGroupsAvailable(capabilities,authenticationRequired)&&ec2.securityGroupTagMutationProfile===profile&&
    Array.isArray(operations)&&['DescribeSecurityGroups','CreateTags','DeleteTags'].every(id=>operations.includes(id));
}

// The Security groups page shows the editor for a group it has read from an
// EC2-managed VPC. rulesEnabled must match the page's read so the same rows parse.
export function securityGroupTagTarget(group,vpc,rulesEnabled) {
  return vpc?.managedBy==='ec2'&&exact(vpc.id,vpcShape)&&typeof vpc.cidr==='string'&&group?.vpc===vpc.id&&
    exact(group.id,groupShape)&&typeof rulesEnabled==='boolean'?
    Object.freeze({id:group.id,vpc:vpc.id,cidr:vpc.cidr,managedBy:'ec2',rulesEnabled}):null;
}

function tagScope(request,region,target) {
  if (typeof request!=='function'||!exact(region,regionShape)||region.length>32||!exact(target?.id,groupShape)||
      !exact(target.vpc,vpcShape)||typeof target.cidr!=='string'||target.managedBy!=='ec2'||
      typeof target.rulesEnabled!=='boolean') tagError();
  return Object.freeze({request,region,id:target.id,vpc:target.vpc,cidr:target.cidr,rulesEnabled:target.rulesEnabled});
}

async function readTags(scope,{signal,parse=xml}={}) {
  const rows=await loadVpcNativeSecurityGroups(scope.request,scope.region,{id:scope.vpc,managedBy:'ec2',cidr:scope.cidr},
    {signal,parse,rulesEnabled:scope.rulesEnabled});
  const group=rows.find(row=>row.id===scope.id);
  if (!group||group.vpc!==scope.vpc) tagError();
  // Name, description and rules are separate saved rows; a tag change must
  // leave them as they were.
  const frame=JSON.stringify({name:group.name,description:group.description,ingress:group.ingress??null,egress:group.egress??null});
  const snapshot=Object.freeze({id:group.id,vpc:group.vpc,managedBy:'ec2',
    tags:Object.freeze(group.tags.map(tag=>Object.freeze({...tag})))});
  scopes.set(snapshot,{scope,frame});
  return snapshot;
}

export const loadSecurityGroupTagSnapshot=async (request,region,target,options)=>readTags(tagScope(request,region,target),options);

async function send(scope,action,params,{signal,parse=xml}={}) {
  signal?.throwIfAborted();
  const response=await scope.request('/',{method:'POST',credentials:'same-origin',redirect:'error',signal,
    headers:{'Content-Type':'application/x-www-form-urlencoded','X-Simulator-Service':'ec2','X-Simulator-Region':scope.region},
    body:new URLSearchParams({Action:action,Version:'2016-11-15',...params})});
  const text=await response.text();
  signal?.throwIfAborted();
  if (bytes.encode(text).length>replyLimit) tagError();
  const document=parse(text), root=document?.documentElement;
  if (!response.ok) throw Error((parseEC2Error(document)?.code??response.status)+': Security group tag request refused.');
  if (document?.doctype||root?.namespaceURI!==ns||root.localName!==action+'Response') tagError();
  const values=[...root.children];
  if (values.length!==2||!values.some(node=>node.localName==='requestId'&&node.textContent.trim())||
      values.find(node=>node.localName==='return')?.textContent!=='true') tagError();
}

export async function changeSecurityGroupTag(request,region,target,snapshot,change,options={}) {
  const scope=tagScope(request,region,target), prior=scopes.get(snapshot);
  const {kind,key,value}=change??{};
  if (!prior||Object.keys(scope).some(field=>scope[field]!==prior.scope[field])||!validSecurityGroupTagKey(key)||
      !(kind==='remove'&&value===undefined||kind==='upsert'&&validSecurityGroupTagValue(value))) tagError();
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
  if (find(saved)!==(kind==='remove'?undefined:value)||others(saved)!==others(fresh)||
      scopes.get(saved).frame!==scopes.get(fresh).frame) tagError();
  return saved;
}

export const validSecurityGroupTagKey=key=>typeof key==='string'&&key.length>0&&bytes.encode(key).length<=128&&!/^aws:/i.test(key)&&
  !/[\u0000-\u0008\u000b\u000c\u000e-\u001f\ud800-\udfff￾￿]/u.test(key);
export const validSecurityGroupTagValue=value=>typeof value==='string'&&bytes.encode(value).length<=256&&
  !/[\u0000-\u0008\u000b\u000c\u000e-\u001f\ud800-\udfff￾￿]/u.test(value);

export function securityGroupTagFailure(error) {
  if (error?.message===tagLimit) return 'tag-limit';
  return nativeSGFailure(error)==='denied'?'denied':'unconfirmed';
}
