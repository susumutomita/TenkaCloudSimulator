'use strict';
// Optional acceptance for standalone route table tags: the route table details
// page offers a Tags tab for a custom table of an EC2-managed VPC and keeps the
// main table read-only. Runs the exact committed bundle served by a fresh
// local simulator:
//   SIMULATOR_BINARY=dist/tenkacloud-simulator PLAYWRIGHT_MODULE=playwright \
//     node test/console/ec2_route_table_tags_browser.cjs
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
const tagsOf=xml=>[...(/<tagSet>([\s\S]*?)<\/tagSet>/.exec(xml)?.[1]??'').matchAll(/<item><key>([^<]*)<\/key><value>([^<]*)<\/value><\/item>/g)]
  .map(([,key,value])=>[key,value]);

async function run(){
  const work=await mkdtemp(join(tmpdir(),'tcsim-rtb-tags-'));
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
    const call=async(action,fields={})=>{
      const response=await context.request.post('/',{form:{Action:action,Version:'2016-11-15',...fields},
        headers:{Origin:origin,'X-Simulator-Service':'ec2','X-Simulator-Region':region}});
      return {status:response.status(),body:await response.text()};
    };
    const ec2=async(action,fields={})=>{
      const {status,body}=await call(action,fields);
      assert.equal(status,200,action+': '+body.slice(0,240));
      return body;
    };
    const vpc=extract(await ec2('CreateVpc',{CidrBlock:'10.95.0.0/16'}),'vpcId');
    const subnet=extract(await ec2('CreateSubnet',{VpcId:vpc,CidrBlock:'10.95.1.0/24'}),'subnetId');
    const table=extract(await ec2('CreateRouteTable',{VpcId:vpc,ClientToken:'rtb-tags-browser',
      'TagSpecification.1.ResourceType':'route-table','TagSpecification.1.Tag.1.Key':'Name','TagSpecification.1.Tag.1.Value':'tags-public'}),'routeTableId');
    await ec2('AssociateRouteTable',{RouteTableId:table,SubnetId:subnet});
    const tables=await ec2('DescribeRouteTables');
    const main=[...tables.matchAll(/<routeTableId>(rtb-[0-9a-f]+)<\/routeTableId>/g)].map(match=>match[1]).find(id=>id!==table);
    assert.ok(main,'main route table missing');
    const read=async id=>{
      const xml=await ec2('DescribeRouteTables',{'RouteTableId.1':id});
      return {xml,tags:tagsOf(xml),association:extract(xml,'subnetId')??''};
    };
    const before=await read(table);
    // The API refuses tags on the main table, so the console does not offer them.
    const refused=await call('CreateTags',{'ResourceId.1':main,'Tag.1.Key':'Name','Tag.1.Value':'x'});
    assert.equal(refused.status,400);
    assert.match(refused.body,/<Code>UnsupportedOperation<\/Code>/);

    page=await context.newPage();page.setDefaultTimeout(8000);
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
    const dlg=n=>page.getByRole('dialog',{name:n,exact:true});
    const tab=n=>page.getByRole('tab',{name:n,exact:true});
    const shot=async name=>{
      const dir=process.env.SCREENSHOTS_DIR;
      if(dir){await mkdir(dir,{recursive:true});await page.screenshot({path:join(dir,name+'.png'),fullPage:true});}
    };
    const open=async id=>{
      await page.goto(root+'#/vpc/route-tables/'+id+q);
      await page.getByRole('heading',{name:'Route tables',level:1,exact:true}).waitFor();
      await tab('Routes').waitFor();
    };

    activeCase='main table keeps read-only tags';
    await open(main);
    assert.equal(await tab('Tags').count(),0,'the main route table offered a tag editor');

    activeCase='custom table tag editor';
    await open(table);
    await tab('Tags').click();
    const tags=page.getByRole('table',{name:'Tags',exact:true});
    await tags.getByText('tags-public',{exact:true}).waitFor();
    await btn('Add tag').click();
    const add=dlg('Add tag');
    await add.getByRole('textbox',{name:'Tag key',exact:true}).fill('Team');
    await add.getByRole('textbox',{name:'Tag value',exact:true}).fill('ネットワーク & <edge>');
    await btn('Save tag',add).click();
    await page.getByText('Saved route table change verified: '+table,{exact:true}).waitFor();
    await tab('Tags').waitFor();
    await tags.getByText('ネットワーク & <edge>',{exact:true}).waitFor();
    let saved=await read(table);
    assert.deepEqual(saved.tags,[['Name','tags-public'],['Team','ネットワーク &amp; &lt;edge&gt;']]);
    assert.equal(saved.association,subnet,'a tag change moved the subnet association');

    await btn('Edit tag Name').click();
    const rename=dlg('Edit tag');
    await rename.getByRole('textbox',{name:'Tag value',exact:true}).fill('tags-core');
    await btn('Save tag',rename).click();
    // The inventory is read again, so the details header shows the new Name.
    await page.getByRole('heading',{name:'tags-core ('+table+')',level:2,exact:true}).waitFor();
    await tags.getByText('tags-core',{exact:true}).waitFor();
    await btn('Delete tag Team').click();
    await btn('Delete tag',dlg('Delete tag')).click();
    await page.getByText('Saved route table change verified: '+table,{exact:true}).waitFor();
    await tags.getByText('tags-core',{exact:true}).waitFor();
    assert.equal(await tags.getByText('Team',{exact:true}).count(),0);
    saved=await read(table);
    assert.deepEqual(saved.tags,[['Name','tags-core']]);
    assert.equal(saved.association,subnet);
    assert.equal(saved.xml.replace(/<requestId>[^<]*<\/requestId>/,'').replace(/<tagSet>[\s\S]*?<\/tagSet>/,''),
      before.xml.replace(/<requestId>[^<]*<\/requestId>/,'').replace(/<tagSet>[\s\S]*?<\/tagSet>/,''),'routes or associations changed');
    await shot('rtb-tags-en');

    activeCase='Japanese at phone width';
    await page.setViewportSize({width:390,height:844});
    await page.evaluate(()=>localStorage.setItem('tenkacloud-simulator-locale','ja'));
    await page.reload();
    await page.getByRole('heading',{name:'ルートテーブル',level:1,exact:true}).waitFor();
    await tab('タグ').click();
    await page.getByRole('table',{name:'タグ',exact:true}).getByText('tags-core',{exact:true}).waitFor();
    await btn('タグを追加').waitFor();
    assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth),'horizontal overflow at 390px');
    await shot('rtb-tags-ja-390');

    activeCase='exact writes';
    assert.deepEqual(writes.map(({action,region:r,...rest})=>{
      assert.equal(r,region);
      return [action,rest['ResourceId.1'],rest['Tag.1.Key'],rest['Tag.1.Value']];
    }),[
      ['CreateTags',table,'Team','ネットワーク & <edge>'],
      ['CreateTags',table,'Name','tags-core'],
      ['DeleteTags',table,'Team','ネットワーク & <edge>'],
    ]);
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
