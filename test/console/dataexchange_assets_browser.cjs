'use strict';
// Optional acceptance for the AWS Data Exchange console panel at 1440x960
// (English) and 390x844 (Japanese). The API creates a source object, a data
// set, a revision and one WAITING job; the console then lists the data set,
// imports the object, renames the asset and cancels the waiting job, and the
// API reads each change back. Every width is checked for horizontal overflow,
// page errors and requests leaving the simulator. Runs the exact committed
// bundle served by a fresh local simulator; no CI step runs it:
//   SIMULATOR_BINARY=dist/tenkacloud-simulator PLAYWRIGHT_MODULE=playwright \
//     node test/console/dataexchange_assets_browser.cjs
const assert=require('node:assert/strict');
const {spawn}=require('node:child_process');
const {createHash}=require('node:crypto');
const {mkdtemp,mkdir,readFile,rm}=require('node:fs/promises');
const {join,resolve}=require('node:path');
const {tmpdir}=require('node:os');
const {setTimeout:sleep}=require('node:timers/promises');
const {chromium}=require(process.env.PLAYWRIGHT_MODULE);

const root='/_simulator/console/';
const body=Buffer.from(Array.from({length:300},(_,i)=>i%256));

async function run(){
  const work=await mkdtemp(join(tmpdir(),'tcsim-dx-console-'));
  const tokenPath=join(work,'test-token');
  const proc=spawn(resolve(process.env.SIMULATOR_BINARY),['--listen','127.0.0.1:0','--state',join(work,'state.db'),'--token-file',tokenPath],
    {cwd:work,env:{PATH:process.env.PATH,CI:'1'},stdio:['ignore','pipe','pipe']});
  const stopped=new Promise(resolve=>{
    proc.once('error',error=>resolve({error}));
    proc.once('exit',(code,signal)=>resolve({code,signal}));
  });
  let log='',browser,page,activeCase='start';
  const faults=[],outside=[],widths=[];
  for(const stream of [proc.stdout,proc.stderr])stream.on('data',chunk=>{log=(log+chunk).slice(-2048);});
  try{
    let port='';
    for(let i=0;!port&&i<100;i++){port=/http:\/\/127\.0\.0\.1:(\d+)/.exec(log)?.[1];if(!port)await sleep(80);}
    assert.ok(port,'candidate did not listen');
    const origin='http://127.0.0.1:'+port,token=(await readFile(tokenPath,'utf8')).trim();
    browser=await chromium.launch({headless:true,chromiumSandbox:true,executablePath:process.env.CHROMIUM_EXECUTABLE||undefined,
      args:['--disable-background-networking','--disk-cache-size=1']});
    const context=await browser.newContext({baseURL:origin,serviceWorkers:'block',viewport:{width:1440,height:960}});
    await context.route('**/*',route=>{
      const url=new URL(route.request().url());
      if(url.origin===origin)return route.continue();
      outside.push(url.origin);
      return route.abort();
    });
    assert.equal((await context.request.post('/_simulator/login',{form:{token},headers:{Origin:origin},maxRedirects:0})).status(),303);
    const bundle=await context.request.get(root+'app.js');
    assert.equal(bundle.status(),200);
    assert.equal(createHash('sha256').update(await bundle.body()).digest('hex'),require('../../tools/console/bundle-digests.json')['app.js']);
    const s3=async(path,data)=>{
      const response=await context.request.put(path,{data,headers:{Origin:origin,'X-Simulator-Service':'s3'}});
      assert.equal(response.status(),200,'PUT '+path+': '+await response.text());
    };
    const dx=async(method,path,data)=>{
      const response=await context.request.fetch(path,{method,data:data===undefined?undefined:JSON.stringify(data),
        headers:{Origin:origin,'X-Simulator-Service':'dataexchange','Content-Type':'application/json'}});
      const text=await response.text();
      assert.ok(response.status()<300,method+' '+path+': '+response.status()+' '+text);
      return text?JSON.parse(text):{};
    };
    await s3('/dx-ui-src');
    await s3('/dx-ui-src/data/a.bin',body);
    const set=(await dx('POST','/v1/data-sets',{AssetType:'S3_SNAPSHOT',Name:'console-set',Description:'browser check'})).Id;
    const revision=(await dx('POST','/v1/data-sets/'+set+'/revisions',{})).Id;
    const waiting=(await dx('POST','/v1/jobs',{Type:'IMPORT_ASSETS_FROM_S3',Details:{ImportAssetsFromS3:{DataSetId:set,RevisionId:revision,
      AssetSources:[{Bucket:'dx-ui-src',Key:'data/a.bin'}]}}})).Id;

    page=await context.newPage();page.setDefaultTimeout(10000);
    page.on('pageerror',error=>faults.push(String(error)));
    const btn=(name,scope=page)=>scope.getByRole('button',{name,exact:true});
    const shot=async name=>{
      const dir=process.env.SCREENSHOTS_DIR;
      if(dir){await mkdir(dir,{recursive:true});await page.screenshot({path:join(dir,name+'.png'),fullPage:true});}
    };
    const fits=async width=>{
      assert.ok(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth+1),'horizontal overflow at '+width+'px');
      widths.push(width);
    };
    const open=async(service,heading)=>{
      await page.goto(root+'#/catalog');
      await page.reload();
      await page.getByRole('button',{name:new RegExp('^'+service+' ')}).click();
      await page.getByRole('option',{name:/^AWS Data Exchange/}).click();
      await page.getByRole('heading',{name:heading,level:2,exact:true}).waitFor();
    };
    const choose=async(label,option)=>{
      await page.getByRole('button',{name:new RegExp('^'+label+' ')}).click();
      await page.getByRole('option',{name:new RegExp('^'+option)}).click();
    };

    activeCase='data set list at 1440';
    await open('Catalog service','Data Exchange assets');
    const sets=page.getByRole('table',{name:'Data sets',exact:true});
    await sets.getByRole('rowheader',{name:'console-set',exact:true}).waitFor();
    await page.getByRole('heading',{name:'Data sets (1)',level:2,exact:true}).waitFor();
    await fits(1440);

    activeCase='assets panel at 1440';
    await choose('Data set','console-set');
    await choose('Revision',revision);
    const assets=page.getByRole('table',{name:'Assets',exact:true}),jobs=page.getByRole('table',{name:'Jobs',exact:true});
    await jobs.getByRole('cell',{name:'WAITING',exact:true}).waitFor();
    await page.getByLabel('S3 bucket',{exact:true}).fill('dx-ui-src');
    await page.getByLabel('S3 object key',{exact:true}).fill('data/a.bin');
    await btn('Import from S3').click();
    await page.getByText('Import: COMPLETED',{exact:true}).waitFor();
    await assets.getByRole('rowheader',{name:'data/a.bin',exact:true}).waitFor();
    await assets.getByRole('cell',{name:'300',exact:true}).waitFor();
    const listed=(await dx('GET','/v1/data-sets/'+set+'/revisions/'+revision+'/assets')).Assets;
    assert.deepEqual(listed.map(a=>[a.Name,a.AssetDetails.S3SnapshotAsset.Size]),[['data/a.bin',300]]);
    await fits(1440);

    activeCase='rename and cancel at 1440';
    await assets.getByRole('radio',{name:'data/a.bin',exact:true}).check();
    await page.getByRole('textbox',{name:'New asset name',exact:true}).fill('console/renamed.bin');
    await btn('Rename').click();
    await page.getByText('Asset renamed',{exact:true}).waitFor();
    await assets.getByRole('rowheader',{name:'console/renamed.bin',exact:true}).waitFor();
    assert.equal((await dx('GET','/v1/data-sets/'+set+'/revisions/'+revision+'/assets/'+listed[0].Id)).Name,'console/renamed.bin');
    await btn('Cancel').click();
    await page.getByText('Job cancelled',{exact:true}).waitFor();
    await jobs.getByRole('cell',{name:'CANCELLED',exact:true}).waitFor();
    assert.equal((await dx('GET','/v1/jobs/'+waiting)).State,'CANCELLED');
    await fits(1440);
    await shot('dataexchange-en-1440');

    activeCase='Japanese at phone width';
    await page.setViewportSize({width:390,height:844});
    await page.evaluate(()=>localStorage.setItem('tenkacloud-simulator-locale','ja'));
    await open('カタログサービス','Data Exchange アセット');
    // The generic list keeps the model's resource name (Data sets) in every locale.
    await sets.getByRole('rowheader',{name:'console-set',exact:true}).waitFor();
    await fits(390);
    await choose('データセット','console-set');
    await choose('リビジョン',revision);
    await page.getByRole('table',{name:'アセット',exact:true}).getByRole('rowheader',{name:'console/renamed.bin',exact:true}).waitFor();
    await page.getByRole('table',{name:'ジョブ',exact:true}).getByRole('cell',{name:'CANCELLED',exact:true}).waitFor();
    await fits(390);
    await shot('dataexchange-ja-390');

    activeCase='cleanup';
    await dx('DELETE','/v1/data-sets/'+set+'/revisions/'+revision);
    await dx('DELETE','/v1/data-sets/'+set);
    assert.deepEqual((await dx('GET','/v1/jobs')).Jobs,[]);
    assert.deepEqual(faults,[]);
    assert.deepEqual(outside,[]);
  }catch(error){
    if(page&&process.env.SCREENSHOTS_DIR)await page.screenshot({path:join(process.env.SCREENSHOTS_DIR,'failure.png'),fullPage:true}).catch(()=>{});
    console.error('case: '+activeCase+'\npage errors: '+(faults.join('\n')||'none'));
    throw error;
  }finally{
    try{
      await browser?.close();
    }finally{
      proc.kill('SIGTERM');
      const timer=setTimeout(()=>proc.kill('SIGKILL'),10000);
      const result=await stopped;
      clearTimeout(timer);
      await rm(work,{recursive:true,force:true});
      if(result.error)throw result.error;
      assert.equal(result.code,0,'simulator failed to exit cleanly: '+(result.signal||result.code));
    }
  }
  console.log(JSON.stringify({result:'passed',widths,locales:['en','ja'],import:'COMPLETED',renamed:true,cancelled:true}));
}
run().catch(error=>{console.error(error);process.exitCode=1;});
