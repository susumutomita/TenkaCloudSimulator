'use strict';
// Optional acceptance for #711: the VPC console reviews the VPC's own
// components and the resources that block deletion, then removes the
// reviewed components and the VPC. DeleteVpc itself never cascades. Runs the
// exact committed bundle served by a fresh local simulator:
//   SIMULATOR_BINARY=dist/tenkacloud-simulator PLAYWRIGHT_MODULE=playwright \
//     node test/console/ec2_vpc_delete_browser.cjs
const assert=require('node:assert/strict');
const {spawn}=require('node:child_process');
const {createHash}=require('node:crypto');
const {mkdtemp,mkdir,readFile,rm}=require('node:fs/promises');
const {join,resolve}=require('node:path');
const {tmpdir}=require('node:os');
const {setTimeout:sleep}=require('node:timers/promises');
const {chromium}=require(process.env.PLAYWRIGHT_MODULE);

const region='ap-northeast-1',root='/_simulator/console/',q='?region='+region;
const extract=(xml,key)=>new RegExp('<'+key+'>([^<]+)</'+key+'>').exec(xml)?.[1];
const all=(xml,key)=>[...xml.matchAll(new RegExp('<'+key+'>([^<]+)</'+key+'>','g'))].map(match=>match[1]);

async function run(){
  const work=await mkdtemp(join(tmpdir(),'tcsim-vpc-delete-'));
  const tokenPath=join(work,'test-token');
  const proc=spawn(resolve(process.env.SIMULATOR_BINARY),['--listen','127.0.0.1:0','--state',join(work,'state.db'),'--token-file',tokenPath],
    {cwd:work,env:{PATH:process.env.PATH,CI:'1'},stdio:['ignore','pipe','pipe']});
  const stopped=new Promise((res,rej)=>{proc.once('error',rej);proc.once('exit',(code,signal)=>res({code,signal}));});
  let log='',browser,page,activeCase='start';
  const faults=[];
  for(const stream of [proc.stdout,proc.stderr])stream.on('data',chunk=>{log=(log+chunk).slice(-2048);});
  try{
    let port='';
    for(let i=0;!port&&i<100;i++){port=/http:\/\/127\.0\.0\.1:(\d+)/.exec(log)?.[1];if(!port)await sleep(80);}
    assert.ok(port,'candidate did not listen');
    const origin='http://127.0.0.1:'+port,token=(await readFile(tokenPath,'utf8')).trim();
    browser=await chromium.launch({headless:true,executablePath:process.env.CHROMIUM_EXECUTABLE||undefined,
      args:['--disable-background-networking','--disk-cache-size=1']});
    const context=await browser.newContext({baseURL:origin,viewport:{width:1440,height:1000}});
    assert.equal((await context.request.post('/_simulator/login',{form:{token},headers:{Origin:origin},maxRedirects:0})).status(),303);
    const asset=await context.request.get(root+'app.js');
    assert.equal(asset.status(),200);
    assert.equal(createHash('sha256').update(await asset.body()).digest('hex'),require('../../tools/console/bundle-digests.json')['app.js']);
    const call=async(service,version,action,fields={},status=200)=>{
      const response=await context.request.post('/',{form:{Action:action,Version:version,...fields},
        headers:{Origin:origin,'X-Simulator-Service':service,'X-Simulator-Region':region}});
      const body=await response.text();
      assert.equal(response.status(),status,action+': '+body.slice(0,240));
      return body;
    };
    const ec2=(action,fields,status)=>call('ec2','2016-11-15',action,fields,status);
    const elb=(action,fields)=>call('elasticloadbalancing','2015-12-01',action,fields);
    const named=(type,name)=>({'TagSpecification.1.ResourceType':type,'TagSpecification.1.Tag.1.Key':'Name','TagSpecification.1.Tag.1.Value':name});
    const vpcOf=async(cidr,name)=>extract(await ec2('CreateVpc',{CidrBlock:cidr,...named('vpc',name)}),'vpcId');
    const subnetOf=async(vpc,cidr,zone)=>extract(await ec2('CreateSubnet',{VpcId:vpc,CidrBlock:cidr,AvailabilityZone:region+zone}),'subnetId');
    const groupOf=async(vpc,name)=>extract(await ec2('CreateSecurityGroup',{VpcId:vpc,GroupName:name,GroupDescription:name}),'groupId');
    const gatewayOf=async(vpc,name)=>{
      const id=extract(await ec2('CreateInternetGateway',named('internet-gateway',name)),'internetGatewayId');
      await ec2('AttachInternetGateway',{InternetGatewayId:id,VpcId:vpc});
      return id;
    };
    const mainOf=async vpc=>{
      const xml=await ec2('DescribeRouteTables',{});
      const tables=[...xml.matchAll(/<item><routeTableId>(rtb-[0-9a-f]+)<\/routeTableId><vpcId>(vpc-[0-9a-f]+)<\/vpcId>/g)];
      for(const [,table,owner] of tables){
        if(owner!==vpc)continue;
        const exact=await ec2('DescribeRouteTables',{'RouteTableId.1':table});
        if(exact.includes('<main>true</main>'))return table;
      }
      throw Error('main route table not found for '+vpc);
    };

    activeCase='build three native VPCs';
    const target=await vpcOf('10.95.0.0/16','delete target');
    const targetA=await subnetOf(target,'10.95.1.0/24','a'),targetB=await subnetOf(target,'10.95.2.0/24','c');
    const targetGroup=await groupOf(target,'target-web');
    await ec2('AuthorizeSecurityGroupIngress',{GroupId:targetGroup,'IpPermissions.1.IpProtocol':'tcp','IpPermissions.1.FromPort':'443',
      'IpPermissions.1.ToPort':'443','IpPermissions.1.IpRanges.1.CidrIp':'10.95.0.0/16'});
    const targetACL=extract(await ec2('CreateNetworkAcl',{VpcId:target,...named('network-acl','target-acl')}),'networkAclId');
    const targetGateway=await gatewayOf(target,'target-edge');
    const targetMain=await mainOf(target);
    await ec2('CreateRoute',{RouteTableId:targetMain,DestinationCidrBlock:'0.0.0.0/0',GatewayId:targetGateway});
    const targetTable=extract(await ec2('CreateRouteTable',{VpcId:target,ClientToken:'vpc-delete-target',...named('route-table','target-custom')}),'routeTableId');
    await ec2('CreateRoute',{RouteTableId:targetTable,DestinationCidrBlock:'0.0.0.0/0',GatewayId:targetGateway});
    await ec2('CreateRoute',{RouteTableId:targetTable,DestinationCidrBlock:'192.168.0.0/16',GatewayId:targetGateway});
    const targetAssociation=extract(await ec2('AssociateRouteTable',{RouteTableId:targetTable,SubnetId:targetA}),'associationId');

    const keep=await vpcOf('10.96.0.0/16','keep me');
    const keepSubnet=await subnetOf(keep,'10.96.1.0/24','a');
    const keepGroup=await groupOf(keep,'keep-web');
    const keepACL=extract(await ec2('CreateNetworkAcl',{VpcId:keep}),'networkAclId');
    const keepGateway=await gatewayOf(keep,'keep-edge');
    const keepMain=await mainOf(keep);
    await ec2('CreateRoute',{RouteTableId:keepMain,DestinationCidrBlock:'0.0.0.0/0',GatewayId:keepGateway});
    const keepTable=extract(await ec2('CreateRouteTable',{VpcId:keep,ClientToken:'vpc-delete-keep'}),'routeTableId');
    await ec2('AssociateRouteTable',{RouteTableId:keepTable,SubnetId:keepSubnet});

    const blocked=await vpcOf('10.97.0.0/16','blocked by alb');
    const blockedA=await subnetOf(blocked,'10.97.1.0/24','a'),blockedC=await subnetOf(blocked,'10.97.2.0/24','c');
    const blockedGroup=await groupOf(blocked,'alb-group');
    await elb('CreateLoadBalancer',{Name:'vpc-delete-alb','Subnets.member.1':blockedA,'Subnets.member.2':blockedC,
      'SecurityGroups.member.1':blockedGroup});

    const snapshot=async()=>({
      vpcs:all(await ec2('DescribeVpcs',{}),'vpcId').sort(),
      subnets:all(await ec2('DescribeSubnets',{}),'subnetId').sort(),
      groups:all(await ec2('DescribeSecurityGroups',{}),'groupId').sort(),
      acls:all(await ec2('DescribeNetworkAcls',{}),'networkAclId').sort(),
      tables:[...new Set(all(await ec2('DescribeRouteTables',{}),'routeTableId'))].sort(),
      gateways:all(await ec2('DescribeInternetGateways',{}),'internetGatewayId').sort(),
    });

    activeCase='DeleteVpc alone does not cascade';
    const before=await snapshot();
    for(const vpc of [target,blocked])assert.match(await ec2('DeleteVpc',{VpcId:vpc},400),/DependencyViolation/);
    assert.deepEqual(await snapshot(),before,'a refused DeleteVpc changed saved state');

    page=await context.newPage();page.setDefaultTimeout(10000);
    const writes=[],outside=[];
    page.on('pageerror',error=>faults.push(String(error)));
    page.on('request',req=>{
      if(!req.url().startsWith(origin+'/'))outside.push(req.url());
      if(req.method()==='POST'&&req.url()===origin+'/'){
        const params=new URLSearchParams(req.postData()??'');
        const action=params.get('Action');
        if(action&&!/^Describe/.test(action))writes.push({action,region:req.headers()['x-simulator-region'],...Object.fromEntries(params)});
      }
    });
    const btn=(n,p=page)=>p.getByRole('button',{name:n,exact:typeof n==='string'});
    const shot=async name=>{
      const dir=process.env.SCREENSHOTS_DIR;
      if(dir){await mkdir(dir,{recursive:true});await page.screenshot({path:join(dir,name+'.png'),fullPage:true});}
    };
    const vpcs=async()=>{
      await page.goto(root+'#/vpc'+q);
      await page.getByRole('table',{name:'VPCs',exact:true}).getByText(target,{exact:true}).waitFor();
    };

    activeCase='a load balancer blocks the deletion before any write';
    await vpcs();
    await page.getByRole('radio',{name:'Select '+blocked,exact:true}).check();
    await btn('Delete VPC').click();
    let dialog=page.getByRole('dialog');
    await dialog.getByText('Delete these resources first',{exact:true}).waitFor();
    await dialog.getByText('vpc-delete-alb',{exact:true}).waitFor();
    assert.ok(await btn('Delete',dialog).isDisabled(),'Delete was enabled with a blocker');
    assert.ok(await dialog.getByRole('textbox').isDisabled(),'confirmation was editable with a blocker');
    assert.equal(await dialog.getByText('These resources in this VPC are also deleted, in this order:').count(),0);
    await shot('vpc-delete-blocked-en');
    await btn('Cancel',dialog).click();
    assert.deepEqual(writes,[]);

    activeCase='review and delete the target VPC with its components';
    await page.getByRole('radio',{name:'Select '+target,exact:true}).check();
    await btn('Delete VPC').click();
    dialog=page.getByRole('dialog');
    await dialog.getByText('These resources in this VPC are also deleted, in this order:',{exact:true}).waitFor();
    const reviewText=await dialog.innerText();
    for(const id of [targetA,targetB,targetGroup,targetACL,targetGateway,targetTable,targetAssociation,targetMain])
      assert.ok(reviewText.includes(id),'review omits '+id);
    for(const id of [keep,keepSubnet,keepGroup,keepACL,keepGateway,keepTable,blockedA,blockedGroup])
      assert.ok(!reviewText.includes(id),'review lists a resource of another VPC: '+id);
    for(const heading of ['Routes (3)','Subnet associations (1)','Route tables (1)','Internet gateways (detached, then deleted) (1)',
      'Security groups (1)','Network ACLs (1)','Subnets (2)'])await dialog.getByText(heading,{exact:true}).waitFor();
    assert.ok(await btn('Delete',dialog).isDisabled(),'Delete was enabled before typing delete');
    await shot('vpc-delete-review-en');
    await dialog.getByLabel('To confirm deletion, type delete in the field.',{exact:true}).fill('delete');
    await btn('Delete',dialog).click();
    await page.getByText('Deleted '+target+' and 10 related resources.',{exact:true}).waitFor();
    await page.getByRole('table',{name:'VPCs',exact:true}).getByText(keep,{exact:true}).waitFor();
    assert.equal(await page.getByRole('table',{name:'VPCs',exact:true}).getByText(target,{exact:true}).count(),0);
    await shot('vpc-delete-done-en');

    activeCase='only the reviewed components were removed';
    const after=await snapshot();
    const without=(list,ids)=>list.filter(id=>!ids.includes(id));
    assert.deepEqual(after,{vpcs:without(before.vpcs,[target]),subnets:without(before.subnets,[targetA,targetB]),
      groups:without(before.groups,[targetGroup]),acls:without(before.acls,[targetACL]),
      tables:without(before.tables,[targetTable,targetMain]),gateways:without(before.gateways,[targetGateway])});
    const keptRoutes=await ec2('DescribeRouteTables',{'RouteTableId.1':keepMain});
    assert.ok(keptRoutes.includes(keepGateway),'the other VPC lost its gateway route');
    assert.ok((await ec2('DescribeInternetGateways',{'InternetGatewayId.1':keepGateway})).includes(keep),'the other VPC lost its gateway');
    assert.ok((await ec2('DescribeRouteTables',{'RouteTableId.1':keepTable})).includes(keepSubnet),'the other VPC lost its association');
    assert.ok((await elb('DescribeLoadBalancers',{})).includes('vpc-delete-alb'));

    activeCase='exact writes';
    // Tables, routes and subnets are read in ascending saved order.
    const routes=[[targetMain,'0.0.0.0/0'],[targetTable,'0.0.0.0/0'],[targetTable,'192.168.0.0/16']].sort((a,b)=>a[0].localeCompare(b[0]));
    assert.deepEqual(writes.map(({action,region:r,Action,Version,...rest})=>{
      assert.equal(r,region);assert.equal(Action,action);assert.equal(Version,'2016-11-15');
      return [action,...Object.values(rest)];
    }),[
      ...routes.map(route=>['DeleteRoute',...route]),
      ['DisassociateRouteTable',targetAssociation],
      ['DeleteRouteTable',targetTable],
      ['DetachInternetGateway',targetGateway,target],
      ['DeleteInternetGateway',targetGateway],
      ['DeleteSecurityGroup',targetGroup],
      ['DeleteNetworkAcl',targetACL],
      ...[targetA,targetB].sort().map(id=>['DeleteSubnet',id]),
      ['DeleteVpc',target],
    ]);

    activeCase='Japanese at phone width';
    await page.setViewportSize({width:390,height:844});
    await page.evaluate(()=>localStorage.setItem('tenkacloud-simulator-locale','ja'));
    await page.reload();
    await page.getByRole('table',{name:'VPC 一覧',exact:true}).getByText(blocked,{exact:true}).waitFor();
    await page.getByRole('radio',{name:'選択: '+blocked,exact:true}).check();
    await btn('VPC を削除').click();
    dialog=page.getByRole('dialog');
    await dialog.getByText('先に次のリソースを削除してください',{exact:true}).waitFor();
    await dialog.getByText(/がこの VPC のサブネットまたはセキュリティグループを使っています。/).waitFor();
    assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth),'horizontal overflow at 390px');
    await shot('vpc-delete-blocked-ja-390');
    await btn('キャンセル',dialog).click();
    await page.getByRole('radio',{name:'選択: '+keep,exact:true}).check();
    await btn('VPC を削除').click();
    dialog=page.getByRole('dialog');
    await dialog.getByText('この VPC の次のリソースも、この順序で削除します:',{exact:true}).waitFor();
    await dialog.getByText('インターネットゲートウェイ（切断してから削除） (1)',{exact:true}).waitFor();
    assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth),'horizontal overflow at 390px');
    await shot('vpc-delete-review-ja-390');
    await btn('キャンセル',dialog).click();
    assert.equal(writes.length,12,'a cancelled review wrote');
    assert.deepEqual(faults,[]);
    assert.deepEqual(outside,[]);
    console.log(JSON.stringify({result:'passed',writes:writes.length,widths:[1440,390],locales:['en','ja']}));
  }catch(error){
    if(page&&process.env.SCREENSHOTS_DIR)await page.screenshot({path:join(process.env.SCREENSHOTS_DIR,'failure.png'),fullPage:true}).catch(()=>{});
    console.error('case: '+activeCase+'\npage errors: '+(faults.join('\n')||'none')+'\nsimulator log tail: '+log.slice(-600));
    throw error;
  }finally{
    await browser?.close().catch(()=>{});
    proc.kill('SIGTERM');
    await stopped.catch(()=>{});
    await rm(work,{recursive:true,force:true});
  }
}
run().catch(error=>{console.error(error);process.exitCode=1;});
