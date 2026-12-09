'use strict';
// Optional acceptance for #712: the regional Internet gateways page selects
// one saved row and offers the AWS console Actions menu (attach, detach, tags,
// delete). Runs the exact committed bundle served by a fresh local simulator:
//   SIMULATOR_BINARY=dist/tenkacloud-simulator PLAYWRIGHT_MODULE=playwright \
//     node test/console/ec2_internet_gateway_actions_browser.cjs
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
const tagsOf=xml=>[...xml.matchAll(/<item><key>([^<]*)<\/key><value>([^<]*)<\/value><\/item>/g)].map(([,key,value])=>[key,value]);

async function run(){
  const work=await mkdtemp(join(tmpdir(),'tcsim-igw-actions-'));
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
    const ec2=async(action,fields={})=>{
      const response=await context.request.post('/',{form:{Action:action,Version:'2016-11-15',...fields},
        headers:{Origin:origin,'X-Simulator-Service':'ec2','X-Simulator-Region':region}});
      const body=await response.text();
      assert.equal(response.status(),200,action+': '+body.slice(0,240));
      return body;
    };
    const named=(prefix,name)=>({'TagSpecification.1.ResourceType':prefix,'TagSpecification.1.Tag.1.Key':'Name','TagSpecification.1.Tag.1.Value':name});
    const alpha=extract(await ec2('CreateVpc',{CidrBlock:'10.93.0.0/16',...named('vpc','Actions alpha')}),'vpcId');
    const beta=extract(await ec2('CreateVpc',{CidrBlock:'10.94.0.0/16',...named('vpc','Actions beta')}),'vpcId');
    const edge=extract(await ec2('CreateInternetGateway',named('internet-gateway','actions-edge')),'internetGatewayId');
    const spare=extract(await ec2('CreateInternetGateway',named('internet-gateway','actions-spare')),'internetGatewayId');
    await ec2('AttachInternetGateway',{InternetGatewayId:edge,VpcId:alpha});
    const read=async id=>{const xml=await ec2('DescribeInternetGateways',{'InternetGatewayId.1':id});return {xml,vpc:extract(xml,'vpcId')??'',tags:tagsOf(xml)};};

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
    const waitRoute=path=>page.waitForURL(url=>url.hash.startsWith(path));
    const radio=id=>page.getByRole('radio',{name:'Select gateway '+id,exact:true});
    const actions=()=>btn('Actions');
    const item=name=>page.getByRole('menuitem',{name,exact:false});
    const reasonOf=async name=>{
      const element=item(name);
      await element.hover();
      return (await page.getByRole('tooltip').innerText().catch(()=>'')).trim();
    };
    const shot=async name=>{
      const dir=process.env.SCREENSHOTS_DIR;
      if(dir){await mkdir(dir,{recursive:true});await page.screenshot({path:join(dir,name+'.png'),fullPage:true});}
    };
    const list=async()=>{
      await page.goto(root+'#/vpc/internet-gateways'+q);
      await page.getByRole('heading',{name:'Internet gateways',level:1,exact:true}).waitFor();
      await page.getByText('actions-spare',{exact:true}).waitFor();
    };

    activeCase='actions need a selected gateway';
    await list();
    assert.ok(await actions().isDisabled(),'Actions was enabled with no selected gateway');

    activeCase='attached gateway: detach first, then manage tags';
    await radio(edge).check();
    await actions().click();
    assert.equal(await item('Attach to VPC').getAttribute('aria-disabled'),'true');
    assert.equal(await item('Delete internet gateway').getAttribute('aria-disabled'),'true');
    assert.notEqual(await item('Detach from VPC').getAttribute('aria-disabled'),'true');
    assert.notEqual(await item('Manage tags').getAttribute('aria-disabled'),'true');
    assert.match(await reasonOf('Delete internet gateway'),/Detach this gateway from its VPC before deleting it/);
    await shot('igw-actions-attached-en');
    await item('Manage tags').click();
    await waitRoute('#/vpc/internet-gateways/'+edge);
    await page.getByText('Detach this gateway from its VPC before deleting it.',{exact:true}).waitFor();
    const tags=page.getByRole('table',{name:'Tags',exact:true});
    await tags.getByText('actions-edge',{exact:true}).waitFor();
    assert.equal(await page.evaluate(()=>document.activeElement?.textContent?.includes('Tags')),true,'Manage tags did not focus the tag editor');

    await btn('Add tag').click();
    const add=dlg('Add tag');
    await add.getByRole('textbox',{name:'Tag key',exact:true}).fill('Team');
    await add.getByRole('textbox',{name:'Tag value',exact:true}).fill('ネットワーク');
    await btn('Save tag',add).click();
    await page.getByText('Confirmed saved tag change: Team',{exact:true}).waitFor();
    let saved=await read(edge);
    assert.deepEqual(saved.tags,[['Name','actions-edge'],['Team','ネットワーク']]);
    assert.equal(saved.vpc,alpha,'a tag change moved the attachment');

    await btn('Edit tag Name').click();
    const rename=dlg('Edit tag');
    await rename.getByRole('textbox',{name:'Tag value',exact:true}).fill('actions-core');
    await btn('Save tag',rename).click();
    await page.getByText('Confirmed saved tag change: Name',{exact:true}).waitFor();
    // The gateway list is read again, so the details show the new Name.
    await page.getByText('actions-core',{exact:true}).first().waitFor();
    await btn('Delete tag Team').click();
    await btn('Delete tag',dlg('Delete tag')).click();
    await page.getByText('Confirmed saved tag change: Team',{exact:true}).waitFor();
    saved=await read(edge);
    assert.deepEqual(saved.tags,[['Name','actions-core']]);
    assert.equal(saved.vpc,alpha);
    await shot('igw-tags-en');

    activeCase='detach and delete from the list menu';
    await btn('Back to internet gateways').click();
    await page.getByRole('heading',{name:'Internet gateways',level:1,exact:true}).waitFor();
    await page.getByRole('table',{name:'Regional internet gateways',exact:true}).getByText('actions-core',{exact:true}).waitFor();
    await radio(edge).check();
    await actions().click();
    await item('Detach from VPC').click();
    await btn('Detach',dlg('Detach from VPC')).click();
    await page.getByText('Removed the VPC attachment:',{exact:false}).waitFor();
    assert.equal((await read(edge)).vpc,'');
    await actions().click();
    assert.notEqual(await item('Delete internet gateway').getAttribute('aria-disabled'),'true');
    await item('Delete internet gateway').click();
    const remove=dlg('Delete internet gateway');
    await remove.getByRole('textbox').fill(edge);
    await btn('Delete',remove).click();
    await page.getByText('Deleted internet gateway:',{exact:false}).waitFor();
    assert.ok(!(await ec2('DescribeInternetGateways')).includes(edge),'deleted gateway is still saved');

    activeCase='attach a detached gateway from the list menu';
    await radio(spare).check();
    await actions().click();
    assert.equal(await item('Detach from VPC').getAttribute('aria-disabled'),'true');
    await item('Attach to VPC').click();
    const attach=dlg('Attach to VPC');
    await btn(/EC2-managed VPC/,attach).click();
    await page.getByRole('option',{name:/Actions beta/}).click();
    await btn('Attach',attach).click();
    await page.getByText('Saved the VPC attachment:',{exact:false}).waitFor();
    assert.equal((await read(spare)).vpc,beta);

    activeCase='Japanese at phone width';
    await page.setViewportSize({width:390,height:844});
    await page.evaluate(()=>localStorage.setItem('tenkacloud-simulator-locale','ja'));
    await page.reload();
    await page.getByRole('heading',{name:'インターネットゲートウェイ',level:1,exact:true}).waitFor();
    await page.getByText('actions-spare',{exact:true}).waitFor();
    await page.getByRole('radio',{name:'ゲートウェイを選択: '+spare,exact:true}).check();
    await btn('アクション').click();
    for(const name of ['VPC に接続','VPC から切断','タグを管理','インターネットゲートウェイを削除'])await item(name).waitFor();
    assert.match(await reasonOf('インターネットゲートウェイを削除'),/削除する前に、このゲートウェイを VPC から切断してください。/);
    assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth),'horizontal overflow at 390px');
    await shot('igw-actions-attached-ja-390');
    await item('タグを管理').click();
    await waitRoute('#/vpc/internet-gateways/'+spare);
    await page.getByRole('table',{name:'タグ',exact:true}).getByText('actions-spare',{exact:true}).waitFor();
    assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth),'horizontal overflow on details at 390px');
    await shot('igw-tags-ja-390');

    activeCase='exact writes';
    assert.deepEqual(writes.map(({action,region:r,...rest})=>{
      assert.equal(r,region);
      return [action,rest.InternetGatewayId??rest['ResourceId.1'],rest.VpcId??rest['Tag.1.Key']??'',rest['Tag.1.Value']];
    }),[
      ['CreateTags',edge,'Team','ネットワーク'],
      ['CreateTags',edge,'Name','actions-core'],
      ['DeleteTags',edge,'Team','ネットワーク'],
      ['DetachInternetGateway',edge,alpha,undefined],
      ['DeleteInternetGateway',edge,'',undefined],
      ['AttachInternetGateway',spare,beta,undefined],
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
