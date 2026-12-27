import test from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {createHash} from 'node:crypto';
import {alarmPageSize, cloudWatchMetrics} from '../../tools/console/src/cloudwatch-metrics.mjs';
import {serviceAvailable} from '../../tools/console/src/console-navigation.mjs';

const ns = 'http://monitoring.amazonaws.com/doc/2010-08-01/';
const region = 'us-east-1';
function element(localName, ...children) {
  const leaf = typeof children[0] === 'string';
  return {localName, namespaceURI: ns, textContent: leaf ? children[0] : '', children: leaf ? [] : children};
}
function envelope(action, ...nodes) {
  return {documentElement: element(action + 'Response', element(action + 'Result', ...nodes),
    element('ResponseMetadata', element('RequestId','local-cloudwatch')))};
}
const start='2026-11-28T12:01:00Z', end='2026-11-28T12:02:00Z';
const name='size', metric='QueueSize';
const alarm = element('member', ...Object.entries({
  AlarmName:name,AlarmArn:'arn:aws:cloudwatch:us-east-1:000000000000:alarm:'+name,
  StateValue:'OK',Statistic:'Average',Period:'60',Namespace:'Training/Test',MetricName:metric,Unit:'Count',
  ComparisonOperator:'LessThanThreshold',Threshold:'3',StateReason:'Local evaluator',StateReasonData:JSON.stringify({
    Start:start,End:end,Statistic:'Average'}),
}).map(([key,v])=>element(key,v)), element('Dimensions',element('member',element('Name','Node'),element('Value','west'))));
function setup(document) {
  const sent=[];
  const api=cloudWatchMetrics(async (path, options) => {
    sent.push({path,...options});
    return new Response('<placeholder/>',{headers:{'Content-Type':'text/xml; charset=utf-8'}});
  },region,()=>document);
  return {sent,api};
}

test('named read preserves the canonical resource and queries its exact evaluated series',async()=>{
  const signal=new AbortController().signal;
  const {api,sent}=setup(envelope('DescribeAlarms',element('MetricAlarms',alarm)));
  const a=await api.named(name,signal);
  assert.deepEqual(Object.fromEntries(sent[0].body),{Action:'DescribeAlarms',Version:'2010-08-01','AlarmNames.member.1':name});
  const points=setup(envelope('GetMetricStatistics',element('Label',metric),element('Datapoints',
    element('member',element('Unit','Count'),element('Timestamp',start),element('Average','0')))));
  assert.equal(await points.api.measurement(a,signal),0);
  assert.deepEqual(Object.fromEntries(points.sent[0].body),{Action:'GetMetricStatistics',Version:'2010-08-01',
    Namespace:'Training/Test',MetricName:metric,Unit:'Count',Period:'60',StartTime:'2026-11-28T12:01:00.000Z',
    EndTime:'2026-11-28T12:02:00.000Z','Statistics.member.1':'Average','Dimensions.member.1.Name':'Node','Dimensions.member.1.Value':'west'});
  assert.equal(points.sent[0].path,'/');
  assert.equal(points.sent[0].headers['X-Simulator-Service'],'monitoring');
  assert.equal(points.sent[0].headers['X-Simulator-Region'],region);
  const blank=setup(envelope('GetMetricStatistics',element('Label',metric),element('Datapoints')));
  assert.equal(await blank.api.measurement(a,signal),null);
  const wrong=setup(envelope('GetMetricStatistics',element('Label',metric),element('Datapoints',
    element('member',element('Unit','Seconds'),element('Timestamp',start),element('Average','0')))));
  await assert.rejects(wrong.api.measurement(a,signal));
});

test('statistic scalars require finite decimal XML values and preserve signed zero and exponents', async()=>{
  const signal=new AbortController().signal;
  const selected=await setup(envelope('DescribeAlarms',element('MetricAlarms',alarm))).api.named(name,signal);
  function measure(text) {
    const point=element('member',element('Unit','Count'),element('Timestamp',start),element('Average',text));
    return setup(envelope('GetMetricStatistics',element('Label',metric),element('Datapoints',point))).api.measurement(selected,signal);
  }
  for(const text of ['', ' ', '\t', '0x10', '0b1', '1_000', '5e', 'NaN', 'Infinity', '1e999']) {
    await assert.rejects(measure(text),/Invalid CloudWatch response/);
  }
  assert.ok(Object.is(await measure('-0'),-0));
  assert.equal(await measure('+0'),0);
  assert.equal(await measure('-2.5E-4'),-0.00025);
  assert.equal(await measure('9e+15'),9e15);
});

test('duplicate/foreign selection, wrong XML namespace and a repeated cursor are refused',async()=>{
  const signal=new AbortController().signal;
  const many=setup(envelope('DescribeAlarms',element('MetricAlarms',alarm,alarm)));
  await assert.rejects(many.api.list('',signal));
  const item=setup(envelope('DescribeAlarms',element('MetricAlarms',alarm)));
  await assert.rejects(item.api.named('other',signal));
  const bad=envelope('DescribeAlarms',element('MetricAlarms',alarm));
  bad.documentElement.children[0].namespaceURI='';
  await assert.rejects(setup(bad).api.named(name,signal));
  const page=setup(envelope('DescribeAlarms',element('MetricAlarms'),element('NextToken','opaque')));
  await assert.rejects(page.api.list('opaque',signal));
  assert.equal(page.sent[0].body.get('MaxRecords'),String(alarmPageSize));
});

test('capability and aborted read never issue an unadvertised or retired request',async()=>{
  const cap = {services:{cloudwatch:{alarms:true,console:true,operations:['DescribeAlarms','GetMetricStatistics']}}};
  assert.ok(serviceAvailable('cloudwatch',cap));
  assert.equal(serviceAvailable('cloudwatch',{services:{cloudwatch:{...cap.services.cloudwatch,console:false}}}),false);
  assert.equal(serviceAvailable('cloudwatch',{services:{cloudwatch:{...cap.services.cloudwatch,operations:['PutMetricData','GetMetricStatistics']}}}),false);
  const {api,sent}=setup(null);
  await assert.rejects(api.list('',AbortSignal.abort()));
  assert.equal(sent.length,0);
});

// The cumulative shell must retain one semantic navigation/breadcrumb owner.
test('CloudWatch preserves the existing shell navigation without duplicate JSX props', () => {
  const shell=readFileSync(new URL('../../tools/console/src/main.jsx',import.meta.url),'utf8');
  const layout=shell.slice(shell.indexOf('<AppLayout'),shell.indexOf('content={!ready'));
  assert.equal((layout.match(/\bnavigation=\{/g)||[]).length,1);
  assert.equal((layout.match(/\bbreadcrumbs=\{/g)||[]).length,1);
  for(const id of ['cloudwatch','codestar-notifications','cloudfront','elasticloadbalancing','autoscaling-plans','support','gcp-trace']) {
    assert.ok(shell.includes("service==='"+id+"'"),id+' view is retained');
  }
  const nav=layout.split('\n').find(line=>line.trimStart().startsWith('navigation={')).trim();
  // Normalize only the exact expressions for the reviewed named views
  // before checking the original unrelated navigation fingerprint.
  const unchanged = [
    ["service==='connect-health-appointments'?[{type:'link',text:t('Appointment practice','予約の練習'),href:'#/connect-health-appointments'}]:", ""],
    ["service==='connect-decisions'?[{type:'link',text:t('Shortage insights','在庫不足のインサイト'),href:'#/connect-decisions'}]:", ""],
    ["service==='repostspace-member'?[{type:'link',text:t('Channel questions','チャンネルの質問'),href:'#/repostspace-member'}]:", ""],
    ["service==='codecatalyst'?[{type:'link',text:t('Projects','プロジェクト'),href:'#/codecatalyst'}]:", ""],
    ["service==='claude-platform'?[{type:'link',text:t('Workspaces','ワークスペース'),href:'#/claude-platform'}]:", ""],
    ["href:amplifyHref||kinesisHref", "href:kinesisHref"],
    ["activeHref={amplifyPage?amplifyHref:", "activeHref={"],
    ["amplifyPage?(amplifyHref?[{type:'link',text:amplifyApplications,href:amplifyHref}]:[]):", ""],
    ["items={amplifyPage?amplifyBreadcrumbs():", "items={"],
    ["else if(amplifyPage){if(href==='#/home')navigate('home');else if(amplifyHref&&href===amplifyHref)navigate('amplify')}", ""],
    ["href:kinesisHref||ssmSections", "href:ssmSections"],
    ["activeHref={service==='kinesis'?kinesisHref:", "activeHref={"],
    ["service==='kinesis'?(kinesisHref?[{type:'link',text:t('Data streams','データストリーム'),href:kinesisHref}]:[]):", ""],
    ["href:service==='kinesis'?(kinesisHref||'#'):", "href:"],
    ["else if(service==='kinesis'){const target=serviceFromHash(href);if(target)navigate(target)}", ""],
    ["service==='imagebuilder'?imageBuilderDefinitionsHref(region):", ""],
    ["service==='imagebuilder'?(imageBuilderCurrent?[{type:'link',text:t('Saved definitions','保存済みの設定'),href:imageBuilderDefinitionsHref(region)}]:[]):", ""],
    ["href:service==='imagebuilder'?(imageBuilderDefinitionsHref(region)||'#'):", "href:"],
    ["service==='cloudtrail'?cloudTrailTrailsHref(region):cloudWatchActive", "cloudWatchActive"],
    ["service==='cloudtrail'?(trailCurrent?[{type:'link',text:trailHistoryOnly?t('Event history','イベント履歴'):t('Trails','証跡'),href:cloudTrailTrailsHref(region)}]:[]):", ""],
    ["href:service==='cloudtrail'?(cloudTrailTrailsHref(region)||'#'):", "href:"],
    ["ssmSections[0]?.href||(inCloudWatch?cloudWatchParent:null)||", ""],
    ["isSystemsManagerRoute(service)?ssmActive?.href:", "service==='ssm'?'#/parameters':"],
    ["isSystemsManagerRoute(service)?ssmSections.map(({href,en,ja})=>({type:'link',text:t(en,ja),href})):", "(service==='ssm'||service==='ssm-documents')?[{type:'link',text:t('Parameter Store','Parameter Store'),href:'#/parameters'},...(serviceAvailable('ssm-documents',capabilities)?[{type:'link',text:t('Documents','ドキュメント'),href:'#/ssm-documents'}]:[])]:service==='ssm-session'?[{type:'link',text:'Session Manager',href:'#/ssm-session'}]:"],
    ["isSystemsManagerRoute(service)?ssmBreadcrumbs():inCloudWatch?cloudWatchBreadcrumbs():", ""],
    ["{text:label,href:'#/'+service}", "{text:service==='ssm'?'AWS Systems Manager':label,href:'#/'+service}"],
    ["href:'#/s3'}]:[])]} onFollow", "href:'#/s3'}]:[]),...(service==='ssm'?[{text:t('Parameter Store','パラメータストア'),href:'#/ssm'},...(detail?[{text:detail.Name,href:location.hash}]:[])]:[])]} onFollow"],
    ["else if(isSystemsManagerRoute(service)||inCloudWatch){if(!followLogs(href)&&href!==location.hash)navigate(serviceFromHash(href))}else navigate(href.slice(2))", "else navigate(href.slice(2))"],
    ["cloudWatchActive?.href||", ""],
    ["inCloudWatch?cloudWatchNav():", "service==='logs'?[{type:'link',text:t('Log groups','ロググループ'),href:'#/logs'}]:"],
  ];
  let normalized = nav;
  for (const [part, legacy] of unchanged) {
    assert.equal(normalized.split(part).length,2,part);
    normalized = normalized.replace(part,legacy);
  }
  const cognito="service==='cognito-idp'?[{type:'link',text:emulatorView?t(...emulatorView.title):t('Application user','アプリの利用者'),href:'#/cognito-idp'}]:";
  assert.equal(normalized.split(cognito).length,2);
  assert.ok(normalized.includes("href:'#/support'}]:"+cognito+"service==='simpledb'?"));
  assert.equal(createHash('sha256').update(normalized.replace(cognito,'')).digest('hex'),
    '7fa8ca833085c1ba1c3ecad2cdeac33d15a8f1e67a3dc9e4c87ce1bc725dc0eb');
});

function assertRepoLocalConsoleInputs(graph) {
  const names=Object.keys(graph.inputs);
  assert.ok(names.some(name=>name.startsWith('node_modules/')));
  assert.ok(names.some(name=>name.startsWith('src/')));
  for(const name of names) {
    assert.ok(name.startsWith('node_modules/') || name.startsWith('src/'), 'nonlocal input: '+name);
    assert.ok(!name.split('/').includes('..'), 'parent input: '+name);
  }
  for(const input of Object.values(graph.inputs)) for(const dependency of input.imports||[]) {
    if(!dependency.path.startsWith('data:')) {
      assert.ok(!dependency.path.startsWith('/') && !dependency.path.split('/').includes('..'), 'nonlocal import');
    }
  }
}
test('compiled Console inputs are repository-local independent of checkout path', () => {
  const graph=JSON.parse(readFileSync(new URL('../../tools/console/bundle-inputs.json',import.meta.url),'utf8'));
  assertRepoLocalConsoleInputs(graph);
  const stale=structuredClone(graph);
  const name=Object.keys(stale.inputs).find(name=>name.startsWith('node_modules/'));
  stale.inputs['../../../tenka-58-observability-console/tools/console/'+name]=stale.inputs[name];
  delete stale.inputs[name];
  assert.throws(()=>assertRepoLocalConsoleInputs(stale),/nonlocal input/);
});
