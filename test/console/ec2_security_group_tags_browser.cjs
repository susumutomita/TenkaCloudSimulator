'use strict';
// Optional acceptance for standalone security group tags: the Security groups
// page edits the tags of an EC2-managed group without changing its name,
// description or rules. Runs the exact committed bundle served by a fresh
// local simulator:
//   SIMULATOR_BINARY=dist/tenkacloud-simulator PLAYWRIGHT_MODULE=playwright \
//     node test/console/ec2_security_group_tags_browser.cjs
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
  const work=await mkdtemp(join(tmpdir(),'tcsim-sg-tags-'));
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
    const vpc=extract(await ec2('CreateVpc',{CidrBlock:'10.96.0.0/16'}),'vpcId');
    const group=extract(await ec2('CreateSecurityGroup',{VpcId:vpc,GroupName:'web',GroupDescription:'Web tier',
      'TagSpecification.1.ResourceType':'security-group','TagSpecification.1.Tag.1.Key':'Name','TagSpecification.1.Tag.1.Value':'tags-web'}),'groupId');
    const peer=extract(await ec2('CreateSecurityGroup',{VpcId:vpc,GroupName:'peer',GroupDescription:'Peer tier'}),'groupId');
    await ec2('AuthorizeSecurityGroupIngress',{GroupId:group,'IpPermissions.1.IpProtocol':'tcp','IpPermissions.1.FromPort':'443',
      'IpPermissions.1.ToPort':'443','IpPermissions.1.IpRanges.1.CidrIp':'10.96.1.0/24'});
    const groupXML=(xml,id)=>{
      const found=[...xml.matchAll(/<item>\s*<ownerId>[\s\S]*?<\/simulatorSecurityGroupMode>\s*<\/item>/g)].map(match=>match[0]);
      return found.find(text=>text.includes('<groupId>'+id+'</groupId>'))??'';
    };
    const read=async()=>{
      const xml=await ec2('DescribeSecurityGroups',{'Filter.1.Name':'vpc-id','Filter.1.Value.1':vpc});
      const own=groupXML(xml,group),other=groupXML(xml,peer);
      assert.ok(own&&other,'group missing from the VPC');
      return {xml,own,tags:tagsOf(own),peer:other};
    };
    const before=await read();
    assert.deepEqual(before.tags,[['Name','tags-web']]);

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
    const shot=async name=>{
      const dir=process.env.SCREENSHOTS_DIR;
      if(dir){await mkdir(dir,{recursive:true});await page.screenshot({path:join(dir,name+'.png'),fullPage:true});}
    };

    activeCase='security group tag editor';
    await page.goto(root+'#/vpc/security-groups/'+group+q+'&vpc='+vpc);
    await page.getByRole('heading',{name:'Security groups',level:1,exact:true}).waitFor();
    const tags=page.getByRole('table',{name:'Tags',exact:true});
    await tags.getByText('tags-web',{exact:true}).waitFor();
    assert.equal(await page.getByText('Security group tags',{exact:true}).count(),0,'the read-only tag table is still shown');
    await btn('Add tag').click();
    const add=dlg('Add tag');
    await add.getByRole('textbox',{name:'Tag key',exact:true}).fill('Team');
    await add.getByRole('textbox',{name:'Tag value',exact:true}).fill('ネットワーク & <edge>');
    await btn('Save tag',add).click();
    await page.getByText('Confirmed saved tag change: Team',{exact:true}).waitFor();
    await tags.getByText('ネットワーク & <edge>',{exact:true}).waitFor();
    let saved=await read();
    assert.deepEqual(saved.tags,[['Name','tags-web'],['Team','ネットワーク &amp; &lt;edge&gt;']]);

    await btn('Edit tag Name').click();
    const rename=dlg('Edit tag');
    await rename.getByRole('textbox',{name:'Tag value',exact:true}).fill('tags-core');
    await btn('Save tag',rename).click();
    await page.getByText('Confirmed saved tag change: Name',{exact:true}).waitFor();
    await tags.getByText('tags-core',{exact:true}).waitFor();
    await btn('Delete tag Team').click();
    await btn('Delete tag',dlg('Delete tag')).click();
    await page.getByText('Confirmed saved tag change: Team',{exact:true}).waitFor();
    assert.equal(await tags.getByText('Team',{exact:true}).count(),0);
    saved=await read();
    assert.deepEqual(saved.tags,[['Name','tags-core']]);
    const frame=text=>text.replace(/<tagSet>[\s\S]*?<\/tagSet>/,'');
    assert.equal(frame(saved.own),frame(before.own),'name, description or rules changed');
    assert.equal(saved.peer,before.peer,'another security group changed');
    // The rules editor still works after the tag changes.
    await page.getByRole('table',{name:'Inbound rules',exact:false}).first().getByText('10.96.1.0/24',{exact:true}).waitFor();
    await shot('sg-tags-en');

    activeCase='Japanese at phone width';
    await page.setViewportSize({width:390,height:844});
    await page.evaluate(()=>localStorage.setItem('tenkacloud-simulator-locale','ja'));
    await page.reload();
    await page.getByRole('heading',{name:'セキュリティグループ',level:1,exact:true}).waitFor();
    await page.getByRole('table',{name:'タグ',exact:true}).getByText('tags-core',{exact:true}).waitFor();
    await btn('タグを追加').waitFor();
    assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth),'horizontal overflow at 390px');
    await shot('sg-tags-ja-390');

    activeCase='exact writes';
    assert.deepEqual(writes.map(({action,region:r,...rest})=>{
      assert.equal(r,region);
      return [action,rest['ResourceId.1'],rest['Tag.1.Key'],rest['Tag.1.Value']];
    }),[
      ['CreateTags',group,'Team','ネットワーク & <edge>'],
      ['CreateTags',group,'Name','tags-core'],
      ['DeleteTags',group,'Team','ネットワーク & <edge>'],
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
