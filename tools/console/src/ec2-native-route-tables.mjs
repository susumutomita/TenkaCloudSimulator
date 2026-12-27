import {loadEC2RouteTablePages,readEC2RouteTableReply} from './ec2-route-table-pages.mjs';
import {loadVpcSubnets} from './ec2-native-subnets.mjs';
import {parseEC2RouteTableWireRow,routeTableOfBlock} from './ec2-response.mjs';
import {vpcRouteTablesAvailable} from './ec2-route-tables.mjs';
import {describeInternetGateways,internetGatewaysAvailable} from './ec2-internet-gateways.mjs';
import {ipv4DefaultRoute,nativeIPv4RouteDestination,nativeIPv4RouteLimit} from './ec2-ipv4-route-prefix.mjs';

const ns='http://ec2.amazonaws.com/doc/2016-11-15/';
const actions=['DescribeRouteTables','CreateRouteTable','DeleteRouteTable'];
const associationActions=['DescribeRouteTables','DescribeSubnets','AssociateRouteTable','DisassociateRouteTable'];
const replaceAction='ReplaceRouteTableAssociation';
const routeActions=['DescribeRouteTables','DescribeInternetGateways','CreateRoute','DeleteRoute'];
const vpcID=/^vpc-[0-9a-f]{17}$/;
const subnetID=/^subnet-[0-9a-f]{17}$/;
const associationID=/^rtbassoc-[0-9a-f]{17}$/;
const regionID=/^[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+$/;
const tokenShape=/^[ -~]{1,64}$/;
const bytes=new TextEncoder();
const invalid=()=>{throw Error('Invalid or incomplete detached route table response.');};
const xml=text=>new DOMParser().parseFromString(text,'application/xml');
const shape=(value,pattern)=>typeof value==='string'&&pattern.exec(value)?.[0]===value;
// A delete target is a frozen row from a validated native read in this
// transport/identity, region and VPC, not an ID copied from another view.
const rowScopes=new WeakMap(), subnetScopes=new WeakMap(), gatewayScopes=new WeakMap();
const includesAll=(actual,expected)=>Array.isArray(actual)&&expected.every(value=>actual.includes(value));
const exactActions=(actual,expected)=>actual?.length===expected.length&&includesAll(actual,expected);
const associationEnabled=ec2=>exactActions(ec2?.routeTableAssociationLifecycle,associationActions)&&includesAll(ec2?.operations,associationActions);

export function vpcNativeRouteTablesAvailable(capabilities,authenticationRequired) {
  const ec2=capabilities?.services?.ec2;
  return vpcRouteTablesAvailable(capabilities,authenticationRequired) &&
    includesAll(ec2.operations,actions) && exactActions(ec2.routeTableLifecycle,actions) &&
    (associationEnabled(ec2)||includesAll(ec2.detachedConfigurationOnly,['native route tables']));
}

export function vpcNativeRouteTableAssociationsAvailable(capabilities,authenticationRequired) {
  return vpcNativeRouteTablesAvailable(capabilities,authenticationRequired)&&associationEnabled(capabilities.services.ec2);
}

export function vpcNativeRouteTableReplacementAvailable(capabilities,authenticationRequired) {
  const ec2=capabilities?.services?.ec2;
  return vpcNativeRouteTableAssociationsAvailable(capabilities,authenticationRequired)&&
    ec2.routeTableAssociationReplacement===replaceAction&&includesAll(ec2.operations,[replaceAction]);
}

export function vpcNativeIPv4RoutesLimit(capabilities,authenticationRequired) {
  const ec2=capabilities?.services?.ec2;
  if(!vpcNativeRouteTablesAvailable(capabilities,authenticationRequired)||!internetGatewaysAvailable(capabilities,authenticationRequired)||
    !exactActions(ec2.defaultRouteLifecycle,routeActions)||!includesAll(ec2.operations,routeActions))return 0;
  return ec2.ipv4RoutesPerTable===nativeIPv4RouteLimit?nativeIPv4RouteLimit:ec2.ipv4RoutesPerTable===undefined?1:0;
}

export function nativeRouteTableTarget(vpc) {
  return vpc?.managedBy==='ec2'&&shape(vpc.id,vpcID);
}

export function validNativeRouteTableName(name) {
  return typeof name==='string' && bytes.encode(name).length<=256 &&
    !/[\u0000-\u0008\u000b\u000c\u000e-\u001f\ud800-\udfff\ufffe\uffff]/u.test(name);
}

function children(node) {
  if (!node || [...(node.childNodes??[])].some(n=>n.nodeType!==1&&(n.nodeType!==3||n.textContent.trim()))) invalid();
  const elements=[...node.children];
  if (elements.some(n=>n.namespaceURI!==ns)) invalid();
  return elements;
}
function fields(node,allowed) {
  const result=new Map();
  for (const member of children(node)) {
    if (!allowed.includes(member.localName) || result.has(member.localName)) invalid();
    result.set(member.localName,member);
  }
  return result;
}
function leaf(node) {
  if (!node || node.children.length || [...(node.childNodes??[])].some(n=>n.nodeType!==3&&n.nodeType!==4)) invalid();
  return node.textContent;
}
function envelope(document,action,members) {
  const root=document?.documentElement;
  if (document?.doctype || root?.namespaceURI!==ns || root.localName!==action+'Response') invalid();
  const result=fields(root,['requestId',...members]);
  if (!leaf(result.get('requestId')).trim()) invalid();
  return result;
}

async function send(request,region,vpc,action,params,{signal,parse=xml,maxBytes}) {
  signal?.throwIfAborted();
  if (!nativeRouteTableTarget(vpc) || !shape(region,regionID) || region.length>32) invalid();
  const response=await request('/',{method:'POST',credentials:'same-origin',redirect:'error',signal,
    headers:{'Content-Type':'application/x-www-form-urlencoded','X-Simulator-Service':'ec2','X-Simulator-Region':region},
    body:new URLSearchParams({Action:action,Version:'2016-11-15',...params})});
  signal?.throwIfAborted();
  if (!response?.ok) throw Error((response?.status??0)+': Route table request failed.');
  return parse(await readEC2RouteTableReply(response,signal,maxBytes));
}

async function snapshot(request,region,vpc,options) {
  if (!nativeRouteTableTarget(vpc)) invalid();
  const {tables,regionalIDs,regionalAssociations,regionalSubnets}=await loadEC2RouteTablePages(request,region,options);
  const saved=tables.filter(table=>table.vpc===vpc.id).map(table=>routeTableOfBlock(table,vpc.cidr)), associations=options.associations===true;
  if (options.exactID&&saved.length!==1) invalid();
  const routeLimit=options.routeLimit??0;
  if (![0,1,nativeIPv4RouteLimit].includes(routeLimit)) invalid();
  const binding={request,region,vpc:vpc.id,cidr:vpc.cidr,associations,routeLimit,regionalSubnets,
    main:saved.find(item=>item.mainAssociation),tableIDs:new Set(saved.map(item=>item.id)),
    replaceRoute:options.replaceRoute===true,replacement:associations&&options.replacement===true,complete:!options.exactID&&!options.selectedSubnet};
  const rows=saved.map(item=>{
    if (item.localRoute&&item.localRoute.cidr!==vpc.cidr||
        item.routes.length>routeLimit||item.routes.some(route=>!nativeIPv4RouteDestination(route.cidr,vpc.cidr)||
        routeLimit===1&&route.cidr!==ipv4DefaultRoute)||!associations&&item.associations.length||
        item.tags.some(tag=>!validNativeRouteTableName(tag.value))) invalid();
    const row=Object.freeze({id:item.id,vpc:item.vpc,name:item.tags.find(tag=>tag.key==='Name')?.value??'',
      ...(item.mainAssociation?{mainAssociation:Object.freeze(item.mainAssociation)}:{}),
      ...(item.localRoute?{localRoute:Object.freeze(item.localRoute)}:{}),
      ...(item.addedLocal?{addedLocal:Object.freeze(item.addedLocal)}:{}),
      ...(associations?{associations:Object.freeze(item.associations.map(Object.freeze))}:{}),
      ...(item.gatewayAssociations?{gatewayAssociations:Object.freeze(item.gatewayAssociations.map(Object.freeze))}:{}),
      ...(item.gatewayRoutes?{gatewayRoutes:Object.freeze(item.gatewayRoutes.map(Object.freeze))}:{}),
      ...(routeLimit?{routes:Object.freeze(item.routes.map(Object.freeze))}:{})});
    rowScopes.set(row,binding);
    return row;
  });
  return {rows,saved,regionalIDs,regionalAssociations,regionalSubnets};
}

function scopedTable(request,region,vpc,table,options) {
  const binding=rowScopes.get(table);
  if (!nativeRouteTableTarget(vpc) || !binding || binding.request!==request || binding.region!==region ||
      binding.vpc!==vpc.id || binding.cidr!==vpc.cidr || table.vpc!==vpc.id ||
      binding.associations!==(options.associations===true)||binding.routeLimit!==(options.routeLimit??0)) invalid();
  return binding;
}

function requireComplete(binding,options) {
  if (!binding.complete||options.exactID||options.selectedSubnet) invalid();
}

function sameSystemRow(lhs,rhs) {
  return lhs?.mainAssociation?.id===rhs?.mainAssociation?.id&&lhs?.localRoute?.cidr===rhs?.localRoute?.cidr;
}

function verifyMain(rows,binding) {
  const main=rows.find(item=>item.mainAssociation);
  if (main?.id!==binding.main?.id||!sameSystemRow(main,binding.main)) invalid();
}

export async function loadVpcNativeRouteTables(request,region,vpc,options={}) {
  return (await snapshot(request,region,vpc,options)).rows;
}

// AWS does not return implicit subnet IDs in DescribeRouteTables. Derive
// only a display projection from the complete, current route-table read and
// a separate verified subnet inventory, never from a filtered table lookup.
export async function loadVpcNativeRouteFallback(request,region,vpc,rows,options={}) {
  if (!Array.isArray(rows)) invalid();
  if (!rows.length) return null;
  const binding=scopedTable(request,region,vpc,rows[0],options);
  requireComplete(binding,options);
  if (rows.length!==binding.tableIDs.size||new Set(rows.map(row=>row.id)).size!==rows.length||
      rows.some(row=>scopedTable(request,region,vpc,row,options)!==binding||!binding.tableIDs.has(row.id))) invalid();
  verifyMain(rows,binding);
  if (!binding.main) return null;
  const subnets=await loadVpcSubnets(request,region,vpc,options);
  options.signal?.throwIfAborted();
  if (subnets.some(row=>row.owner!=='ec2'||row.vpc!==vpc.id||!shape(row.id,subnetID))) invalid();
  const known=new Set(subnets.map(row=>row.id));
  const explicit=new Set(rows.flatMap(row=>(row.associations??[]).map(assoc=>assoc.subnet)));
  if ([...explicit].some(id=>!known.has(id))) invalid();
  return Object.freeze({tableID:binding.main.id,subnetIDs:Object.freeze(subnets.filter(row=>!explicit.has(row.id)).map(row=>row.id))});
}

export async function createVpcNativeRouteTable(request,region,vpc,name,clientToken,options={}) {
  if (!validNativeRouteTableName(name)||!shape(clientToken,tokenShape)||options.exactID||options.selectedSubnet) invalid();
  const tags=name ? {'TagSpecification.1.ResourceType':'route-table','TagSpecification.1.Tag.1.Key':'Name','TagSpecification.1.Tag.1.Value':name} : {};
  const doc=await send(request,region,vpc,'CreateRouteTable',{VpcId:vpc?.id,ClientToken:clientToken,...tags},options);
  const receipt=envelope(doc,'CreateRouteTable',['routeTable','clientToken']);
  let table;
  try {table=routeTableOfBlock(parseEC2RouteTableWireRow(receipt.get('routeTable')),vpc.cidr);} catch {invalid();}
  if (table.vpc!==vpc.id||leaf(receipt.get('clientToken'))!==clientToken||table.mainAssociation||
      table.routes.length||table.associations.length||table.localRoute&&table.localRoute.cidr!==vpc.cidr||
      table.tags.length!==(name?1:0)||name&&(table.tags[0].key!=='Name'||table.tags[0].value!==name)) invalid();
  const {rows,saved}=await snapshot(request,region,vpc,options);
  const created=rows.find(row=>row.id===table.id&&row.name===name);
  const savedTable=saved.find(row=>row.id===table.id);
  if (!created||!sameSystemRow(savedTable,table)||savedTable.tags.length!==table.tags.length||
      savedTable.routes.length||savedTable.associations.length) invalid();
  return {created,rows};
}

export async function deleteVpcNativeRouteTable(request,region,vpc,table,options={}) {
  const binding=scopedTable(request,region,vpc,table,options);
  requireComplete(binding,options);
  if (table.mainAssociation||table.associations?.length||table.routes?.length||table.gatewayRoutes?.length||table.gatewayAssociations?.length) invalid();
  const doc=await send(request,region,vpc,'DeleteRouteTable',{RouteTableId:table.id},options);
  if (leaf(envelope(doc,'DeleteRouteTable',['return']).get('return'))!=='true') invalid();
  const {rows,regionalIDs}=await snapshot(request,region,vpc,options);
  // Absence only in the selected VPC is not enough if the ID was moved.
  if (regionalIDs.has(table.id)) invalid();
  verifyMain(rows,binding);
  rowScopes.delete(table);
  return {removed:table,rows};
}

// Candidates are sourced only from ordinary DescribeSubnets for the same
// native VPC, not from text entry or from a chosen service/identity override.
export async function loadVpcRouteAssociationTargets(request,region,vpc,table,options={}) {
  const binding=scopedTable(request,region,vpc,table,options);
  requireComplete(binding,options);
  if (!binding.associations) invalid();
  const subnets=await loadVpcSubnets(request,region,vpc,options);
  options.signal?.throwIfAborted();
  return subnets.filter(s=>!binding.regionalSubnets.has(s.id)).map(subnet=>{
    if (subnet.owner!=='ec2'||subnet.vpc!==vpc.id||!shape(subnet.id,subnetID)) invalid();
    const target=Object.freeze(subnet);
    subnetScopes.set(target,table);
    return target;
  });
}

export async function associateVpcRouteSubnet(request,region,vpc,table,subnet,options={}) {
  const binding=scopedTable(request,region,vpc,table,options);
  requireComplete(binding,options);
  if (!binding.associations||subnetScopes.get(subnet)!==table||binding.regionalSubnets.has(subnet.id)) invalid();
  const doc=await send(request,region,vpc,'AssociateRouteTable',{RouteTableId:table.id,SubnetId:subnet.id},options);
  const receipt=envelope(doc,'AssociateRouteTable',['associationId','associationState']);
  const id=leaf(receipt.get('associationId')), state=fields(receipt.get('associationState'),['state']);
  if (!shape(id,associationID)||leaf(state.get('state'))!=='associated') invalid();
  const {rows}=await snapshot(request,region,vpc,options);
  verifyMain(rows,binding);
  const associated=rows.find(row=>row.id===table.id)?.associations.find(row=>row.id===id&&row.subnet===subnet.id);
  if (!associated) invalid();
  return {associated,rows};
}

export async function disassociateVpcRouteSubnet(request,region,vpc,table,association,options={}) {
  const binding=scopedTable(request,region,vpc,table,options);
  requireComplete(binding,options);
  if (!binding.associations||!table.associations.includes(association)) invalid();
  const doc=await send(request,region,vpc,'DisassociateRouteTable',{AssociationId:association.id},options);
  if (leaf(envelope(doc,'DisassociateRouteTable',['return']).get('return'))!=='true') invalid();
  const {rows,regionalAssociations,regionalSubnets}=await snapshot(request,region,vpc,options);
  // A moved ID or a different binding on the same subnet is not absence.
  if (!rows.some(row=>row.id===table.id)||regionalAssociations.has(association.id)||regionalSubnets.has(association.subnet)) invalid();
  verifyMain(rows,binding);
  return {disassociated:association,rows};
}

function matchesReplacedRow(saved,prior,associations) {
  const identity=items=>items.map(a=>a.id+':'+a.subnet).sort();
  return !!saved&&sameSystemRow(saved,prior)&&saved.name===prior.name&&JSON.stringify(saved.routes)===JSON.stringify(prior.routes)&&
    JSON.stringify(identity(saved.associations))===JSON.stringify(identity(associations));
}

export async function replaceVpcRouteSubnet(request,region,vpc,source,association,target,options={}) {
  const binding=scopedTable(request,region,vpc,source,options);
  if (!binding.replacement||!binding.complete||options.replacement!==true||options.exactID||options.selectedSubnet||
      binding!==scopedTable(request,region,vpc,target,options)||source.id===target.id||
      !source.associations.includes(association)) invalid();
  const doc=await send(request,region,vpc,replaceAction,{AssociationId:association.id,RouteTableId:target.id},
    {...options,maxBytes:4096});
  const receipt=envelope(doc,replaceAction,['newAssociationId','associationState']);
  const id=leaf(receipt.get('newAssociationId')),state=fields(receipt.get('associationState'),['state']);
  if (!shape(id,associationID)||id===association.id||leaf(state.get('state'))!=='associated') invalid();
  const {rows,regionalAssociations}=await snapshot(request,region,vpc,options);
  verifyMain(rows,binding);
  const from=rows.find(row=>row.id===source.id),to=rows.find(row=>row.id===target.id);
  const replaced=to?.associations.find(row=>row.id===id&&row.subnet===association.subnet);
  // Require the complete regional witness, not a filtered absence or the
  // successful XML receipt alone. Preserve both visible tables and siblings.
  if (!replaced||regionalAssociations.has(association.id)||
      !matchesReplacedRow(from,source,source.associations.filter(a=>a!==association))||
      !matchesReplacedRow(to,target,[...target.associations,replaced])) invalid();
  options.signal?.throwIfAborted();
  return {replaced,rows};
}

// Only a verified native gateway currently linked to this VPC is offered.
export async function loadVpcNativeRouteGateway(request,region,vpc,table,options={}) {
  const binding=scopedTable(request,region,vpc,table,options);
  if (!binding.routeLimit||table.routes.length>=binding.routeLimit) invalid();
  const rows=await describeInternetGateways(request,region,options.signal);
  options.signal?.throwIfAborted();
  const gateway=rows.find(row=>row.vpc===vpc.id);
  if (!gateway) return null;
  if (gateway.managedBy!=='ec2') invalid();
  gatewayScopes.set(gateway,table);
  return gateway;
}

export async function changeVpcNativeIPv4Route(request,region,vpc,table,target,destination,create,options={}) {
  const binding=scopedTable(request,region,vpc,table,options);
  if(!binding.routeLimit)invalid();
  // A gateway route being deleted may contain the VPC, unlike a new internet route.
  const held=create?undefined:table.gatewayRoutes?.find(route=>route===target);
  const cidr=held?held.cidr:nativeIPv4RouteDestination(destination,vpc.cidr);
  if(!cidr||!held&&binding.routeLimit===1&&cidr!==ipv4DefaultRoute)invalid();
  const current=held??table.routes.find(route=>route.cidr===cidr);
  if(create ? current||table.routes.length>=binding.routeLimit||gatewayScopes.get(target)!==table :
    !current||current!==target||destination!==cidr) invalid();
  const action=create?'CreateRoute':'DeleteRoute';
  const params={RouteTableId:table.id,DestinationCidrBlock:cidr,...(create?{GatewayId:target.id}:{})};
  const expected=savedIPv4Routes(table).filter(route=>route!==target);
  if (create) expected.push({cidr,gateway:target.id});
  return writeRoute(request,region,vpc,table,binding,action,params,expected,options);
}

export function savedIPv4Routes(table) {
  return [...table.routes,...table.gatewayRoutes??[]];
}

export function replacementParameter(id) {
  if (!shape(id,/^(?:igw|vgw|vpce|tgw)-[0-9a-f]{17}$/)) return null;
  if (id.startsWith('tgw-')) return 'TransitGatewayId';
  if (id.startsWith('vpce-')) return 'VpcEndpointId';
  return 'GatewayId';
}

export async function replaceVpcNativeIPv4Route(request,region,vpc,table,route,id,options={}) {
  const binding=scopedTable(request,region,vpc,table,options);
  const routes=savedIPv4Routes(table), parameter=replacementParameter(id);
  if (!binding.routeLimit||!binding.replaceRoute||options.replaceRoute!==true||!parameter||
      !routes.includes(route)||route.gateway===id) invalid();
  // ReplaceRoute has no conditional target parameter. Catch a stale selection
  // before sending the change, and never replay an ambiguous write.
  await confirmRoutes(request,region,vpc,table,routes,options);
  const params={RouteTableId:table.id,DestinationCidrBlock:route.cidr,[parameter]:id};
  const expected=routes.map(item=>item===route?{cidr:route.cidr,gateway:id}:item);
  return writeRoute(request,region,vpc,table,binding,'ReplaceRoute',params,expected,options);
}

async function confirmRoutes(request,region,vpc,table,expected,options) {
  const {rows:[next]}=await snapshot(request,region,vpc,{...options,exactID:table.id});
  const actual=new Map(savedIPv4Routes(next).map(route=>[route.cidr,route]));
  if (next.id!==table.id||!sameSystemRow(next,table)||next.name!==table.name||
      JSON.stringify(next.associations)!==JSON.stringify(table.associations)||
      JSON.stringify(next.gatewayAssociations)!==JSON.stringify(table.gatewayAssociations)||
      JSON.stringify(next.addedLocal)!==JSON.stringify(table.addedLocal)||actual.size!==expected.length||
      expected.some(({cidr,gateway,state='active'})=>{
        const saved=actual.get(cidr);
        return saved?.gateway!==gateway||(saved.state??'active')!==state;
      })) invalid();
  return next;
}

async function writeRoute(request,region,vpc,table,binding,action,params,expected,options) {
  const doc=await send(request,region,vpc,action,params,options);
  if (leaf(envelope(doc,action,['return']).get('return'))!=='true') invalid();
  const next=await confirmRoutes(request,region,vpc,table,expected,options);
  options.signal?.throwIfAborted();
  rowScopes.set(next,binding);
  rowScopes.delete(table);
  return next;
}

export function nativeRouteTableFailure(error,operation) {
  const message=error?.message??'';
  if (/^(401|403|UnauthorizedOperation|AccessDenied(?:Exception)?)(?=:|$)/.test(message) || message==='Sign in to continue.') return 'denied';
  if (/^Invalid(?:Route|RouteTableID|SubnetID|AssociationID|VpcID)\.NotFound(?=:|$)/.test(message)) return 'not-found';
  if (/^RouteAlreadyExists(?=:|$)/.test(message)) return 'route-exists';
  if (operation==='change-route'&&/^(InvalidParameterValue|Gateway\.NotAttached|Invalid(?:GatewayID|InternetGatewayID|TransitGatewayID|VpcEndpointId)\.NotFound)(?=:|$)/.test(message)) return 'invalid-target';
  if (/^InvalidParameterValue(?=:|$)/.test(message)) return 'invalid-route';
  if (/^(Gateway\.NotAttached|InvalidInternetGatewayID\.NotFound)(?=:|$)/.test(message)) return 'no-gateway';
  if (/^DependencyViolation(?=:|$)/.test(message)) return 'dependency';
  if (/^Resource\.AlreadyAssociated(?=:|$)/.test(message)) return 'associated';
  if (/^(RouteLimitExceeded|RouteTableLimitExceeded|ResourceLimitExceeded)(?=:|$)/.test(message)) return 'limit';
  return 'unconfirmed';
}
