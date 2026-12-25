import assert from 'node:assert/strict';
import {createRequire} from 'node:module';
import test from 'node:test';
import {fileURLToPath} from 'node:url';
import {build} from 'esbuild';
import {executeVpcDeletion,listVpcAttachments,planVpcDeletion,vpcAttachmentReads,vpcDeleteAccess,vpcDeleteReady,vpcDeletionFailure,vpcDeletionOrphanedGateway,VpcDeletionStopped}
  from '../src/ec2-vpc-delete.mjs';

const region='us-east-1';
const vpc={id:'vpc-'+'1'.repeat(17),cidr:'10.0.0.0/16',managedBy:'ec2',name:'target'};
const other='vpc-'+'2'.repeat(17);
const id=(prefix,n)=>prefix+'-'+String(n).repeat(17);
const full={subnets:true,publicIPv4:true,groups:true,groupRules:true,acls:true,routeTables:true,associations:true,routeLimit:50,gateways:true,loadBalancers:true};
const access=vpcDeleteAccess(full);
const request=async()=>{throw Error('the fake dependencies never use the transport');};

// A small stateful model of one region, mutated only through the same
// per-resource helpers the console uses. Every call is logged in order.
function world({extra={}}={}) {
  const state={
    tables:[
      {id:id('rtb',3),vpc:vpc.id,mainAssociation:{id:id('rtbassoc',3)},routes:[{cidr:'0.0.0.0/0',gateway:id('igw',4)}],associations:[{id:id('rtbassoc',5),subnet:id('subnet',6)}]},
      {id:id('rtb',7),vpc:vpc.id,name:'custom',routes:[{cidr:'10.1.0.0/16',gateway:id('igw',4)},{cidr:'0.0.0.0/0',gateway:id('igw',4)}],associations:[{id:id('rtbassoc',8),subnet:id('subnet',9)}]},
    ],
    gateways:[{id:id('igw',4),vpc:vpc.id,managedBy:'ec2',name:'edge'},{id:id('igw','a'),vpc:other,managedBy:'ec2',name:'other'}],
    groups:[{id:id('sg','b'),vpc:vpc.id,name:'web',mode:'detached-config-only'}],
    acls:[{id:id('acl','c'),vpc:vpc.id,name:'',mode:'detached-config-only'}],
    subnets:[{id:id('subnet',6),vpc:vpc.id,cidr:'10.0.1.0/24',az:'us-east-1a',owner:'ec2'},{id:id('subnet',9),vpc:vpc.id,cidr:'10.0.2.0/24',az:'us-east-1b',owner:'ec2'}],
    lbs:[{name:'elsewhere',vpc:other,subnets:[{id:id('subnet','d')}],groups:[id('sg','e')]}],
    attached:{},
    vpcDeleted:false,
    ...extra,
  };
  const calls=[];
  const copy=value=>structuredClone(value);
  const fail={};
  const guard=name=>{if(fail[name]) throw fail[name];};
  const deps={
    loadVpcSubnets:async(_r,_g,target,options)=>{calls.push(['read','subnets',options.publicIPv4]);guard('loadVpcSubnets');return copy(state.subnets.filter(s=>s.vpc===target.id));},
    deleteVpcNativeSubnet:async(_r,_g,_v,row)=>{calls.push(['DeleteSubnet',row.id]);guard('DeleteSubnet');state.subnets=state.subnets.filter(s=>s.id!==row.id);},
    loadVpcNativeRouteTables:async(_r,_g,target,options)=>{
      calls.push(['read','route-tables',options.associations,options.routeLimit]);guard('loadVpcNativeRouteTables');
      return copy(state.tables.filter(table=>table.vpc===target.id));
    },
    changeVpcNativeIPv4Route:async(_r,_g,_v,table,route,cidr,create)=>{
      assert.equal(create,false);assert.equal(route.cidr,cidr);assert.deepEqual([...table.routes,...table.gatewayRoutes??[]][0],route);
      calls.push(['DeleteRoute',table.id,cidr]);guard('DeleteRoute');
      const saved=state.tables.find(row=>row.id===table.id);
      for (const member of ['routes','gatewayRoutes']) if (saved[member]) saved[member]=saved[member].filter(row=>row.cidr!==cidr);
      return copy(saved);
    },
    disassociateVpcRouteSubnet:async(_r,_g,_v,table,association)=>{
      assert.ok(table.associations.some(row=>row.id===association.id));
      calls.push(['DisassociateRouteTable',association.id]);guard('DisassociateRouteTable');
      for (const row of state.tables) row.associations=row.associations.filter(a=>a.id!==association.id);
      return {rows:copy(state.tables.filter(row=>row.vpc===vpc.id))};
    },
    deleteVpcNativeRouteTable:async(_r,_g,_v,table)=>{
      assert.ok(!table.mainAssociation&&!table.routes.length&&!table.gatewayRoutes?.length&&!table.associations.length);
      calls.push(['DeleteRouteTable',table.id]);guard('DeleteRouteTable');
      state.tables=state.tables.filter(row=>row.id!==table.id);
    },
    loadVpcNetworkACLs:async(_r,_g,target)=>{calls.push(['read','network-acls']);guard('loadVpcNetworkACLs');return copy(state.acls.filter(a=>a.vpc===target.id));},
    deleteVpcNetworkACL:async(_r,_g,_v,row)=>{calls.push(['DeleteNetworkAcl',row.id]);guard('DeleteNetworkAcl');state.acls=state.acls.filter(a=>a.id!==row.id);},
    loadVpcNativeSecurityGroups:async(_r,_g,target,options)=>{calls.push(['read','security-groups',options.rulesEnabled]);guard('loadVpcNativeSecurityGroups');return copy(state.groups.filter(g=>g.vpc===target.id));},
    deleteVpcNativeSecurityGroup:async(_r,_g,_v,row)=>{calls.push(['DeleteSecurityGroup',row.id]);guard('DeleteSecurityGroup');state.groups=state.groups.filter(g=>g.id!==row.id);},
    describeInternetGateways:async()=>{calls.push(['read','internet-gateways']);guard('describeInternetGateways');return copy(state.gateways);},
    changeInternetGatewayAttachment:async(_r,_g,row,target,attach)=>{
      assert.equal(attach,false);assert.equal(row.vpc,target);
      calls.push(['DetachInternetGateway',row.id,target]);guard('DetachInternetGateway');
      state.gateways.find(g=>g.id===row.id).vpc='';
      return {rows:copy(state.gateways)};
    },
    deleteInternetGateway:async(_r,_g,row)=>{
      assert.equal(row.vpc,'');calls.push(['DeleteInternetGateway',row.id]);guard('DeleteInternetGateway');
      state.gateways=state.gateways.filter(g=>g.id!==row.id);
    },
    listVpcAttachments:async(_r,_g,target,{kind,list,action})=>{
      assert.equal(target.id,vpc.id);calls.push(['read',list]);guard(action);return copy(state.attached[kind]??[]);
    },
    listLoadBalancers:async(_r,_g,marker)=>{
      calls.push(['read','load-balancers',marker]);guard('listLoadBalancers');
      return marker?{rows:state.lbs.slice(1),next:''}:{rows:state.lbs.slice(0,1),next:state.lbs.length>1?'page-2':''};
    },
  };
  const deleteVpc=async()=>{calls.push(['DeleteVpc',vpc.id]);guard('DeleteVpc');state.vpcDeleted=true;};
  return {state,calls,deps,fail,deleteVpc,writes:()=>calls.filter(call=>call[0]!=='read')};
}

test('the cascade is offered only when every component kind can be listed and removed',()=>{
  assert.equal(access.cascade,true);
  assert.deepEqual(access.missing,[]);
  for (const [key,kind] of [['subnets','subnets'],['routeTables','route-tables'],['gateways','internet-gateways'],
    ['groups','security-groups'],['acls','network-acls'],['loadBalancers','load-balancers']]) {
    const partial=vpcDeleteAccess({...full,[key]:false});
    assert.equal(partial.cascade,false,key);
    assert.deepEqual(partial.missing,[kind]);
  }
  assert.equal(vpcDeleteAccess({}).cascade,false);
});

test('the review lists only this VPC\'s EC2-managed components, in deletion order',async()=>{
  const w=world();
  const plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  assert.equal(vpcDeleteReady(plan),true);
  assert.deepEqual(plan.items.map(item=>[item.kind,item.id]),[
    ['route',id('rtb',3)+'|0.0.0.0/0'],['route',id('rtb',7)+'|10.1.0.0/16'],['route',id('rtb',7)+'|0.0.0.0/0'],
    ['association',id('rtbassoc',5)],['association',id('rtbassoc',8)],['route-table',id('rtb',7)],
    ['internet-gateway',id('igw',4)],['security-group',id('sg','b')],['network-acl',id('acl','c')],
    ['subnet',id('subnet',6)],['subnet',id('subnet',9)],
  ]);
  assert.ok(!plan.items.some(item=>item.id===id('rtb',3)&&item.kind==='route-table'),'the main route table goes only with DeleteVpc');
  assert.ok(!plan.items.some(item=>item.id===id('igw','a')),'a gateway of another VPC was listed');
  assert.deepEqual(plan.blockers,[]);
  assert.deepEqual(w.writes(),[],'a review wrote');
  await assert.rejects(planVpcDeletion(request,region,{...vpc,managedBy:'cloudformation'},access,{deps:w.deps}));
  await assert.rejects(planVpcDeletion(request,region,vpc,vpcDeleteAccess({...full,acls:false}),{deps:w.deps}));
});

test('load balancers, CloudFormation gateways and unreadable lists block the deletion before any write',async()=>{
  for (const lb of [{name:'by-vpc',vpc:vpc.id,subnets:[],groups:[]},{name:'by-subnet',vpc:'',subnets:[{id:id('subnet',6)}],groups:[]},
    {name:'by-group',vpc:'',subnets:[],groups:[id('sg','b')]}]) {
    const w=world({extra:{lbs:[{name:'first',vpc:other,subnets:[],groups:[]},lb]}});
    const plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
    assert.deepEqual(plan.blockers.map(item=>[item.kind,item.id,item.reason]),[['load-balancer',lb.name,'placement']],lb.name);
    assert.equal(vpcDeleteReady(plan),false);
    assert.ok(w.calls.some(call=>call[1]==='load-balancers'&&call[2]==='page-2'),'the second load balancer page was not read');
  }
  const w=world();
  w.state.gateways[0].managedBy='cloudformation';
  let plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  assert.deepEqual(plan.blockers.map(item=>[item.kind,item.id,item.reason]),[['internet-gateway',id('igw',4),'cloudformation']]);
  assert.ok(!plan.items.some(item=>item.kind==='internet-gateway'));
  for (const [name,kind] of [['loadVpcSubnets','subnets'],['loadVpcNativeRouteTables','route-tables'],['describeInternetGateways','internet-gateways'],
    ['loadVpcNativeSecurityGroups','security-groups'],['loadVpcNetworkACLs','network-acls'],['listLoadBalancers','load-balancers'],
    ['DescribeVpnGateways','vpn-gateways'],['DescribeTransitGatewayVpcAttachments','transit-gateway-attachments'],['DescribeVpcEndpoints','vpc-endpoints'],
    ['DescribeNatGateways','nat-gateways'],['DescribeNetworkInterfaces','network-interfaces'],['DescribeEgressOnlyInternetGateways','egress-only-internet-gateways']]) {
    const broken=world();
    broken.fail[name]=Error((name.startsWith('Describe')?'500':'403')+': failed');
    plan=await planVpcDeletion(request,region,vpc,access,{deps:broken.deps});
    assert.deepEqual(plan.unreadable,[kind],name);
    assert.equal(vpcDeleteReady(plan),false);
    await assert.rejects(executeVpcDeletion(request,region,plan,access,{deps:broken.deps,deleteVpc:broken.deleteVpc}),/Review the VPC/);
    assert.deepEqual(broken.writes(),[]);
  }
});

test('an attached virtual private gateway or transit gateway blocks the deletion, and the routes it leaves behind are deleted',async()=>{
  const w=world({extra:{attached:{'vpn-gateway':[{id:id('vgw',1)}],'transit-gateway-attachment':[{id:id('tgw-attach',2)}],'vpc-endpoint':[{id:id('vpce',5)}]}}});
  w.state.tables[0].gatewayRoutes=[{cidr:'10.0.0.0/8',gateway:id('tgw',3),state:'active'}];
  w.state.tables[1].gatewayRoutes=[{cidr:'192.168.0.0/16',gateway:id('vgw',1),state:'active'}];
  let plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  assert.deepEqual(plan.blockers.map(item=>[item.kind,item.id,item.reason]),
    [['vpn-gateway',id('vgw',1),'attached'],['transit-gateway-attachment',id('tgw-attach',2),'attached'],['vpc-endpoint',id('vpce',5),'attached']]);
  assert.equal(vpcDeleteReady(plan),false);
  await assert.rejects(executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc}),/Review the VPC/);
  assert.deepEqual(w.writes(),[]);

  w.state.attached={};
  plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  assert.deepEqual(plan.items.filter(item=>item.kind==='route').map(item=>[item.table,item.cidr,item.gateway]),[
    [id('rtb',3),'0.0.0.0/0',id('igw',4)],[id('rtb',3),'10.0.0.0/8',id('tgw',3)],
    [id('rtb',7),'10.1.0.0/16',id('igw',4)],[id('rtb',7),'0.0.0.0/0',id('igw',4)],[id('rtb',7),'192.168.0.0/16',id('vgw',1)]]);
  const {deleted}=await executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc});
  assert.equal(deleted.length,plan.items.length);
  assert.equal(w.writes().filter(call=>call[0]==='DeleteRoute').length,5);
  assert.equal(w.state.vpcDeleted,true);
});

test('the attachment lists are read from EC2 completely, a partial answer keeps the deletion disabled and a missing permission is named',async()=>{
  const xml=(action,set,member,ids,next='')=>`<${action}Response xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId><${set}>`+
    ids.map(value=>`<item><${member}>${value}</${member}></item>`).join('')+`</${set}>${next&&`<nextToken>${next}</nextToken>`}</${action}Response>`;
  const plan=async answer=>{
    const w=world(),sent=[];
    const send=async(_path,{headers,body})=>{
      const form=Object.fromEntries(body);
      sent.push([form.Action,form['Filter.1.Name'],form['Filter.1.Value.1'],form.NextToken]);
      assert.equal(headers['X-Simulator-Service']+headers['X-Simulator-Region'],'ec2'+region);
      const {set,id:member}=vpcAttachmentReads.find(read=>read.action===form.Action);
      const [status,ids,next]=answer(form);
      return new Response(xml(form.Action,set,member,ids,next),{status,headers:{'Content-Type':'text/xml'}});
    };
    return {sent,...await planVpcDeletion(send,region,vpc,access,{deps:{...w.deps,listVpcAttachments}})};
  };
  const paged=await plan(({Action,NextToken})=>Action!=='DescribeTransitGatewayVpcAttachments'?[200,[]]:NextToken?[200,[id('tgw-attach',2)]]:[200,[id('tgw-attach',1)],'more']);
  assert.deepEqual(paged.blockers.map(item=>item.id),[id('tgw-attach',1),id('tgw-attach',2)]);
  assert.deepEqual(paged.sent,[['DescribeVpnGateways','attachment.vpc-id',vpc.id,undefined],
    ['DescribeTransitGatewayVpcAttachments','vpc-id',vpc.id,undefined],['DescribeVpcEndpoints','vpc-id',vpc.id,undefined],
    ['DescribeNatGateways','vpc-id',vpc.id,undefined],['DescribeNetworkInterfaces','vpc-id',vpc.id,undefined],['DescribeEgressOnlyInternetGateways',undefined,undefined,undefined],
    ['DescribeTransitGatewayVpcAttachments','vpc-id',vpc.id,'more']]);
  for (const answer of [()=>[500,[]],()=>[200,['not an ID']],()=>[200,[],'same']]) {
    const refused=await plan(answer);
    assert.deepEqual(refused.unreadable,vpcAttachmentReads.map(read=>read.list));
    assert.equal(vpcDeleteReady(refused),false);
  }
  const denied=await plan(({Action})=>[Action==='DescribeVpnGateways'?403:200,[]]);
  assert.deepEqual([denied.unchecked,denied.unreadable,vpcDeleteReady(denied)],[['vpn-gateways'],[],true]);
});

test('an egress-only internet gateway of another VPC and the interface of a NAT gateway are no blockers of their own',async()=>{
  const items={DescribeEgressOnlyInternetGateways:[[1,vpc.id],[2,other]].map(([n,owner])=>`<egressOnlyInternetGatewayId>${id('eigw',n)}</egressOnlyInternetGatewayId><attachmentSet><item><vpcId>${owner}</vpcId></item></attachmentSet>`),
    DescribeNatGateways:[`<natGatewayId>${id('nat',3)}</natGatewayId>`],
    DescribeNetworkInterfaces:[[4,true],[5,false]].map(([n,managed])=>`<networkInterfaceId>${id('eni',n)}</networkInterfaceId><requesterManaged>${managed}</requesterManaged>`)};
  const w=world(),plan=await planVpcDeletion(async(_path,{body})=>{
    const {action,set}=vpcAttachmentReads.find(read=>read.action===body.get('Action'));
    return new Response(`<${action}Response><${set}>${(items[action]??[]).map(item=>`<item>${item}</item>`).join('')}</${set}></${action}Response>`,{headers:{'Content-Type':'text/xml'}});
  },region,vpc,access,{deps:{...w.deps,listVpcAttachments}});
  assert.deepEqual(plan.blockers.map(item=>item.id),[id('nat',3),id('eni',5),id('eigw',1)]);
});

test('a confirmed review removes the components in dependency order and then deletes the VPC',async()=>{
  const w=world();
  const plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  const steps=[];
  const result=await executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc,onStep:step=>steps.push(step)});
  assert.deepEqual(w.writes(),[
    ['DeleteRoute',id('rtb',3),'0.0.0.0/0'],['DeleteRoute',id('rtb',7),'10.1.0.0/16'],['DeleteRoute',id('rtb',7),'0.0.0.0/0'],
    ['DisassociateRouteTable',id('rtbassoc',5)],['DisassociateRouteTable',id('rtbassoc',8)],['DeleteRouteTable',id('rtb',7)],
    ['DetachInternetGateway',id('igw',4),vpc.id],['DeleteInternetGateway',id('igw',4)],
    ['DeleteSecurityGroup',id('sg','b')],['DeleteNetworkAcl',id('acl','c')],
    ['DeleteSubnet',id('subnet',6)],['DeleteSubnet',id('subnet',9)],['DeleteVpc',vpc.id],
  ]);
  assert.equal(result.deleted.length,plan.items.length);
  assert.equal(w.state.vpcDeleted,true);
  assert.deepEqual(w.state.gateways.map(g=>g.id),[id('igw','a')],'the other VPC\'s gateway was touched');
  assert.equal(steps.length,plan.items.length+1);
  assert.deepEqual(steps.at(-1),{item:{kind:'vpc',id:vpc.id,name:'target'},done:plan.items.length,total:plan.items.length+1});
  assert.ok(w.calls.some(call=>call[1]==='route-tables'&&call[2]===true&&call[3]===50),'route options were not passed');
  assert.ok(w.calls.some(call=>call[1]==='security-groups'&&call[2]===true),'rule-aware group reads were not used');
});

test('an empty VPC is deleted with DeleteVpc alone',async()=>{
  const w=world({extra:{tables:[{id:id('rtb',3),vpc:vpc.id,mainAssociation:{id:id('rtbassoc',3)},routes:[],associations:[]}],
    gateways:[],groups:[],acls:[],subnets:[],lbs:[]}});
  const plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  assert.deepEqual(plan.items,[]);
  const result=await executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc});
  assert.deepEqual(result.deleted,[]);
  assert.deepEqual(w.writes(),[['DeleteVpc',vpc.id]]);
});

test('a change after the review stops before the first write, and a component added mid-run is never removed',async()=>{
  let w=world();
  let plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  w.state.subnets.push({id:id('subnet','f'),vpc:vpc.id,cidr:'10.0.3.0/24',az:'us-east-1c',owner:'ec2'});
  let stopped=await executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc}).catch(error=>error);
  assert.ok(stopped instanceof VpcDeletionStopped);
  assert.equal(vpcDeletionFailure(stopped),'changed');
  assert.deepEqual(w.writes(),[]);
  assert.deepEqual(stopped.deleted,[]);
  assert.ok(stopped.plan.items.some(item=>item.id===id('subnet','f')),'the updated review was not returned');

  w=world();
  plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  const original=w.deps.deleteVpcNetworkACL;
  w.deps.deleteVpcNetworkACL=async(...args)=>{
    await original(...args);
    w.state.subnets.push({id:id('subnet','f'),vpc:vpc.id,cidr:'10.0.3.0/24',az:'us-east-1c',owner:'ec2'});
  };
  stopped=await executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc}).catch(error=>error);
  assert.equal(vpcDeletionFailure(stopped),'changed');
  assert.ok(!w.writes().some(call=>call[0]==='DeleteSubnet'||call[0]==='DeleteVpc'),'a subnet or the VPC was deleted after a change');
  assert.deepEqual(stopped.remaining.map(item=>item.id),[id('subnet',6),id('subnet',9)]);
  assert.equal(w.state.subnets.length,3);

  // A reviewed component removed elsewhere is also a change: the run does not
  // report it as deleted and writes nothing of a later kind.
  w=world();
  plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  const route=w.deps.changeVpcNativeIPv4Route;
  w.deps.changeVpcNativeIPv4Route=async(...args)=>{
    const next=await route(...args);
    const custom=w.state.tables.find(row=>row.id===id('rtb',7));
    custom.routes=custom.routes.filter(row=>row.cidr!=='0.0.0.0/0');
    return next;
  };
  stopped=await executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc}).catch(error=>error);
  assert.equal(vpcDeletionFailure(stopped),'changed');
  assert.deepEqual(w.writes().map(call=>call[0]),['DeleteRoute','DeleteRoute']);
  assert.ok(stopped.remaining.some(item=>item.id===id('rtb',7)+'|0.0.0.0/0'));
});

// Wraps one fake so that `change` runs once, right after its first call.
function after(w,name,change) {
  const original=w.deps[name];
  let done=false;
  w.deps[name]=async(...args)=>{
    const result=await original(...args);
    if (!done) {done=true;change(w.state);}
    return result;
  };
}
const kindsOf=w=>w.writes().map(call=>call[0]);
const routePhase=['DeleteRoute','DeleteRoute','DeleteRoute','DisassociateRouteTable','DisassociateRouteTable','DeleteRouteTable'];

test('a route, association or route table that changed during the run stops it before the next kind',async()=>{
  const late={id:id('rtb','f'),vpc:vpc.id,name:'late',routes:[],associations:[]};
  const custom=state=>state.tables.find(row=>row.id===id('rtb',7));
  const cases=[
    // A route created after the run started is never removed.
    ['changeVpcNativeIPv4Route',state=>custom(state).routes.push({cidr:'10.9.0.0/16',gateway:id('igw',4)}),
      ['DeleteRoute','DeleteRoute','DeleteRoute'],state=>assert.deepEqual(custom(state).routes.map(row=>row.cidr),['10.9.0.0/16'])],
    // A reviewed association removed elsewhere is not reported as deleted.
    ['changeVpcNativeIPv4Route',state=>{custom(state).associations=[];},
      ['DeleteRoute','DeleteRoute','DeleteRoute','DisassociateRouteTable'],(_state,stopped)=>
        assert.ok(stopped.remaining.some(item=>item.kind==='association'&&item.id===id('rtbassoc',8)))],
    // A route table created during the run stops the phase before its first delete.
    ['disassociateVpcRouteSubnet',state=>state.tables.push(structuredClone(late)),routePhase.slice(0,5),
      state=>assert.equal(state.tables.length,3)],
    // A route added to a table that was already emptied stops before that table is deleted.
    ['disassociateVpcRouteSubnet',state=>custom(state).routes.push({cidr:'10.9.0.0/16',gateway:id('igw',4)}),routePhase.slice(0,5),
      state=>assert.equal(custom(state).routes.length,1)],
  ];
  // A route table that is gone from the reply to a disassociation is a change too.
  const gone=world();
  const reviewedGone=await planVpcDeletion(request,region,vpc,access,{deps:gone.deps});
  const disassociate=gone.deps.disassociateVpcRouteSubnet;
  gone.deps.disassociateVpcRouteSubnet=async(...args)=>({rows:(await disassociate(...args)).rows.filter(row=>row.id!==args[3].id)});
  const vanished=await executeVpcDeletion(request,region,reviewedGone,access,{deps:gone.deps,deleteVpc:gone.deleteVpc}).catch(error=>error);
  assert.equal(vpcDeletionFailure(vanished),'changed');
  assert.deepEqual(kindsOf(gone),routePhase.slice(0,4));
  assert.deepEqual([vanished.failed.kind,vanished.failed.id],['association',id('rtbassoc',5)]);

  for (const [hook,change,writes,check] of cases) {
    const w=world();
    const plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
    after(w,hook,change);
    const stopped=await executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc}).catch(error=>error);
    assert.ok(stopped instanceof VpcDeletionStopped);
    assert.equal(vpcDeletionFailure(stopped),'changed');
    assert.deepEqual(kindsOf(w),writes);
    assert.equal(w.state.vpcDeleted,false);
    assert.equal(w.state.gateways.find(row=>row.id===id('igw',4)).vpc,vpc.id);
    check(w.state,stopped);
  }
});

test('an internet gateway that changed during the run is neither detached nor deleted',async()=>{
  const reviewed=state=>state.gateways.find(row=>row.id===id('igw',4));
  const changes={
    'another gateway took its place':state=>{reviewed(state).vpc='';state.gateways.push({id:id('igw','f'),vpc:vpc.id,managedBy:'ec2',name:'late'});},
    'the gateway is gone':state=>{state.gateways=state.gateways.filter(row=>row.id!==id('igw',4));},
    'a stack now manages the gateway':state=>{reviewed(state).managedBy='cloudformation';},
  };
  for (const [name,change] of Object.entries(changes)) {
    const w=world();
    const plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
    // The route tables are gone by now: this is after the review and after
    // the read that starts the run.
    after(w,'deleteVpcNativeRouteTable',change);
    const stopped=await executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc}).catch(error=>error);
    assert.equal(vpcDeletionFailure(stopped),'changed',name);
    assert.deepEqual(kindsOf(w),routePhase,name);
    assert.ok(stopped.remaining.some(item=>item.kind==='internet-gateway'&&item.id===id('igw',4)),name);
    assert.equal(stopped.detached,null,name);
    assert.equal(w.state.vpcDeleted,false,name);
    const late=w.state.gateways.find(row=>row.id===id('igw','f'));
    if (late) assert.equal(late.vpc,vpc.id,'a gateway that was never reviewed was detached');
  }
});

test('a detach that is not confirmed stops before the gateway is deleted, and a detached gateway is named when its delete fails',async()=>{
  for (const reply of [state=>({rows:structuredClone(state.gateways)}),state=>({rows:structuredClone(state.gateways.filter(row=>row.id!==id('igw',4)))})]) {
    const w=world();
    const plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
    w.deps.changeInternetGatewayAttachment=async(_r,_g,row)=>{w.calls.push(['DetachInternetGateway',row.id,vpc.id]);return reply(w.state);};
    const stopped=await executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc}).catch(error=>error);
    assert.equal(vpcDeletionFailure(stopped),'changed');
    assert.deepEqual(kindsOf(w),[...routePhase,'DetachInternetGateway']);
    assert.equal(stopped.detached,null);
    assert.deepEqual([stopped.failed.kind,stopped.failed.id],['internet-gateway',id('igw',4)]);
    // The gateway is still attached, so the review read after the stop lists it.
    assert.equal(vpcDeletionOrphanedGateway(stopped,await planVpcDeletion(request,region,vpc,access,{deps:w.deps})),null);
  }

  // The detach took effect but its reply was lost: the run cannot say so, and
  // the review read after the stop no longer lists the gateway.
  const lost=world();
  const reviewedLost=await planVpcDeletion(request,region,vpc,access,{deps:lost.deps});
  lost.deps.changeInternetGatewayAttachment=async(_r,_g,row)=>{
    lost.calls.push(['DetachInternetGateway',row.id,vpc.id]);
    lost.state.gateways.find(g=>g.id===row.id).vpc='';
    throw Error('Could not confirm the saved internet gateway configuration.');
  };
  const unconfirmed=await executeVpcDeletion(request,region,reviewedLost,access,{deps:lost.deps,deleteVpc:lost.deleteVpc}).catch(error=>error);
  assert.equal(vpcDeletionFailure(unconfirmed),'unconfirmed');
  assert.equal(unconfirmed.detached,null);
  const afterLost=await planVpcDeletion(request,region,vpc,access,{deps:lost.deps});
  assert.deepEqual(vpcDeletionOrphanedGateway(unconfirmed,afterLost),unconfirmed.failed);
  assert.equal(unconfirmed.failed.id,id('igw',4));
  // Without a review, or with a gateway list that could not be read, nothing is claimed.
  assert.equal(vpcDeletionOrphanedGateway(unconfirmed,null),null);
  lost.fail.describeInternetGateways=Error('503: unavailable');
  const unreadable=await planVpcDeletion(request,region,vpc,access,{deps:lost.deps});
  assert.deepEqual(unreadable.unreadable,['internet-gateways']);
  assert.equal(vpcDeletionOrphanedGateway(unconfirmed,unreadable),null);

  // Detached, then the delete failed: the gateway is no longer attached to
  // this VPC, so the next review cannot list it. The stop result names it.
  let w=world();
  let plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  w.fail.DeleteInternetGateway=Error('The reply was cut off.');
  let stopped=await executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc}).catch(error=>error);
  assert.equal(vpcDeletionFailure(stopped),'unconfirmed');
  assert.deepEqual([stopped.detached.kind,stopped.detached.id],['internet-gateway',id('igw',4)]);
  assert.ok(!stopped.deleted.some(item=>item.kind==='internet-gateway'));
  assert.equal(w.state.gateways.find(row=>row.id===id('igw',4)).vpc,'');
  const next=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  assert.ok(!next.items.some(item=>item.kind==='internet-gateway'),'the fixture no longer shows the gap this field covers');
  assert.equal(vpcDeletionOrphanedGateway(stopped,next),stopped.detached);
  assert.equal(vpcDeletionOrphanedGateway(stopped,null),stopped.detached);

  // A refused detach leaves the gateway attached, so nothing is named.
  w=world();
  plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  w.fail.DetachInternetGateway=Error('DependencyViolation: A route still points at this gateway.');
  stopped=await executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc}).catch(error=>error);
  assert.equal(vpcDeletionFailure(stopped),'dependency');
  assert.equal(stopped.detached,null);
  assert.equal(vpcDeletionOrphanedGateway(stopped,await planVpcDeletion(request,region,vpc,access,{deps:w.deps})),null);
  // Still attached, but now listed as a gateway that a stack manages.
  w.state.gateways.find(row=>row.id===id('igw',4)).managedBy='cloudformation';
  const blocked=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  assert.deepEqual(blocked.blockers.map(item=>item.id),[id('igw',4)]);
  assert.equal(vpcDeletionOrphanedGateway(stopped,blocked),null);

  // A later failure does not name a gateway that was deleted.
  w=world();
  plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  w.fail.DeleteSecurityGroup=Error('403: Forbidden');
  stopped=await executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc}).catch(error=>error);
  assert.equal(stopped.detached,null);
  assert.equal(vpcDeletionOrphanedGateway(stopped,await planVpcDeletion(request,region,vpc,access,{deps:w.deps})),null);
});

test('the first refused step stops the run and reports what was removed and what remains',async()=>{
  const w=world();
  const plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  w.fail.DeleteSecurityGroup=Error('DependencyViolation: A load balancer still uses this security group.');
  const stopped=await executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc}).catch(error=>error);
  assert.ok(stopped instanceof VpcDeletionStopped);
  assert.equal(vpcDeletionFailure(stopped),'dependency');
  assert.deepEqual([stopped.failed.kind,stopped.failed.id],['security-group',id('sg','b')]);
  assert.deepEqual(stopped.deleted.map(item=>item.kind),['route','route','route','association','association','route-table','internet-gateway']);
  assert.deepEqual(stopped.remaining.map(item=>[item.kind,item.id]),[['security-group',id('sg','b')],['network-acl',id('acl','c')],
    ['subnet',id('subnet',6)],['subnet',id('subnet',9)]]);
  assert.equal(w.state.vpcDeleted,false);
  assert.ok(!w.writes().some(call=>['DeleteNetworkAcl','DeleteSubnet','DeleteVpc'].includes(call[0])));

  const final=world();
  const reviewed=await planVpcDeletion(request,region,vpc,access,{deps:final.deps});
  final.fail.DeleteVpc=Error('UnauthorizedOperation: denied');
  const refused=await executeVpcDeletion(request,region,reviewed,access,{deps:final.deps,deleteVpc:final.deleteVpc}).catch(error=>error);
  assert.equal(vpcDeletionFailure(refused),'denied');
  assert.equal(refused.failed.kind,'vpc');
  assert.equal(refused.deleted.length,reviewed.items.length);
  assert.deepEqual(refused.remaining,[]);
});

test('failure categories never turn an unknown error into success',()=>{
  assert.equal(vpcDeletionFailure(Error('403: Forbidden')),'denied');
  assert.equal(vpcDeletionFailure(Error('Sign in to continue.')),'denied');
  assert.equal(vpcDeletionFailure(Error('AccessDeniedException: no')),'denied');
  assert.equal(vpcDeletionFailure(Error('DependencyViolation: in use')),'dependency');
  assert.equal(vpcDeletionFailure(Error('VpcChanged: changed')),'changed');
  assert.equal(vpcDeletionFailure(Error('Invalid or incomplete detached route table response.')),'unconfirmed');
  assert.equal(vpcDeletionFailure(undefined),'unconfirmed');
});

test('the review page names each blocker and each list that could not be read, and the stop notice names a gateway that was detached but not confirmed as deleted',async()=>{
  const require=createRequire(import.meta.url);
  const {outputFiles}=await build({
    absWorkingDir:fileURLToPath(new URL('..',import.meta.url)),
    entryPoints:['src/ec2-vpc-delete-review.jsx'],bundle:true,platform:'node',format:'cjs',write:false,loader:{'.css':'empty'},
    external:['react','react-dom','react/jsx-runtime'],define:{'process.env.NODE_ENV':'"production"'},
  });
  const module={exports:{}};
  Function('require','module','exports',outputFiles[0].text)(require,module,module.exports);
  const {createElement}=require('react'),{renderToStaticMarkup}=require('react-dom/server');
  const render=(stopped,review=null)=>renderToStaticMarkup(createElement(module.exports.default,{access,review,progress:null,stopped,busy:false,onRetry(){}}));
  const blocked=world({extra:{attached:{'vpn-gateway':[{id:id('vgw',1)}]}}});
  blocked.fail.DescribeTransitGatewayVpcAttachments=Error('500: failed');
  const page=render(null,{status:'ready',plan:await planVpcDeletion(request,region,vpc,access,{deps:blocked.deps})});
  for (const text of [id('vgw',1),'Detach it first.','until these can be checked: transit gateway attachments']) assert.ok(page.includes(text),text);
  assert.ok(!page.includes('are also deleted'));
  const denied=world();
  denied.fail.DescribeVpnGateways=Error('403: denied');
  const warned=render(null,{status:'ready',plan:await planVpcDeletion(request,region,vpc,access,{deps:denied.deps})});
  for (const text of ['the deletion stops after the resources listed below are deleted: virtual private gateways','are also deleted']) assert.ok(warned.includes(text),text);

  const orphaned=/is no longer attached to this VPC, and its deletion was not confirmed/;

  const w=world();
  const plan=await planVpcDeletion(request,region,vpc,access,{deps:w.deps});
  w.fail.DeleteInternetGateway=Error('The reply was cut off.');
  const stopped=await executeVpcDeletion(request,region,plan,access,{deps:w.deps,deleteVpc:w.deleteVpc}).catch(error=>error);
  const notice=render(stopped);
  assert.match(notice,/VPC deletion stopped/);
  assert.match(notice,orphaned);
  assert.ok(notice.includes(id('igw',4)));

  const other=world();
  const reviewed=await planVpcDeletion(request,region,vpc,access,{deps:other.deps});
  other.fail.DeleteSecurityGroup=Error('403: Forbidden');
  const later=await executeVpcDeletion(request,region,reviewed,access,{deps:other.deps,deleteVpc:other.deleteVpc}).catch(error=>error);
  const plain=render(later);
  assert.match(plain,/VPC deletion stopped/);
  assert.doesNotMatch(plain,orphaned);

  // A detach whose reply was lost is named once the review read after the stop is shown.
  const lost=world();
  const before=await planVpcDeletion(request,region,vpc,access,{deps:lost.deps});
  lost.deps.changeInternetGatewayAttachment=async(_r,_g,row)=>{
    lost.state.gateways.find(g=>g.id===row.id).vpc='';
    throw Error('Could not confirm the saved internet gateway configuration.');
  };
  const unconfirmed=await executeVpcDeletion(request,region,before,access,{deps:lost.deps,deleteVpc:lost.deleteVpc}).catch(error=>error);
  assert.doesNotMatch(render(unconfirmed,{status:'loading'}),orphaned);
  const shown=render(unconfirmed,{status:'ready',plan:await planVpcDeletion(request,region,vpc,access,{deps:lost.deps})});
  assert.match(shown,orphaned);
  // A refused detach leaves the gateway in the list, so it is not named as outside the VPC.
  const refusedWorld=world();
  const first=await planVpcDeletion(request,region,vpc,access,{deps:refusedWorld.deps});
  refusedWorld.fail.DetachInternetGateway=Error('DependencyViolation: A route still points at this gateway.');
  const refused=await executeVpcDeletion(request,region,first,access,{deps:refusedWorld.deps,deleteVpc:refusedWorld.deleteVpc}).catch(error=>error);
  assert.doesNotMatch(render(refused,{status:'ready',plan:await planVpcDeletion(request,region,vpc,access,{deps:refusedWorld.deps})}),orphaned);
});
