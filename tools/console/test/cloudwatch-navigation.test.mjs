import assert from 'node:assert/strict';
import {test} from 'node:test';
import {cloudWatchLandingService, cloudWatchLandingHref, cloudWatchRouteRegion, cloudWatchSections, hashForService, serviceAvailable, serviceFromHash, serviceProduct, servicesForProvider} from '../src/console-navigation.mjs';
import {normalizeFavorites, toggleFavorite} from '../src/console-favorites.mjs';

const metrics = {console:true, alarms:true, operations:['DescribeAlarms','GetMetricStatistics']};
const section = (id, route) => ({id,href:'#'+route+'?region=us-west-2'});
test('browse and log search surface one CloudWatch product', () => {
  const cap = {services:{cloudwatch:metrics, logs:{}}};
  assert.deepEqual(servicesForProvider('aws',cap).map(({id,category})=>[id,category]), [['cloudwatch','management']]);
  assert.deepEqual(servicesForProvider('aws',cap,'cloudwatch logs').map(s=>s.id), ['cloudwatch']);
  assert.deepEqual(servicesForProvider('aws',cap,'ログ').map(s=>s.id), ['cloudwatch']);
  assert.deepEqual(servicesForProvider('gcp',cap,'cloudwatch'), []);
});
test('a named CloudWatch search opens the requested pane, not the default landing', () => {
  const region = 'us-west-2';
  const catalog = {services:[{title:'Amazon CloudWatch Logs', serviceId:'CloudWatch Logs'}]};
  const both = {services:{cloudwatch:metrics, logs:{}, catalog}};
  const matches = (cap,query) => servicesForProvider('aws',cap,query,region);
  // AWS CloudWatch > Log Management > Log Groups:
  // https://docs.aws.amazon.com/AmazonCloudWatch/latest/logs/Working-with-log-groups-and-streams.html
  for (const query of ['CloudWatch Logs','Amazon CloudWatch Logs','ＡＷＳ CloudWatch Logs','Log Management','Log groups','ロググループ','CloudWatch ログ']) {
    assert.deepEqual(matches(both,query).map(({id,targetId,route}) => [id,targetId,route]),
      [['cloudwatch','logs','/cloudwatch/logs']],query);
    assert.deepEqual(matches({services:{logs:{}}},query).map(s => s.targetId),['logs'],query);
    assert.deepEqual(matches({services:{cloudwatch:metrics}},query),[],query);
    assert.deepEqual(matches({...both,consoleScope:{parameterName:'assigned'}},query),[],query);
  }
  assert.equal(matches(both,'CloudWatch')[0].targetId,undefined,'the product itself retains its normal landing');
  assert.deepEqual(matches({services:{cloudwatch:metrics,catalog}},'Amazon CloudWatch Logs').map(s => s.id),
    ['catalog'],'a real matching catalog is still discoverable when the named pane is unavailable');
  for (const query of ['CloudWatch metrics','CloudWatch alarms','CloudWatch メトリクス','CloudWatch アラーム']) {
    assert.deepEqual(matches(both,query).map(s => s.id),['cloudwatch'],query);
    assert.deepEqual(matches({services:{logs:{}}},query),[],query);
  }
});
test('each nested route retains its own capability and region', () => {
  const both = {services:{cloudwatch:metrics,logs:{}}};
  const logs = {services:{logs:{}}};
  assert.equal(cloudWatchLandingService(both),'cloudwatch');
  assert.equal(cloudWatchLandingService(logs),'logs');
  assert.equal(cloudWatchLandingService({services:{cloudwatch:{console:true}}}), null);
  assert.deepEqual(servicesForProvider('aws',logs).map(s=>s.id),['cloudwatch']);
  assert.deepEqual(cloudWatchSections(both,'us-west-2'),[section('cloudwatch','/cloudwatch'),section('logs','/cloudwatch/logs')]);
  assert.deepEqual(cloudWatchSections(logs,'us-west-2'),[section('logs','/cloudwatch/logs')]);
  assert.deepEqual(cloudWatchSections({services:{cloudwatch:metrics}},'us-west-2'),[section('cloudwatch','/cloudwatch')]);
  assert.deepEqual(cloudWatchSections({...both, consoleScope:{parameterName:'example'}},'us-west-2'),[]);
  assert.equal(serviceAvailable('logs',{services:{cloudwatch:metrics}}),false);
  assert.equal(hashForService('logs'),'/cloudwatch/logs');
  assert.equal(serviceFromHash('#/cloudwatch/logs?region=us-west-2'),'logs');
  assert.equal(serviceFromHash('#/logs?region=us-west-2'),'logs');
});
test('saved CloudWatch Logs favorites are consolidated without losing order', () => {
  assert.deepEqual(normalizeFavorites(['logs','s3','cloudwatch','gcp-dns']),['cloudwatch','s3']);
  assert.deepEqual(toggleFavorite(['logs','s3'],'logs'),['s3']);
});

test('eligible CloudWatch bookmarks are region-pinned, and unknown panes do not resolve', () => {
  const logs = {services:{logs:{}}};
  assert.equal(cloudWatchLandingHref(logs,'us-west-2'),'#/cloudwatch/logs?region=us-west-2');
  assert.equal(cloudWatchLandingHref({services:{cloudwatch:metrics}},'us-west-2'),'#/cloudwatch?region=us-west-2');
  assert.equal(cloudWatchLandingHref({services:{}},'us-west-2'),null);
  assert.equal(cloudWatchRouteRegion('#/logs'),'us-east-1');
  assert.equal(cloudWatchRouteRegion('#/cloudwatch/logs/?region=eu-west-1'),'eu-west-1');
  assert.equal(cloudWatchRouteRegion('#/ssm?region=eu-west-1'),null);
  assert.equal(serviceFromHash('#/cloudwatch/not-a-pane?region=us-west-2'),null);
  assert.equal(serviceFromHash('#/logs/not-a-pane'),null);
  assert.equal(serviceFromHash('#/cloudwatch/logs/'),'logs');
});

test('localized AI Operations search, menus, Home and favorites keep one CloudWatch product', () => {
  const browser = {authenticationRequired:true, principal:'simulator-admin', origin:'http://127.0.0.1:8080'};
  const region = 'us-west-2', catalog = {descriptors:'/_simulator/v1/catalog/aws', services:[{
    model:'aiops', serviceId:'AIOps', title:'Amazon CloudWatch investigations', protocol:'rest-json', operations:11,
  }]};
  const cap = {regions:[region],principal:'',identitySelection:true,services:{cloudwatch:metrics, logs:{}, catalog}};
  assert.deepEqual(servicesForProvider('aws',cap,'',region,browser).map(x=>x.id),['cloudwatch','catalog']);
  for (const query of ['AIOps','AI Operations','調査グループ','CloudWatch investigations']) {
    assert.deepEqual(servicesForProvider('aws',cap,query,region,browser).map(x=>[x.id,x.targetId]),[['cloudwatch','aiops']]);
  }
  assert.deepEqual(servicesForProvider('aws',cap,'CloudWatch',region,browser).map(x=>x.id),['cloudwatch']);
  assert.deepEqual(cloudWatchSections(cap,region,browser),[section('cloudwatch','/cloudwatch'),section('logs','/cloudwatch/logs'),
    section('aiops','/cloudwatch-ai-operations')]);
  assert.equal(serviceProduct('aiops'),'cloudwatch');
  assert.deepEqual(normalizeFavorites(['logs','s3','aiops','cloudwatch']),['cloudwatch','s3']);
  const aiOnly = {...cap,services:{catalog}};
  assert.equal(cloudWatchLandingHref(aiOnly,region,browser),'#/cloudwatch-ai-operations?region=us-west-2');
  assert.equal(cloudWatchLandingHref(aiOnly,region,{...browser,principal:'reader'}),null);
  assert.equal(cloudWatchSections(cap,region,{...browser,authenticationRequired:false}).some(x=>x.id==='aiops'),false);
  assert.deepEqual(cloudWatchSections({...cap,consoleScope:{instanceId:'i-bounded'}},region,browser),[]);
  assert.equal(serviceAvailable('aiops',cap),false,'generic capability admission cannot mount this child');
  assert.equal(serviceFromHash('#/cloudwatch-ai-operations?region=us-west-2'),'aiops');
  assert.equal(cloudWatchRouteRegion('#/cloudwatch-ai-operations?region=us-west-2'),region);
  assert.equal(cloudWatchRouteRegion('#/cloudwatch-ai-operations'),'us-east-1');
  assert.equal(serviceFromHash('#/cloudwatch-ai-operations/unknown'),null);
  assert.equal(serviceFromHash('#/aiops'),null);
  assert.equal(serviceFromHash('#/catalog?region=us-west-2&service=aiops'),'catalog');
});

test('malformed dedicated AIOps bookmarks supply neither a service route nor a global Region', () => {
  const route='#/cloudwatch-ai-operations';
  for (const suffix of ['?region=us-west-2&region=us-east-1','?region=us-west-2&debug=0','?region=us-central-1','/other?region=us-west-2']) {
    assert.equal(serviceFromHash(route+suffix),null,suffix);
    assert.equal(cloudWatchRouteRegion(route+suffix),null,suffix);
  }
  assert.equal(serviceFromHash(route+'/'),'aiops');
  assert.equal(cloudWatchRouteRegion(route+'/'),'us-east-1');
  assert.equal(serviceFromHash('#/catalog?service=aiops'),'catalog');
  assert.equal(cloudWatchRouteRegion('#/catalog?service=aiops'),null,'legacy catalog preselection is separate');
});

test('only malformed explicit AIOps catalog bookmarks refuse the otherwise generic route', () => {
  for (const suffix of ['?service=aiops&region=us-west-2&region=us-east-1','?service=account&service=aiops',
    '?region=us-west-2&service=aiops&resource=other','?service=aiops&region=us-central-1','/?service=aiops&region=us-west-2']) {
    assert.equal(serviceFromHash('#/catalog'+suffix),null,suffix);
    assert.equal(cloudWatchRouteRegion('#/catalog'+suffix),null,suffix);
  }
  for(const suffix of ['', '?region=us-west-2','?service=aiops','?service=aiops&region=us-west-2','?service=account&service=ec2',
    '?model=timestream-write&resource=table','/','/?region=us-west-2','?service=not-aiops&extra=untouched'])
    assert.equal(serviceFromHash('#/catalog'+suffix),'catalog',suffix);
});
