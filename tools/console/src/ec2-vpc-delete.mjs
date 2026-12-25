import {deleteVpcNativeSubnet,loadVpcSubnets} from './ec2-native-subnets.mjs';
import {changeVpcNativeIPv4Route,deleteVpcNativeRouteTable,disassociateVpcRouteSubnet,loadVpcNativeRouteTables,
  nativeRouteTableTarget} from './ec2-native-route-tables.mjs';
import {deleteVpcNetworkACL,loadVpcNetworkACLs} from './ec2-network-acls.mjs';
import {deleteVpcNativeSecurityGroup,loadVpcNativeSecurityGroups} from './ec2-native-security-groups.mjs';
import {changeInternetGatewayAttachment,deleteInternetGateway,describeInternetGateways} from './ec2-internet-gateways.mjs';
import {readEC2RouteTableReply} from './ec2-route-table-pages.mjs';
import {parseXML} from './catalog-query.mjs';
import {elbClient} from './elb.mjs';

// The AWS VPC console reviews and removes the VPC's own components before
// DeleteVpc. Here the console does that with the ordinary per-resource EC2
// writes and readbacks; DeleteVpc itself never cascades. A component that the
// console cannot read, or that another owner manages, is never removed here.
export const vpcDeleteOrder=Object.freeze(['route','association','route-table','internet-gateway','security-group','network-acl','subnet']);
const loadBalancerPages=50;
// What else keeps DeleteSubnet or DeleteVpc from working and is not removed
// here: one entry is one EC2 list, read with its filter for the VPC, or with none
// where EC2 has no such filter and each item names its VPC. Each
// resource in it blocks the deletion, and so does a list that cannot be read.
// Without permission for the list the deletion stays possible, as DeleteVpc
// needs none for it: the review then names the list, in plan.unchecked.
export const vpcAttachmentReads=Object.freeze([
  {kind:'vpn-gateway',list:'vpn-gateways',action:'DescribeVpnGateways',filter:'attachment.vpc-id',set:'vpnGatewaySet',id:'vpnGatewayId'},
  {kind:'transit-gateway-attachment',list:'transit-gateway-attachments',action:'DescribeTransitGatewayVpcAttachments',filter:'vpc-id',
    set:'transitGatewayVpcAttachments',id:'transitGatewayAttachmentId'},
  {kind:'vpc-endpoint',list:'vpc-endpoints',action:'DescribeVpcEndpoints',filter:'vpc-id',set:'vpcEndpointSet',id:'vpcEndpointId'},
  {kind:'nat-gateway',list:'nat-gateways',action:'DescribeNatGateways',filter:'vpc-id',set:'natGatewaySet',id:'natGatewayId'},
  {kind:'network-interface',list:'network-interfaces',action:'DescribeNetworkInterfaces',filter:'vpc-id',set:'networkInterfaceSet',id:'networkInterfaceId'},
  {kind:'egress-only-internet-gateway',list:'egress-only-internet-gateways',action:'DescribeEgressOnlyInternetGateways',
    set:'egressOnlyInternetGatewaySet',id:'egressOnlyInternetGatewayId'},
].map(Object.freeze));
const attachmentPages=50;
const attachmentID=/^[a-z]+(?:-[a-z]+)*-[0-9a-f]{17}$/;
const changed=()=>{throw Error('VpcChanged: The VPC changed after it was reviewed.');};

const realDeps={loadVpcSubnets,deleteVpcNativeSubnet,loadVpcNativeRouteTables,changeVpcNativeIPv4Route,disassociateVpcRouteSubnet,
  deleteVpcNativeRouteTable,loadVpcNetworkACLs,deleteVpcNetworkACL,loadVpcNativeSecurityGroups,deleteVpcNativeSecurityGroup,
  describeInternetGateways,changeInternetGatewayAttachment,deleteInternetGateway,listVpcAttachments,
  listLoadBalancers:(request,region,marker,signal)=>elbClient(request,region).list('',marker,signal)};

// Cascade only when every component kind DeleteVpc counts can be listed and
// removed in this console. Otherwise the dialog keeps the plain DeleteVpc.
export function vpcDeleteAccess(props) {
  const access=Object.freeze({subnets:props.subnets===true,publicIPv4:props.publicIPv4===true,
    groups:props.groups===true,groupRules:props.groupRules===true,acls:props.acls===true,
    routeTables:props.routeTables===true,associations:props.associations===true,
    routeLimit:Number.isInteger(props.routeLimit)?props.routeLimit:0,gateways:props.gateways===true,
    loadBalancers:props.loadBalancers===true});
  const missing=[['subnets','subnets'],['routeTables','route-tables'],['gateways','internet-gateways'],
    ['groups','security-groups'],['acls','network-acls'],['loadBalancers','load-balancers']]
    .filter(([key])=>!access[key]).map(([,kind])=>kind);
  return Object.freeze({...access,cascade:missing.length===0,missing:Object.freeze(missing)});
}

const routeOptions=(access,signal)=>({associations:access.associations,routeLimit:access.routeLimit,signal});
// The routes that DeleteRoute removes: to the internet gateway, to a virtual
// private or transit gateway that is no longer attached (blackhole), and to a
// firewall endpoint.
const routesOf=table=>[...table.routes??[],...table.gatewayRoutes??[]];
const groupOptions=(access,signal)=>({signal,rulesEnabled:access.groupRules});
const subnetOptions=(access,signal)=>({signal,publicIPv4:access.publicIPv4});

async function listLoadBalancers(deps,request,region,signal) {
  const rows=[];
  let marker='';
  for (let page=0;page<loadBalancerPages;page++) {
    const result=await deps.listLoadBalancers(request,region,marker,signal);
    rows.push(...result.rows);
    if (!result.next) return rows;
    if (result.next===marker) break;
    marker=result.next;
  }
  throw Error('The load balancer list could not be read completely.');
}

export async function listVpcAttachments(request,region,vpc,{action,filter,set,id},signal) {
  const rows=[];
  let next='';
  for (let page=0;page<attachmentPages;page++) {
    const response=await request('/',{method:'POST',credentials:'same-origin',redirect:'error',signal,
      headers:{'Content-Type':'application/x-www-form-urlencoded','X-Simulator-Service':'ec2','X-Simulator-Region':region},
      body:new URLSearchParams({Action:action,Version:'2016-11-15',...(filter?{'Filter.1.Name':filter,'Filter.1.Value.1':vpc.id}:{}),...(next?{NextToken:next}:{})})});
    signal?.throwIfAborted();
    if (!response?.ok) throw Error((response?.status??0)+': '+action+' failed.');
    const root=parseXML(await readEC2RouteTableReply(response,signal)),member=(node,name)=>node.children.find(child=>child.name===name);
    const items=member(root,set)?.children;
    if (root.name!==action+'Response'||!items) throw Error('Invalid '+action+' response.');
    for (const item of items) {
      const found=member(item,id)?.text??'';
      if (!attachmentID.test(found)) throw Error('Invalid '+action+' response.');
      if (!filter&&!member(item,'attachmentSet')?.children.some(attachment=>member(attachment,'vpcId')?.text===vpc.id)) continue;
      // The interface of a NAT gateway goes with the gateway.
      if (member(item,'requesterManaged')?.text==='true') continue;
      rows.push({id:found});
    }
    const token=member(root,'nextToken')?.text??'';
    if (!token) return rows;
    if (token===next) break;
    next=token;
  }
  throw Error('The '+action+' list could not be read completely.');
}

async function attempt(signal,read) {
  try {return {rows:await read()};}
  catch (error) {
    if (signal?.aborted) throw error;
    return {error};
  }
}

// One review: every listed item is an EC2-managed component of this VPC. A
// read that fails, a load balancer placement, an attached gateway of
// vpcAttachmentReads and a component managed by CloudFormation are blockers, so
// nothing is removed until they are resolved.
export async function planVpcDeletion(request,region,vpc,access,{signal,deps=realDeps}={}) {
  if (!nativeRouteTableTarget(vpc)||!access?.cascade) throw Error('This VPC cannot be reviewed for deletion here.');
  const [subnets,tables,gateways,groups,acls,balancers,...attachments]=await Promise.all([
    attempt(signal,()=>deps.loadVpcSubnets(request,region,vpc,subnetOptions(access,signal))),
    attempt(signal,()=>deps.loadVpcNativeRouteTables(request,region,vpc,routeOptions(access,signal))),
    attempt(signal,()=>deps.describeInternetGateways(request,region,signal)),
    attempt(signal,()=>deps.loadVpcNativeSecurityGroups(request,region,vpc,groupOptions(access,signal))),
    attempt(signal,()=>deps.loadVpcNetworkACLs(request,region,vpc,{signal})),
    attempt(signal,()=>listLoadBalancers(deps,request,region,signal)),
    ...vpcAttachmentReads.map(kind=>attempt(signal,()=>deps.listVpcAttachments(request,region,vpc,kind,signal))),
  ]);
  signal?.throwIfAborted();
  const items=[],blockers=[],unreadable=[],unchecked=[];
  const read=(kind,result)=>{
    if (result.error) unreadable.push(kind);
    return result.rows??[];
  };
  for (const table of read('route-tables',tables)) {
    for (const route of routesOf(table)) items.push({kind:'route',id:table.id+'|'+route.cidr,table:table.id,cidr:route.cidr,gateway:route.gateway});
  }
  for (const table of tables.rows??[]) {
    for (const association of table.associations??[]) items.push({kind:'association',id:association.id,table:table.id,subnet:association.subnet});
  }
  for (const table of tables.rows??[]) {
    if (!table.mainAssociation) items.push({kind:'route-table',id:table.id,name:table.name});
    for (const association of table.gatewayAssociations??[]) blockers.push({kind:'gateway-association',id:association.id,name:'',reason:'attached'});
  }
  for (const gateway of read('internet-gateways',gateways).filter(row=>row.vpc===vpc.id)) {
    if (gateway.managedBy==='ec2') items.push({kind:'internet-gateway',id:gateway.id,name:gateway.name});
    else blockers.push({kind:'internet-gateway',id:gateway.id,name:gateway.name,reason:'cloudformation'});
  }
  const groupRows=read('security-groups',groups),subnetRows=read('subnets',subnets);
  for (const group of groupRows) items.push({kind:'security-group',id:group.id,name:group.name});
  for (const acl of read('network-acls',acls)) items.push({kind:'network-acl',id:acl.id,name:acl.name});
  for (const subnet of subnetRows) items.push({kind:'subnet',id:subnet.id,cidr:subnet.cidr,az:subnet.az});
  const groupIDs=new Set(groupRows.map(row=>row.id)),subnetIDs=new Set(subnetRows.map(row=>row.id));
  for (const lb of read('load-balancers',balancers)) {
    if (lb.vpc===vpc.id||lb.subnets.some(row=>subnetIDs.has(row.id))||lb.groups.some(id=>groupIDs.has(id))) {
      blockers.push({kind:'load-balancer',id:lb.name,name:lb.name,reason:'placement'});
    }
  }
  vpcAttachmentReads.forEach(({kind,list},at)=>{
    if (attachments[at].error&&vpcDeletionFailure(attachments[at].error)==='denied') unchecked.push(list);
    else for (const row of read(list,attachments[at])) blockers.push({kind,id:row.id,name:'',reason:'attached'});
  });
  items.sort((a,b)=>vpcDeleteOrder.indexOf(a.kind)-vpcDeleteOrder.indexOf(b.kind));
  return Object.freeze({vpc:Object.freeze({id:vpc.id,cidr:vpc.cidr,managedBy:vpc.managedBy,name:vpc.name??'',...(vpc.blocks?{blocks:vpc.blocks}:{})}),
    items:Object.freeze(items.map(Object.freeze)),blockers:Object.freeze(blockers.map(Object.freeze)),
    unreadable:Object.freeze(unreadable),unchecked:Object.freeze(unchecked)});
}

export const vpcDeleteReady=plan=>!!plan&&!plan.blockers.length&&!plan.unreadable.length;

const key=item=>item.kind+':'+item.id;
const signature=plan=>JSON.stringify([plan.items.map(key),plan.blockers.map(key),plan.unreadable,plan.unchecked]);
const sameIDs=(rows,expected)=>JSON.stringify(rows.map(row=>row.id).sort())===JSON.stringify([...expected].sort());

// detached names an internet gateway that this run confirmed as detached
// from the VPC but did not confirm as deleted. The next review lists only
// attached gateways, so the page names it with vpcDeletionOrphanedGateway.
export class VpcDeletionStopped extends Error {
  constructor(cause,{deleted,remaining,failed,plan,detached=null}) {
    super(cause?.message??'VPC deletion stopped.');
    Object.assign(this,{cause,deleted:Object.freeze(deleted),remaining:Object.freeze(remaining),failed,plan,detached});
  }
}

// Read again just before the first write: a change since the review stops
// here with no write. Each phase reads its own kind and must find exactly
// the reviewed rows that are still pending, so a component created during
// the run is never removed. The first failure stops the run with the list
// of what was removed and what remains; it is never reported as done.
export async function executeVpcDeletion(request,region,reviewed,access,{signal,deleteVpc,onStep=()=>{},deps=realDeps}={}) {
  if (!vpcDeleteReady(reviewed)||typeof deleteVpc!=='function') throw Error('Review the VPC before deleting it.');
  const vpc=reviewed.vpc,plan=await planVpcDeletion(request,region,vpc,access,{signal,deps});
  if (signature(plan)!==signature(reviewed)) {
    throw new VpcDeletionStopped(Error('VpcChanged: The VPC changed after it was reviewed.'),
      {deleted:[],remaining:plan.items,failed:null,plan});
  }
  const pending=new Map(plan.items.map(item=>[key(item),item])),deleted=[];
  const of=kind=>plan.items.filter(item=>item.kind===kind&&pending.has(key(item)));
  let current=null,detachedGateway=null;
  const step=async(item,write)=>{
    if (!item) changed();
    current=item;
    onStep({item,done:deleted.length,total:plan.items.length+1});
    await write();
    pending.delete(key(item));deleted.push(item);current=null;
  };
  try {
    const rtOptions=routeOptions(access,signal);
    if (of('route').length||of('association').length||of('route-table').length) {
      let tables=await deps.loadVpcNativeRouteTables(request,region,vpc,rtOptions);
      for (let table of tables) {
        while (routesOf(table).length) {
          const route=routesOf(table)[0],item=pending.get('route:'+table.id+'|'+route.cidr);
          if (!item) changed();
          await step(item,async()=>{table=await deps.changeVpcNativeIPv4Route(request,region,vpc,table,route,route.cidr,false,rtOptions);});
        }
      }
      // A reviewed route that is already gone is a change, not a success.
      if (of('route').length) changed();
      tables=await deps.loadVpcNativeRouteTables(request,region,vpc,rtOptions);
      for (const original of tables) {
        let table=original;
        while (table.associations?.length) {
          const association=table.associations[0],item=pending.get('association:'+association.id);
          if (!item) changed();
          await step(item,async()=>{
            const {rows}=await deps.disassociateVpcRouteSubnet(request,region,vpc,table,association,rtOptions);
            table=rows.find(row=>row.id===original.id);
            if (!table) changed();
          });
        }
      }
      if (of('association').length) changed();
      tables=await deps.loadVpcNativeRouteTables(request,region,vpc,rtOptions);
      if (!sameIDs(tables.filter(row=>!row.mainAssociation),of('route-table').map(item=>item.id))) changed();
      for (const table of tables.filter(row=>!row.mainAssociation)) {
        if (routesOf(table).length||table.associations?.length) changed();
        await step(pending.get('route-table:'+table.id),()=>deps.deleteVpcNativeRouteTable(request,region,vpc,table,rtOptions));
      }
    }
    for (const item of of('internet-gateway')) {
      const gateway=(await deps.describeInternetGateways(request,region,signal)).find(row=>row.vpc===vpc.id);
      if (gateway?.id!==item.id||gateway.managedBy!=='ec2') changed();
      await step(item,async()=>{
        const {rows}=await deps.changeInternetGatewayAttachment(request,region,gateway,vpc.id,false,signal);
        const detached=rows.find(row=>row.id===gateway.id);
        if (!detached||detached.vpc) changed();
        detachedGateway=item;
        await deps.deleteInternetGateway(request,region,detached,signal);
        detachedGateway=null;
      });
    }
    const phases=[
      ['security-group',()=>deps.loadVpcNativeSecurityGroups(request,region,vpc,groupOptions(access,signal)),
        row=>deps.deleteVpcNativeSecurityGroup(request,region,vpc,row,groupOptions(access,signal))],
      ['network-acl',()=>deps.loadVpcNetworkACLs(request,region,vpc,{signal}),
        row=>deps.deleteVpcNetworkACL(request,region,vpc,row,{signal})],
      ['subnet',()=>deps.loadVpcSubnets(request,region,vpc,subnetOptions(access,signal)),
        row=>deps.deleteVpcNativeSubnet(request,region,vpc,row,subnetOptions(access,signal))],
    ];
    for (const [kind,load,remove] of phases) {
      const expected=of(kind);
      if (!expected.length) continue;
      const rows=await load();
      if (!sameIDs(rows,expected.map(item=>item.id))) changed();
      for (const row of rows) await step(pending.get(kind+':'+row.id),()=>remove(row));
    }
    const vpcItem={kind:'vpc',id:vpc.id,name:vpc.name};
    current=vpcItem;
    onStep({item:vpcItem,done:deleted.length,total:plan.items.length+1});
    await deleteVpc();
    return Object.freeze({deleted:Object.freeze(deleted),plan});
  } catch (error) {
    throw new VpcDeletionStopped(error,{deleted,remaining:[...pending.values()],failed:current,plan,detached:detachedGateway});
  }
}

// The gateway a stopped run may have left outside this VPC, detached and not
// confirmed as deleted. The run knows it when the detach was confirmed. When
// the detach itself was not confirmed, the review read after the stop tells:
// a gateway the run stopped at that this VPC no longer lists is no longer
// attached. A gateway list that could not be read tells nothing.
export function vpcDeletionOrphanedGateway(stopped,plan) {
  if (stopped?.detached) return stopped.detached;
  const failed=stopped?.failed;
  if (failed?.kind!=='internet-gateway'||!plan||plan.unreadable.includes('internet-gateways')) return null;
  return [...plan.items,...plan.blockers].some(item=>item.kind==='internet-gateway'&&item.id===failed.id)?null:failed;
}

export function vpcDeletionFailure(error) {
  const message=error?.cause?.message??error?.message??'';
  if (/^VpcChanged:/.test(message)) return 'changed';
  if (/^(401|403|UnauthorizedOperation|AccessDenied(?:Exception)?)(?=:|$)/.test(message)||message==='Sign in to continue.') return 'denied';
  if (/^DependencyViolation(?=:|$)/.test(message)) return 'dependency';
  return 'unconfirmed';
}
