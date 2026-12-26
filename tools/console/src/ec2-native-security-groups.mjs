import {parseEC2Error} from './ec2-response.mjs';
import {ec2IPv4Prefix} from './ec2-ipv4-route-prefix.mjs';
import {ec2IPv6Prefix} from './ec2-ipv6-prefix.mjs';
import {vpcSecurityGroupsAvailable} from './ec2-security-groups.mjs';

const ns = 'http://ec2.amazonaws.com/doc/2016-11-15/';
const nativeVPC = /^vpc-[0-9a-f]{17}$/;
const groupID = /^sg-[0-9a-f]{17}$/;
const regionID = /^[a-z]{2}(-[a-z0-9]+)+-[0-9]+$/;
const actions = ['CreateSecurityGroup','DescribeSecurityGroups','DeleteSecurityGroup'];
const ruleActions = Object.freeze({
  ingress:Object.freeze({add:'AuthorizeSecurityGroupIngress',remove:'RevokeSecurityGroupIngress'}),
  egress:Object.freeze({add:'AuthorizeSecurityGroupEgress',remove:'RevokeSecurityGroupEgress'}),
});
const ruleOperations = Object.values(ruleActions).flatMap(Object.values);
const ruleRows = new WeakMap();
const ruleLimit = 60;
const mode = 'detached-config-only';
const bytes = new TextEncoder();
const xml = text => new DOMParser().parseFromString(text, 'application/xml');
const invalid = () => {throw Error('Invalid or incomplete native security group response.');};

export function vpcNativeSecurityGroupsAvailable(capabilities, authenticationRequired) {
  const ec2 = capabilities?.services?.ec2;
  const selectors = ec2?.describeSelectors?.DescribeSecurityGroups;
  return vpcSecurityGroupsAvailable(capabilities,authenticationRequired)
    && Array.isArray(ec2.operations) && actions.every(action=>ec2.operations.includes(action))
    && Array.isArray(ec2.detachedConfigurationOnly) && ec2.detachedConfigurationOnly.includes('native security groups')
    && Array.isArray(selectors) && selectors.includes('vpc-id');
}

export function vpcNativeSecurityGroupRulesAvailable(capabilities, authenticationRequired) {
  const ec2=capabilities?.services?.ec2;
  return vpcNativeSecurityGroupsAvailable(capabilities,authenticationRequired)
    && ec2.detachedSecurityGroupRuleProfile==='all-protocols-and-sources'
    && ec2.detachedSecurityGroupRulesPerDirection===ruleLimit;
}

export function nativeSGTarget(vpc) {
  return vpc?.managedBy === 'ec2' && typeof vpc.id==='string' && nativeVPC.test(vpc.id);
}

function validText(text) {
  return typeof text === 'string' && text.length>=1 && text.length<=255 &&
    [...text].every(c=>/^[A-Za-z0-9]$/.test(c)||' ._-:/()#,@[]+=&;{}!$*'.includes(c));
}

export function nativeSGName(name) {
  if (!validText(name)) return '';
  const trimmed = name.replace(/ +$/,'');
  return trimmed && !/^(default$|sg-)/i.test(trimmed) ? trimmed : '';
}

export function validNativeSGDescription(description) {
  return validText(description);
}

function cleanChildren(node) {
  if (!node || [...(node.childNodes??[])].some(c=>c.nodeType!==1 && (c.nodeType!==3||c.textContent.trim()))) invalid();
  return [...node.children];
}

function fields(node, allowed) {
  const found = new Map();
  for (const child of cleanChildren(node)) {
    const key = child.localName;
    if (child.namespaceURI!==ns || !allowed.includes(key) || found.has(key)) invalid();
    found.set(key,child);
  }
  return found;
}

function leaf(found, key) {
  const node = found.get(key);
  if (!node || node.children.length) invalid();
  return node.textContent;
}

function members(node, max) {
  const rows = cleanChildren(node);
  if (rows.length>max || rows.some(row=>row.namespaceURI!==ns||row.localName!=='item')) invalid();
  return rows;
}

function envelope(document, action, allowed) {
  const root = document?.documentElement;
  if (document?.doctype || root?.localName!==action+'Response' || root.namespaceURI!==ns) invalid();
  const found = fields(root,['requestId',...allowed]);
  if (!leaf(found,'requestId').trim()) invalid();
  return found;
}

function tags(found) {
  if (!found.has('tagSet')) return [];
  const keys = new Set();
  return members(found.get('tagSet'),50).map(item=>{
    const tag = fields(item,['key','value']), key = leaf(tag,'key'), value = leaf(tag,'value');
    if (!key || /^aws:/i.test(key) || keys.has(key) || bytes.encode(key).length>128 || bytes.encode(value).length>256) invalid();
    keys.add(key);
    return {key,value};
  });
}

// The source or destination of a rule: its members in a permission and the value
// that EC2 answers for it.
const ruleSources=[
  {list:'groups',sent:'Groups.1.GroupId',key:'groupId',valid:text=>groupID.test(text)},
  {list:'ipRanges',sent:'IpRanges.1.CidrIp',key:'cidrIp',valid:text=>ec2IPv4Prefix(text)?.masked===text},
  {list:'ipv6Ranges',sent:'Ipv6Ranges.1.CidrIpv6',key:'cidrIpv6',valid:text=>text!==''&&ec2IPv6Prefix(text)===text},
  {list:'prefixListIds',sent:'PrefixListIds.1.PrefixListId',key:'prefixListId',valid:text=>/^pl-[0-9a-f]{17}$/.test(text)},
];
const ruleSource=text=>typeof text==='string'?ruleSources.find(kind=>kind.valid(text)):undefined;
export const nativeSGRuleKey=rule=>[rule.protocol,rule.from,rule.to,rule.source].join(' ');

// nativeSGRule reads one rule. ICMP has its type and code in from and to; a
// protocol without ports has null there.
export function nativeSGRule(rule) {
  const protocol=rule?.protocol??'', description=rule?.description??'', icmp=/^icmp(v6)?$/.test(protocol);
  const ports=icmp||protocol==='tcp'||protocol==='udp';
  const port=raw=>/^(-1|0|[1-9][0-9]{0,4})$/.test(String(raw??''))?Number(raw):NaN;
  const from=ports?port(rule.from):null, to=ports?port(rule.to):null, least=icmp?-1:0, most=icmp?255:65535;
  if (!ruleSource(rule?.source)||description!==''&&!validText(description)
      ||!ports&&!/^(-1|0|[1-9][0-9]?|1[0-9]{2}|2[0-4][0-9]|25[0-5])$/.test(protocol)
      ||ports&&!(from>=least&&from<=most&&to>=least&&to<=most&&(icmp?from!==-1||to===-1:from<=to))) return null;
  return {protocol,from,to,source:rule.source,description};
}

function readRules(node) {
  // An address family has its own limit in each direction.
  const result=members(node,2*ruleLimit).flatMap(item=>{
    const found=fields(item,['ipProtocol','fromPort','toPort',...ruleSources.map(kind=>kind.list)]);
    const port=key=>found.has(key)?leaf(found,key):undefined;
    const rows=ruleSources.flatMap(kind=>!found.has(kind.list)?[]:members(found.get(kind.list),2*ruleLimit).map(source=>{
      const row=fields(source,[kind.key,'description',...(kind.list==='groups'?['userId']:[])]);
      const rule=nativeSGRule({protocol:leaf(found,'ipProtocol'),from:port('fromPort'),to:port('toPort'),source:leaf(row,kind.key),
        description:row.has('description')?leaf(row,'description'):''});
      if (!rule||!kind.valid(rule.source)) invalid();
      return Object.freeze(rule);
    }));
    return rows.length?rows:invalid();
  });
  if (result.length>2*ruleLimit||new Set(result.map(nativeSGRuleKey)).size!==result.length) invalid();
  return Object.freeze(result);
}

export function parseVpcNativeSecurityGroups(document,vpc,{rulesEnabled=false}={}) {
  if (!nativeSGTarget(vpc)) invalid();
  const envelopeFields = envelope(document,'DescribeSecurityGroups',['securityGroupInfo']);
  const ids = new Set(), names = new Set();
  return members(envelopeFields.get('securityGroupInfo'),1000).map(item=>{
    const row = fields(item,['ownerId','groupId','groupName','groupDescription','vpcId','ipPermissions','tagSet',
      'simulatorSecurityGroupMode',...(rulesEnabled?['ipPermissionsEgress']:[])]);
    const id = leaf(row,'groupId'), name = leaf(row,'groupName'), description = leaf(row,'groupDescription');
    const lower = name.toLowerCase();
    if (!groupID.test(id) || ids.has(id) || !name || nativeSGName(name)!==name || names.has(lower) || !validNativeSGDescription(description)
        || leaf(row,'vpcId')!==vpc.id || leaf(row,'ownerId')!=='000000000000' || leaf(row,'simulatorSecurityGroupMode')!==mode) invalid();
    ids.add(id);names.add(lower);
    const group={id,name,description,vpc:vpc.id,mode,tags:tags(row)};
    if (!rulesEnabled) {
      members(row.get('ipPermissions'),0);
      return group;
    }
    return Object.freeze({...group,tags:Object.freeze(group.tags.map(Object.freeze)),ingress:readRules(row.get('ipPermissions')),
      egress:row.has('ipPermissionsEgress')?readRules(row.get('ipPermissionsEgress')):Object.freeze([])});
  });
}

async function send(request,region,action,params,opts) {
  if (typeof region!=='string' || region.length>32 || !regionID.test(region) || !(actions.includes(action)||ruleOperations.includes(action))) invalid();
  const {signal,parse=xml} = opts;
  signal?.throwIfAborted();
  const response = await request('/',{
    method:'POST',redirect:'error',signal,
    headers:{'Content-Type':'application/x-www-form-urlencoded','X-Simulator-Service':'ec2','X-Simulator-Region':region},
    body:new URLSearchParams({Action:action,Version:'2016-11-15',...params}),
  });
  const text = await response.text();
  signal?.throwIfAborted();
  const doc = parse(text);
  if (!response.ok) throw Error((parseEC2Error(doc)?.code??response.status)+': Native security group request refused.');
  return doc;
}

export async function loadVpcNativeSecurityGroups(request,region,vpc,opts={}) {
  if (!nativeSGTarget(vpc)) invalid();
  const document = await send(request,region,'DescribeSecurityGroups',{'Filter.1.Name':'vpc-id','Filter.1.Value.1':vpc.id},opts);
  const rows=parseVpcNativeSecurityGroups(document,vpc,opts);
  if (opts.rulesEnabled===true) for (const row of rows) ruleRows.set(row,{request,region,id:vpc.id,cidr:vpc.cidr});
  return rows;
}

export async function createVpcNativeSecurityGroup(request,region,vpc,{name,description},opts={}) {
  const normalized = nativeSGName(name);
  if (!nativeSGTarget(vpc) || !normalized || !validNativeSGDescription(description)) invalid();
  const doc = await send(request,region,'CreateSecurityGroup',{VpcId:vpc.id,GroupName:normalized,GroupDescription:description},opts);
  const receipt = envelope(doc,'CreateSecurityGroup',['groupId','securityGroupArn','return','tagSet']);
  const id = leaf(receipt,'groupId');
  if (!groupID.test(id) || leaf(receipt,'return')!=='true' || tags(receipt).length ||
      leaf(receipt,'securityGroupArn')!==`arn:aws:ec2:${region}:000000000000:security-group/${id}`) invalid();
  const rows = await loadVpcNativeSecurityGroups(request,region,vpc,opts);
  const created = rows.find(g=>g.id===id && g.name===normalized && g.description===description && g.tags.length===0);
  if (!created) invalid();
  return {created,rows};
}

export async function deleteVpcNativeSecurityGroup(request,region,vpc,group,opts={}) {
  if (!nativeSGTarget(vpc) || group?.vpc!==vpc.id || group?.mode!==mode || !groupID.test(group.id)) invalid();
  const doc = await send(request,region,'DeleteSecurityGroup',{GroupId:group.id},opts);
  const receipt = envelope(doc,'DeleteSecurityGroup',['groupId','return','tagSet']);
  if (leaf(receipt,'return')!=='true' || leaf(receipt,'groupId')!==group.id || tags(receipt).length) invalid();
  const rows = await loadVpcNativeSecurityGroups(request,region,vpc,opts);
  if (rows.some(g=>g.id===group.id)) invalid();
  return {removed:group,rows};
}

export async function changeVpcNativeSecurityGroupRule(request,region,vpc,group,direction,draft,add,opts={}) {
  const scoped=ruleRows.get(group);
  const r=nativeSGRule(draft);
  if ((direction!=='ingress'&&direction!=='egress')||typeof add!=='boolean'||opts.rulesEnabled!==true
      ||!scoped||scoped.request!==request||scoped.region!==region||scoped.id!==vpc.id||scoped.cidr!==vpc.cidr||!r) invalid();
  const same=saved=>nativeSGRuleKey(saved)===nativeSGRuleKey(r);
  const original=group[direction];
  if (original.some(same)===add) invalid();
  const action=ruleActions[direction][add?'add':'remove'];
  const {sent}=ruleSource(r.source), permission='IpPermissions.1.';
  const doc=await send(request,region,action,{GroupId:group.id,[permission+'IpProtocol']:r.protocol,
    ...(r.from===null?{}:{[permission+'FromPort']:r.from,[permission+'ToPort']:r.to}),[permission+sent]:r.source,
    ...(add&&r.description?{[permission+sent.replace(/[^.]+$/,'Description')]:r.description}:{})},opts);
  if (leaf(envelope(doc,action,['return',add?'securityGroupRuleSet':'revokedSecurityGroupRuleSet']),'return')!=='true') invalid();
  const rows=await loadVpcNativeSecurityGroups(request,region,vpc,opts);
  const checked=rows.find(item=>item.id===group.id);
  const expected=add?[...original,r]:original.filter(saved=>!same(saved));
  const peer=direction==='ingress'?'egress':'ingress';
  const text=rules=>JSON.stringify(rules.map(rule=>nativeSGRuleKey(rule)+' '+rule.description).sort());
  const equal=(a,b)=>text(a)===text(b);
  if (!checked||checked.name!==group.name||checked.description!==group.description
      ||!equal(checked[direction],expected)||!equal(checked[peer],group[peer])) invalid();
  return {changed:checked,rows};
}

export function nativeSGFailure(error) {
  const message = error?.message ?? '';
  if (/^(401:|403:|UnauthorizedOperation:|Sign in to continue\.)/.test(message)) return 'denied';
  if (message.startsWith('InvalidGroup.Duplicate:')) return 'duplicate';
  if (message.startsWith('InvalidPermission.Duplicate:')) return 'duplicateRule';
  if (message.startsWith('InvalidPermission.NotFound:')) return 'missingRule';
  if (message.startsWith('RulesPerSecurityGroupLimitExceeded:')) return 'ruleLimit';
  if (message.startsWith('DependencyViolation:')) return 'dependency';
  if (/^(InvalidGroup\.NotFound|InvalidPrefixListID\.NotFound|InvalidParameter):/.test(message)) return 'missingSource';
  return 'unconfirmed';
}
