import assert from 'node:assert/strict';
import {test} from 'node:test';
import {appFabricDestinationOperations,appFabricIngestion,destinationRow,listDestinations} from '../src/appfabric-destinations.mjs';

const region='us-east-1';
const bundle='11111111-1111-4111-8111-111111111111', id='22222222-2222-4222-8222-222222222222';
const arn=`arn:aws:appfabric:us-east-1:000000000000:appbundle/${bundle}/ingestion/${id}`;
const service={model:'appfabric',operations:['CreateIngestion',...appFabricDestinationOperations]};
const ingestion={arn,bundle,id};
const d1=`${arn}/ingestiondestination/33333333-3333-4333-8333-333333333333`;
const d2=`${arn}/ingestiondestination/44444444-4444-4444-8444-444444444444`;
const s3={ingestionArn:arn,arn:d1,processingConfiguration:{auditLog:{schema:'ocsf',format:'json'}},
  destinationConfiguration:{auditLog:{destination:{s3Bucket:{bucketName:'audit',prefix:'okta'}}}}};
const stream={ingestionArn:arn,arn:d2,processingConfiguration:{auditLog:{schema:'raw',format:'parquet'}},
  destinationConfiguration:{auditLog:{destination:{firehoseStream:{streamName:'audit-stream'}}}}};

function recorder(...answers){
  const calls=[];
  const request=async(path,options)=>{
    calls.push({path,...options});
    const answer=answers.shift();
    if(!answer)throw Error('unexpected request '+path);
    if(answer.status)return {ok:false,status:answer.status,json:async()=>{if(answer.broken)throw Error('not json');return answer.body}};
    return {ok:true,status:200,json:async()=>answer};
  };
  return {request,calls};
}

test('only an ingestion of the selected Region with the list operation bound gets the panel',()=>{
  assert.deepEqual(appFabricIngestion(service,{kind:'ingestion'},{arn},region),ingestion);
  assert.equal(appFabricIngestion({...service,operations:['CreateIngestion']},{kind:'ingestion'},{arn},region),null);
  assert.equal(appFabricIngestion({...service,model:'s3'},{kind:'ingestion'},{arn},region),null);
  assert.equal(appFabricIngestion(service,{kind:'appBundle'},{arn},region),null);
  assert.equal(appFabricIngestion(service,{kind:'ingestion'},{arn},'eu-west-1'),null);
  assert.equal(appFabricIngestion(service,{kind:'ingestion'},null,region),null);
  for(const bad of [{arn:undefined},{arn:arn.replace('ingestion/','appauthorization/')},{arn:arn.replace(id,'x')},{arn:arn.replace('000000000000','1')},{arn:arn+'/more'},{arn:arn.replace('appfabric','s3')}])
    assert.equal(appFabricIngestion(service,{kind:'ingestion'},bad,region),null,JSON.stringify(bad));
});

test('rows keep only members of the ingestion they belong to',()=>{
  assert.deepEqual(destinationRow(s3,ingestion),{arn:d1,id:'33333333-3333-4333-8333-333333333333',target:'Amazon S3',name:'audit/okta',schema:'ocsf',format:'json',status:'',reason:''});
  assert.deepEqual(destinationRow({...stream,status:'Failed',statusReason:'S3 only'},ingestion),{arn:d2,id:'44444444-4444-4444-8444-444444444444',target:'Amazon Data Firehose',name:'audit-stream',schema:'raw',format:'parquet',status:'Failed',reason:'S3 only'});
  assert.equal(destinationRow({arn:d1},ingestion).target,'');
  for(const bad of [null,{},{...s3,arn:'arn:aws:appfabric:us-east-1:000000000000:appbundle/x/ingestion/y/ingestiondestination/z'},{...s3,ingestionArn:'arn:other'},
    {...s3,destinationConfiguration:{auditLog:{destination:{}}}},{...s3,arn:d1+'x'}])
    assert.throws(()=>destinationRow(bad,ingestion),/Invalid AppFabric ingestion destination/,JSON.stringify(bad));
});

test('every page and every destination is read through the owned REST paths',async()=>{
  const {request,calls}=recorder({ingestionDestinations:[{arn:d1}],nextToken:'page-2'},{ingestionDestinations:[{arn:d2}]},{ingestionDestination:s3},{ingestionDestination:stream});
  const rows=await listDestinations(request,region,ingestion,undefined);
  assert.deepEqual(rows.map(row=>row.id),['33333333-3333-4333-8333-333333333333','44444444-4444-4444-8444-444444444444']);
  const base=`/appbundles/${bundle}/ingestions/${id}/ingestiondestinations`;
  assert.deepEqual(calls.map(call=>call.path),[base,base+'?nextToken=page-2',base+'/33333333-3333-4333-8333-333333333333',base+'/44444444-4444-4444-8444-444444444444']);
  for(const call of calls){
    assert.equal(call.method,'GET');assert.equal(call.redirect,'error');
    assert.deepEqual(call.headers,{'X-Simulator-Service':'appfabric','X-Simulator-Region':region});
  }
});

test('an empty ingestion lists nothing and refusals are shown as the service reported them',async()=>{
  assert.deepEqual(await listDestinations(recorder({ingestionDestinations:[]}).request,region,ingestion),[]);
  await assert.rejects(listDestinations(recorder({status:404,body:{message:'The ingestion does not exist.'}}).request,region,ingestion),/The ingestion does not exist\./);
  await assert.rejects(listDestinations(recorder({status:500,broken:true}).request,region,ingestion),/AppFabric returned HTTP 500\./);
  await assert.rejects(listDestinations(recorder({}).request,region,ingestion),/Invalid AppFabric destination list/);
  await assert.rejects(listDestinations(recorder({ingestionDestinations:[{}]}).request,region,ingestion),/Invalid AppFabric ingestion destination/);
  // A repeated, empty or non-string token stops the loop instead of following it.
  await assert.rejects(listDestinations(recorder({ingestionDestinations:[{arn:d1}],nextToken:'a'},{ingestionDestinations:[{arn:d2}],nextToken:'a'}).request,region,ingestion),/Invalid AppFabric page token/);
  await assert.rejects(listDestinations(recorder({ingestionDestinations:[],nextToken:'a'}).request,region,ingestion),/Invalid AppFabric page token/);
  await assert.rejects(listDestinations(recorder({ingestionDestinations:[{arn:d1}],nextToken:7}).request,region,ingestion),/Invalid AppFabric page token/);
  const endless=async()=>({ok:true,status:200,json:async()=>({ingestionDestinations:[{arn:d1}],nextToken:String(Math.random())})});
  await assert.rejects(listDestinations(endless,region,ingestion),/more pages than an ingestion can hold/);
});

// The generic catalog lists ingestion destinations inside an ingestion inside
// an app bundle. The catalog is bundled from its JSX with the real helper
// modules and driven through a small hook runtime that reruns an effect when
// its dependencies change; Cloudscape components become plain named elements.
async function mountCatalog(request) {
  const {build} = await import('esbuild');
  const {fileURLToPath} = await import('node:url');
  const {readFileSync} = await import('node:fs');
  const {outputFiles} = await build({
    absWorkingDir:fileURLToPath(new URL('..',import.meta.url)), entryPoints:['src/catalog.jsx'],
    bundle:true, platform:'node', format:'cjs', write:false, loader:{'.css':'empty'},
    external:['react','react-dom','react/jsx-runtime','@cloudscape-design/*'],
    plugins:[{name:'locale',setup(b){
      b.onResolve({filter:/\/i18n\.jsx$/},()=>({path:'i18n',namespace:'locale'}));
      b.onLoad({filter:/.*/,namespace:'locale'},()=>({contents:'export const useLocale=()=>({t:en=>en});',loader:'js'}));
    }}],
  });
  let slots=[], cursor=0, effects=[];
  const same=(a,b)=>a&&b&&a.length===b.length&&a.every((x,i)=>Object.is(x,b[i]));
  const react={
    createElement:(type,props,...children)=>['CatalogViewBody','SelectableTable'].includes(type?.name)?type({...props,children}):{type,props:{...props,children:children.flat(Infinity)}},
    Fragment:'fragment',
    useState(initial){const i=cursor++;if(!slots[i])slots[i]={value:typeof initial==='function'?initial():initial};return [slots[i].value,v=>{slots[i].value=typeof v==='function'?v(slots[i].value):v}]},
    useRef(value){const i=cursor++;return slots[i]||(slots[i]={current:value})},
    useMemo(fn,deps){const i=cursor++;if(!slots[i]||!deps||!same(slots[i].deps,deps))slots[i]={deps,value:fn()};return slots[i].value},
    useCallback(fn,deps){return react.useMemo(()=>fn,deps)},
    useLayoutEffect(fn,deps){react.useEffect(fn,deps)},
    useEffect(fn,deps){const i=cursor++;if(!slots[i]||!deps||!same(slots[i].deps,deps)){const old=slots[i];slots[i]={deps,cleanup:old?.cleanup};effects.push(()=>{old?.cleanup?.();slots[i].cleanup=fn()})}},
  };
  const module={exports:{}};
  Function('require','module','exports',outputFiles[0].text)(id=>id==='react'?react:id.startsWith('@cloudscape-design/components/')?{__esModule:true,default:id.split('/').pop()}:{},module,module.exports);
  const props={region,request,catalog:{descriptors:'/descriptors'},onSaving:()=>{}};
  let tree;
  const render=()=>{for(let pass=0;pass<5;pass++){cursor=0;tree=module.exports.default(props);if(!effects.length)break;for(const effect of effects.splice(0))effect()}return tree};
  const settle=async()=>{for(let i=0;i<12;i++){await new Promise(resolve=>setImmediate(resolve));render()}};
  const walk=(node,out)=>{
    if(Array.isArray(node))node.forEach(item=>walk(item,out));
    else if(node&&typeof node==='object'&&'props' in node){out.push(node);for(const value of Object.values(node.props))walk(value,out)}
    return out;
  };
  const nodes=(...from)=>walk(from.length?from[0]:render(),[]);
  const text=node=>[node].flat(Infinity).map(n=>typeof n==='string'?n:n&&typeof n==='object'&&'props' in n?text(n.props.children):'').join('');
  const select=label=>nodes().find(n=>n.type==='form-field'&&n.props.label===label)?.props.children.find(n=>n?.type==='select');
  render();await settle();
  return {nodes,text,select,settle,
    async tab(kind){nodes().find(n=>n.type==='tabs').props.onChange({detail:{activeTabId:kind}});await settle()},
    async choose(label,value){select(label).props.onChange({detail:{selectedOption:{value}}});await settle()},
    table:()=>nodes().find(n=>n.type==='table'),
    async click(name,within=nodes()){const button=within.find(n=>n.type==='button'&&text(n.props.children)===name);assert.ok(button&&!button.props.disabled,name);button.props.onClick();await settle()},
  };
}

test('the catalog lists, deletes and creates ingestion destinations within the chosen app bundle and ingestion',async()=>{
  const {readFileSync} = await import('node:fs');
  const descriptor=JSON.parse(readFileSync(new URL('../tests/fixtures/catalog-descriptors.json',import.meta.url),'utf8')).services.find(s=>s.model==='appfabric');
  const base='arn:aws:appfabric:us-east-1:000000000000:appbundle/';
  const b1=base+bundle, b2=base+'55555555-5555-4555-8555-555555555555';
  const i1=b1+'/ingestion/'+id, i2=b2+'/ingestion/66666666-6666-4666-8666-666666666666';
  const owned={[b1]:[i1],[b2]:[i2]};
  let destinations={[i1]:[i1+'/ingestiondestination/33333333-3333-4333-8333-333333333333'],[i2]:[i2+'/ingestiondestination/44444444-4444-4444-8444-444444444444']};
  const sent=[];
  const request=async(path,options)=>{
    if(path==='/descriptors')return {ok:true,json:async()=>({services:[descriptor]})};
    // Each path segment is one URI member, so an ARN arrives encoded in one segment.
    const segments=path.split('?')[0].split('/').slice(1).map(decodeURIComponent);
    sent.push(options.method+' /'+segments.join('/'));
    const json=value=>({ok:true,status:200,text:async()=>JSON.stringify(value)});
    const [root,bundleArn,ingestions,ingestion,list,destination,...rest]=segments;
    if(root==='appbundles'&&segments.length===1)return json({appBundleSummaryList:[{arn:b1},{arn:b2}]});
    if(root==='appbundles'&&ingestions==='ingestions'&&segments.length===3&&owned[bundleArn])return json({ingestions:owned[bundleArn].map(arn=>({arn}))});
    if(root==='appbundles'&&ingestions==='ingestions'&&list==='ingestiondestinations'&&!rest.length&&owned[bundleArn]?.includes(ingestion)){
      if(options.method==='GET'&&!destination)return json({ingestionDestinations:destinations[ingestion].map(arn=>({arn}))});
      if(options.method==='DELETE'){destinations={...destinations,[ingestion]:destinations[ingestion].filter(arn=>arn!==destination)};return json({})}
    }
    // What the service answers for a path whose bundle or ingestion is missing or not its owner.
    throw Error('Request failed for '+options.method+' '+path);
  };
  const ui=await mountCatalog(request);
  assert.deepEqual(sent.splice(0),['GET /appbundles']);
  await ui.tab('ingestionDestination');
  assert.deepEqual(sent.splice(0),['GET /appbundles','GET /appbundles/'+b1+'/ingestions','GET /appbundles/'+b1+'/ingestions/'+i1+'/ingestiondestinations']);
  assert.deepEqual(ui.select('App bundle').props.options.map(o=>o.value),[b1,b2]);
  assert.equal(ui.select('App bundle').props.selectedOption.value,b1);
  assert.deepEqual(ui.select('Ingestion').props.options.map(o=>o.value),[i1]);
  assert.deepEqual(ui.table().props.items,[{arn:destinations[i1][0]}]);
  // The bundle is chosen, not typed as a list member.
  assert.equal(ui.nodes().some(n=>n.props?.controlId==='catalog-scope-appBundleIdentifier'),false);
  await ui.choose('App bundle',b2);
  assert.deepEqual(sent.splice(0),['GET /appbundles','GET /appbundles/'+b2+'/ingestions','GET /appbundles/'+b2+'/ingestions/'+i2+'/ingestiondestinations']);
  assert.deepEqual(ui.select('Ingestion').props.options.map(o=>o.value),[i2]);
  const victim=destinations[i2][0];
  ui.table().props.onSelectionChange({detail:{selectedItems:[ui.table().props.items[0]]}});await ui.settle();
  await ui.click('Delete');
  const modal=ui.nodes().find(n=>n.type==='modal');
  await ui.click('Delete',ui.nodes(modal.props.footer));
  assert.deepEqual(sent.splice(0),['DELETE /appbundles/'+b2+'/ingestions/'+i2+'/ingestiondestinations/'+victim,
    'GET /appbundles','GET /appbundles/'+b2+'/ingestions','GET /appbundles/'+b2+'/ingestions/'+i2+'/ingestiondestinations']);
  assert.deepEqual(ui.table().props.items,[]);
  assert.ok(ui.nodes().some(n=>n.type==='alert'&&ui.text(n.props.children)==='Resource deleted.'));
  // The create form asks for neither the bundle nor the ingestion.
  await ui.click('Create ingestion destination');
  const fields=ui.nodes().filter(n=>typeof n.props?.controlId==='string'&&n.props.controlId.startsWith('catalog-field-')).map(n=>n.props.controlId);
  assert.ok(fields.length>0);
  assert.equal(fields.some(name=>/appBundleIdentifier|ingestionIdentifier/.test(name)),false,fields.join());
});

test('the ingestion list of the catalog takes the bundle as its parent and offers no grandparent',async()=>{
  const {readFileSync} = await import('node:fs');
  const descriptor=JSON.parse(readFileSync(new URL('../tests/fixtures/catalog-descriptors.json',import.meta.url),'utf8')).services.find(s=>s.model==='appfabric');
  const b1='arn:aws:appfabric:us-east-1:000000000000:appbundle/'+bundle;
  const sent=[];
  const request=async(path,options)=>{
    if(path==='/descriptors')return {ok:true,json:async()=>({services:[descriptor]})};
    const segments=path.split('?')[0].split('/').slice(1).map(decodeURIComponent);sent.push(options.method+' /'+segments.join('/'));
    const body=segments.join(' ')==='appbundles'?{appBundleSummaryList:[{arn:b1}]}:segments.join(' ')==='appbundles '+b1+' ingestions'?{ingestions:[{arn}]}:null;
    if(!body)throw Error('Request failed for '+path);
    return {ok:true,status:200,text:async()=>JSON.stringify(body)};
  };
  const ui=await mountCatalog(request);
  sent.splice(0);
  await ui.tab('ingestion');
  assert.deepEqual(sent,['GET /appbundles','GET /appbundles/'+b1+'/ingestions']);
  assert.equal(ui.select('App bundle').props.selectedOption.value,b1);
  assert.equal(ui.nodes().filter(n=>n.type==='form-field'&&n.props.label==='App bundle').length,1);
  assert.deepEqual(ui.table().props.items,[{arn}]);
});

test('a slower answer for an earlier app bundle does not replace the destinations of the bundle chosen after it',async()=>{
  const {readFileSync} = await import('node:fs');
  const descriptor=JSON.parse(readFileSync(new URL('../tests/fixtures/catalog-descriptors.json',import.meta.url),'utf8')).services.find(s=>s.model==='appfabric');
  const base='arn:aws:appfabric:us-east-1:000000000000:appbundle/';
  const b1=base+bundle, b2=base+'55555555-5555-4555-8555-555555555555';
  const i1=b1+'/ingestion/'+id, i2=b2+'/ingestion/66666666-6666-4666-8666-666666666666';
  const owned={[b1]:[i1],[b2]:[i2]};
  const destinations={[i1]:[i1+'/ingestiondestination/33333333-3333-4333-8333-333333333333'],[i2]:[i2+'/ingestiondestination/44444444-4444-4444-8444-444444444444']};
  // The first destination list of the first bundle's ingestion answers only when released.
  let release, slow=true;
  const held=new Promise(resolve=>{release=resolve});
  const request=async(path,options)=>{
    if(path==='/descriptors')return {ok:true,json:async()=>({services:[descriptor]})};
    const segments=path.split('?')[0].split('/').slice(1).map(decodeURIComponent);
    const json=value=>({ok:true,status:200,text:async()=>JSON.stringify(value)});
    const [root,bundleArn,ingestions,ingestion,list,destination]=segments;
    if(root==='appbundles'&&segments.length===1)return json({appBundleSummaryList:[{arn:b1},{arn:b2}]});
    if(root==='appbundles'&&ingestions==='ingestions'&&segments.length===3&&owned[bundleArn])return json({ingestions:owned[bundleArn].map(arn=>({arn}))});
    if(root==='appbundles'&&list==='ingestiondestinations'&&!destination&&options.method==='GET'&&owned[bundleArn]?.includes(ingestion)){
      const answer=json({ingestionDestinations:destinations[ingestion].map(arn=>({arn}))});
      if(ingestion===i1&&slow){slow=false;await held}
      return answer;
    }
    throw Error('Request failed for '+options.method+' '+path);
  };
  const ui=await mountCatalog(request);
  await ui.tab('ingestionDestination');
  assert.equal(ui.select('App bundle').props.selectedOption.value,b1);
  await ui.choose('App bundle',b2);
  assert.deepEqual(ui.table().props.items,[{arn:destinations[i2][0]}]);
  release();await ui.settle();
  assert.equal(ui.select('App bundle').props.selectedOption.value,b2);
  assert.equal(ui.select('Ingestion').props.selectedOption.value,i2);
  assert.deepEqual(ui.table().props.items,[{arn:destinations[i2][0]}]);
  assert.equal(ui.nodes().some(n=>n.type==='alert'),false);
});
