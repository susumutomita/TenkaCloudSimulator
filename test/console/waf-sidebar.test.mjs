import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import vm from 'node:vm';
import {isSystemsManagerRoute,serviceAvailable,serviceFromHash,serviceProduct,systemsManagerSections} from '../../tools/console/src/console-navigation.mjs';
import {vpcConsoleRoute} from '../../tools/console/src/ec2-vpc-navigation.mjs';

// Execute the actual sidebar expressions without replacing React/Cloudscape UI
// acceptance. Keep the service menu independent from optional identity controls.
const source=readFileSync(new URL('../../tools/console/src/main.jsx',import.meta.url),'utf8');
const line=source.split('\n').find(line=>line.includes('navigation={<SideNavigation'));
assert.ok(line);
const items=line.match(/ items=\{(\[.*\])\}\/?>/)[1];
const follow=line.match(/ onFollow=\{(e=>\{.*?\})\} items=/)[1];
function sidebar(service,identitySelection,capabilities={}){
 const destinations=[],opened=[];
 const ssmSections=systemsManagerSections(capabilities,'us-west-2');
 const context=vm.createContext({service,identitySelection,capabilities,serviceAvailable,serviceFromHash,vpcConsoleRoute,isSystemsManagerRoute,ssmSections,
  inCloudWatch:serviceProduct(service)==='cloudwatch',principal:'dummy',t:english=>english,
  amplifyPage:false,navigate:value=>destinations.push(value),open:(...args)=>opened.push(args)});
 return {items:JSON.parse(JSON.stringify(vm.runInContext(items,context))),
  follow:vm.runInContext('('+follow+')',context),destinations,opened};
}
for(const identitySelection of [true,false]){
 test(`WAF service links remain independent of identity controls (${identitySelection})`,()=>{
  const s=sidebar('wafv2',identitySelection);
  assert.deepEqual(s.items.filter(item=>item.type==='link').map(item=>[item.text,item.href]),[['Web ACLs','#/wafv2']]);
  assert.equal(s.items.some(item=>item.href==='#/cfn'),false);
  assert.equal(s.items.some(item=>item.type==='section'),identitySelection);
  let prevented=0;
  for(const href of ['#/wafv2','#'])s.follow({preventDefault:()=>prevented++,detail:{href}});
  assert.equal(prevented,2);
  assert.deepEqual(s.destinations,['wafv2','wafv2']);
  assert.deepEqual(s.opened,[]);
  const parameters=sidebar('ssm',identitySelection,{services:{ssm:{}}});
  for(const href of ['#/ssm','#/parameters'])parameters.follow({preventDefault(){},detail:{href}});
  assert.deepEqual(parameters.destinations,['ssm','ssm']);
  assert.equal(parameters.items[0].href,'#/parameters?region=us-west-2');
  assert.equal(parameters.items.some(item=>serviceFromHash(item.href)==='ssm-documents'),false);
  const capabilities={services:{ssm:{documentManagement:{definitionOnly:true,execution:false,operations:['ListDocuments','ListDocumentVersions','GetDocument']}}}};
  const documentLink=sidebar('ssm',identitySelection,capabilities);
  const href=documentLink.items.find(item=>item.text==='Documents')?.href;
  assert.equal(href,'#/ssm-documents?region=us-west-2');
  documentLink.follow({preventDefault(){},detail:{href}});
  assert.deepEqual(documentLink.destinations,['ssm-documents']);
  for(const [service,href] of [['cfn','#/cfn'],['apigateway','#/apigateway']]){
   assert.equal(sidebar(service,identitySelection).items[0].href,href);
  }
 });
}
