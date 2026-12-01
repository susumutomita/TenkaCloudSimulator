const {JSDOM,VirtualConsole}=require(process.env.JSDOM_MODULE);
const {readFileSync}=require('node:fs');
const {createHash}=require('node:crypto');
const assert=require('node:assert/strict');

const {endpoint,cookie,name,expected,populated,plain,asset}=JSON.parse(readFileSync(0,'utf8'));
assert.equal(new URL(endpoint).hostname,'127.0.0.1');
const sleep=ms=>new Promise(resolve=>setTimeout(resolve,ms));
async function until(find,message) {
 for(const end=Date.now()+5000;Date.now()<end;){
  const value=find();if(value)return value;
  await sleep(20);
 }
 assert.fail(message);
}
async function network(path,init={}) {
 const url=new URL(path,endpoint);
 assert.equal(url.origin,endpoint);
 const headers=new Headers(init.headers);
 headers.set('Cookie',cookie);
 // Preserve cancellation when crossing JSDOM's DOM and Node's fetch realms.
 const signal=init.signal;
 const bridge=signal?new AbortController():null;
 const abort=()=>bridge.abort(signal.reason);
 if(signal?.aborted)abort();else signal?.addEventListener('abort',abort,{once:true});
 try{return await fetch(url,{...init,headers,signal:bridge?.signal,redirect:'error'})}
 finally{signal?.removeEventListener('abort',abort)}
}

(async()=>{
 const [html,bundle]=await Promise.all(['','app.js'].map(tail=>network('/_simulator/console/'+tail).then(async r=>{
  assert.equal(r.status,200);
  return r.text();
 })));
 assert.equal(createHash('sha256').update(bundle).digest('hex'),asset);
 const dom=new JSDOM(html,{url:endpoint+'/_simulator/console/#/sqs',runScripts:'outside-only',
  pretendToBeVisual:true,virtualConsole:new VirtualConsole()});
 const w=dom.window,d=w.document,receipts=[];
 let attributesSeen=0;
 try {
  Object.assign(w,{TextEncoder,TextDecoder,
   matchMedia:()=>({matches:false,addListener(){},removeListener(){},addEventListener(){},removeEventListener(){}}),
   ResizeObserver:class {observe(){} unobserve(){} disconnect(){}},
   IntersectionObserver:class {observe(){} unobserve(){} disconnect(){}},scrollTo(){}});
  w.localStorage.setItem('tenkacloud-simulator-locale','en');
  w.HTMLElement.prototype.scrollIntoView=function(){};
  w.fetch=async(path,init={})=>{
   const url=new URL(path,endpoint);
   assert.equal(url.origin,endpoint);
   assert.ok(['GET','POST'].includes(init.method||'GET'));
   const target=new Headers(init.headers).get('X-Amz-Target');
   if(url.pathname==='/')assert.ok(['ListQueues','GetQueueAttributes','GetQueueUrl','ReceiveMessage']
    .some(action=>target==='AmazonSQS.'+action));
   const response=await network(path,init);
   if(target!=='AmazonSQS.ReceiveMessage'||!response.ok)return response;
   const reply=await response.clone().json();
   for(const message of reply.Messages||[]){
    receipts.push(message.ReceiptHandle);
    if(message.MessageId===populated){
     for(const [name,type,value] of expected){
      const attr=message.MessageAttributes[name];
      assert.equal(attr.DataType,type);
      assert.equal(attr.StringValue??attr.BinaryValue,value);
     }
     assert.ok(message.Attributes.SentTimestamp);
     attributesSeen++;
    }else {
     assert.equal(message.MessageId,plain);
     assert.equal(Object.keys(message.MessageAttributes||{}).length,0);
    }
   }
   return response;
  };
  w.eval(bundle);
  const button=label=>[...d.querySelectorAll('button')].find(b=>b.textContent.trim()===label&&!b.disabled);
  const has=text=>d.body.textContent.includes(text);
  const selection=id=>d.querySelector('input[type=radio][aria-label="Select message '+id+'"]');
  const body=value=>[...d.querySelectorAll('textarea')].find(t=>t.readOnly&&t.value===value);
  const detailTable=()=>[...d.querySelectorAll('table')].find(t=>[...t.querySelectorAll('th')].map(h=>h.textContent.trim()).join('|')==='Name|Type|Value');
  (await until(()=>[...d.querySelectorAll('a')].find(a=>a.textContent.trim()===name),'queue missing')).click();
  (await until(()=>button('Send and receive messages'),'message route missing')).click();
  (await until(()=>button('Poll for messages'),'poll missing')).click();
  (await until(()=>selection(populated),'populated message missing')).click();
  await until(()=>body('populated body'),'selected body missing');
  assert.equal(attributesSeen,1,'native response did not contain the typed fixture');
  assert.equal(receipts.length,2,'native poll did not return both messages');
  const table=await until(detailTable,'native MessageAttributes were returned but the selected details omit Name / Type / Value');
  const rows=[...table.querySelectorAll('tbody tr')].map(tr=>[...tr.querySelectorAll('td')].map(td=>td.textContent.trim()));
  assert.deepEqual(rows,expected);
  assert.ok(!table.querySelector('b'),'attribute display interpreted literal angle brackets as markup');
  assert.ok(has('Binary values are shown as Base64.'));
  for(const receipt of receipts){
   assert.equal(typeof receipt,'string');
   assert.ok(![d.documentElement.outerHTML,w.location.href,JSON.stringify(w.localStorage),JSON.stringify(w.sessionStorage)]
    .some(value=>value.includes(receipt)),'opaque receipt unexpectedly rendered or persisted');
  }
  selection(plain).click();
  await until(()=>body('plain body')&&has('No message attributes.'),'plain selection retained or omitted attribute state');
  assert.equal(detailTable(),undefined);
  assert.ok(!has(expected[2][2]));
  button('Poll for messages').click();
  await until(()=>has('No messages returned by this poll.'),'empty poll missing');
  assert.ok(!body('plain body')&&!has('No message attributes.')&&!detailTable());
 }finally{w.close()}
})().catch(e=>{console.error(e);process.exitCode=1});
