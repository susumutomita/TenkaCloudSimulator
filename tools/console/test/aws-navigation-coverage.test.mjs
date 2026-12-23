import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import test from 'node:test';
import {runInNewContext} from 'node:vm';

import {
  AWS_NAVIGATION_COVERAGE, AWS_NAVIGATION_LIMITS, AWS_REVIEWED_NAVIGATION_CATEGORIES,
  auditAWSNavigation, reviewedAWSNavigationTarget,
} from '../src/aws-navigation-coverage.mjs';
import {
  SERVICES, hashForService, isSystemsManagerRoute, providerForService, serviceFromHash, serviceProduct,
  servicesForProvider, systemsManagerSections,
} from '../src/console-navigation.mjs';
import {amplifyAppsAvailable,amplifyAppsHref,amplifyAppsRoute} from '../src/amplify-apps.mjs';
import {appConfigApplicationsAvailable, appConfigApplicationsHref, appConfigApplicationsRoute} from '../src/appconfig-applications.mjs';
import {cloudTrailTrailsHref, cloudTrailTrailsRoute} from '../src/cloudtrail-trails.mjs';
import {kinesisDataStreamsHref, kinesisDataStreamsRoute} from '../src/kinesis-data-streams.mjs';
import {
  imageBuilderDefinitionsAvailable, imageBuilderDefinitionsHref, imageBuilderDefinitionsRoute,
} from '../src/image-builder-definitions.mjs';
import {
  TIMESTREAM_PRODUCT_ID, timestreamCatalogLandingHref, timestreamCatalogModelFromHash,
  timestreamCatalogRegionFromHash, timestreamCatalogTableFromHash,
} from '../src/timestream-catalog-route.mjs';

const readCatalog = file => JSON.parse(readFileSync(new URL(`../../../internal/aws/catalog/${file}`, import.meta.url), 'utf8'));
const readSource = file => readFileSync(new URL(`../src/${file}`, import.meta.url), 'utf8');
const main = readSource('main.jsx');
const east = 'us-east-1', west = 'us-west-2';
const registeredRegional = new Map([
  ['cloudtrail', {build:cloudTrailTrailsHref, parse:cloudTrailTrailsRoute, component:'CloudTrailTrails', guard:'trailCurrent'}],
  ['ssm-appconfig', {build:appConfigApplicationsHref, parse:appConfigApplicationsRoute, component:'AppConfigApplications', guard:'appConfigCurrent'}],
  ['imagebuilder', {build:imageBuilderDefinitionsHref, parse:imageBuilderDefinitionsRoute, component:'ImageBuilderDefinitions', guard:'imageBuilderCurrent'}],
  ['kinesis', {build:kinesisDataStreamsHref, parse:kinesisDataStreamsRoute, component:'KinesisDataStreams', guard:'kinesisCurrent', guardSelectsService:true}],
  ['amplify', {build:amplifyAppsHref, parse:amplifyAppsRoute, component:'AmplifyApps', guard:'amplifyCurrent', guardSelectsService:true}],
]);
const nativeSelection = readCatalog('selection.json');
const categoryIds = Object.keys(AWS_REVIEWED_NAVIGATION_CATEGORIES);
// Dynamic regional routes are explicit parser registrations, not SERVICES
// entries; the following test also checks their guarded mount branch.
const routeIds = SERVICES.filter(service => service.provider === 'aws').map(service => service.id)
  .concat([...registeredRegional].filter(([id, {build}]) => serviceFromHash(build(west)) === id && providerForService(id) === 'aws').map(([id]) => id));
const known = (kind, id) => reviewedAWSNavigationTarget(kind, id);
const menu = (id, category, overrides = {}) => ({id, provider: 'aws', category, ...overrides});
const catalogMenu = (id, category, overrides = {}) => menu(`catalog:${id}`, category,
  {catalogModel: id, targetId: 'catalog', route: `/catalog?service=${id}`, ...overrides});

test('each reviewed resource path is backed by a real current route or selected native operation', () => {
  const productIds = new Set(), targetIds = new Set();
  for (const {id, category, primary, children} of AWS_NAVIGATION_COVERAGE) {
    assert.ok(!productIds.has(id) && Object.hasOwn(AWS_REVIEWED_NAVIGATION_CATEGORIES, category), id);
    productIds.add(id);
    for (const target of [primary, ...children]) {
      const key = `${target.kind}:${target.id}`;
      assert.ok(!targetIds.has(key), key);
      targetIds.add(key);
      assert.deepEqual({product: known(target.kind, target.id).productId, primary: known(target.kind, target.id).primary},
        {product: id, primary: target === primary}, key);
      if (target.kind === 'route') {
        assert.equal(target.surface, 'dedicated-route');
        assert.ok(routeIds.includes(target.id), key);
        const regional = registeredRegional.get(target.id);
        if (regional) {
          assert.equal(hashForService(target.id), null, key);
          assert.deepEqual(regional.parse(regional.build(west)), {region:west}, key);
          assert.equal(serviceFromHash(regional.build(west)), target.id, key);
          assert.equal(serviceFromHash(regional.build(west) + '&region=' + east), null, key);
          const selection = "service==='" + target.id + "'";
          if (regional.guardSelectsService) {
            assert.match(main, new RegExp('const ' + regional.guard + '=' + selection + '&&'), key);
          }
          assert.match(main, new RegExp((regional.guardSelectsService ? regional.guard : selection) + '\\?<' + regional.component + '\\b'), key);
          assert.match(main.match(/content=\{!ready[^\n]*/)?.[0] ?? '', new RegExp('\\b' + regional.guard + '\\b'), key);
        } else {
          const path = hashForService(target.id);
          assert.ok(path?.startsWith('/'), key);
          assert.equal(serviceFromHash(`#${path}?region=${west}`), target.id, key);
        }
      } else {
        assert.ok(['catalog-resource', 'catalog-panel', 'catalog-bridge', 'named-catalog-landing'].includes(target.surface), key);
        const pinned = readCatalog(`models/${target.id}.json`);
        assert.ok(nativeSelection[target.id]?.includes(target.witness), key);
        assert.ok(pinned.operations[target.witness], key);
      }
    }
  }
});

test('categories and family boundaries do not follow a coincidentally shared SDK prefix', () => {
  assert.equal(known('route', 'ec2').productId, 'ec2');
  assert.equal(known('route', 'ec2').category, 'compute');
  assert.equal(known('route', 'imagebuilder').productId, 'imagebuilder');
  assert.equal(known('route', 'imagebuilder').category, 'compute');
  assert.equal(known('model', 'imagebuilder').witness, 'ListDistributionConfigurations');
  assert.equal(known('model', 'imagebuilder').primary, false);
  assert.equal(known('route', 'vpc').productId, 'vpc');
  assert.equal(known('route', 'vpc').category, 'networking');
  const organizations = known('model', 'organizations');
  assert.equal(organizations.category, 'management');
  assert.equal(organizations.surface, 'catalog-panel');
  assert.equal(organizations.witness, 'DescribeOrganization');
  assert.equal(known('route', 'ssm-inventory').productId, 'systems-manager');
  assert.equal(known('route', 'ssm-session').productId, 'systems-manager');
  assert.equal(known('route', 'ssm-appconfig').primary, false);
  assert.equal(known('route', 'ssm-appconfig').productId, 'systems-manager');
  assert.equal(known('model', 'appconfig').productId, 'systems-manager');
  assert.equal(known('model', 'ssm-incidents').primary, false);
  assert.equal(known('route', 'logs').productId, 'cloudwatch');
  assert.equal(known('model', 'aiops').productId, 'cloudwatch');
  assert.equal(known('route', 'cloudtrail').primary, true);
  assert.equal(known('route', 'cloudtrail').category, 'management');
  assert.equal(known('model', 'cloudtrail').witness, 'ListTrails');
  assert.equal(known('model', 'cloudtrail').primary, false);
  assert.equal(known('model', 'emr-serverless').productId, 'emr');
  assert.equal(known('model', 'discovery').productId, 'migration-hub');
  assert.equal(known('model', 'cur').productId, 'data-exports');
  assert.equal(known('model', 'timestream-query').productId, 'timestream-liveanalytics');
  assert.equal(known('model', 'timestream-query').surface, 'catalog-bridge');
  assert.equal(known('model', 'timestream-query').primary, false);
  assert.equal(known('model', 'timestream-write').surface, 'named-catalog-landing');
  assert.equal(known('route', TIMESTREAM_PRODUCT_ID), undefined);
  assert.equal(known('model', 'timestream-influxdb'), undefined);
  assert.equal(known('route', 'catalog'), undefined);
  assert.equal(known('model', 'servicecatalog').productId, 'servicecatalog');

  const cases = [
    ['kinesis', 'analytics', 'Analytics'], ['sesv2', 'business-applications', 'Business Applications'],
    ['budgets', 'cloud-financial-management', 'Cloud Financial Management'],
    ['amplify', 'frontend', 'Frontend Web and Mobile'], ['dms', 'migration', 'Migration and Transfer'],
    ['ecr', 'containers', 'Containers'], ['codebuild', 'developer-tools', 'Developer Tools'], ['rds', 'database', 'Database'],
    ['efs', 'storage', 'Storage'], ['events', 'integration', 'Application Integration'],
  ];
  for (const [id, category, label] of cases) {
    assert.equal(known('model', id).category, category, id);
    assert.equal(AWS_REVIEWED_NAVIGATION_CATEGORIES[category], label);
  }
});

test('one family card may retain a child target; two individually discoverable cards are detected', () => {
  const legacy = [menu('ssm', 'management'), menu('ssm-documents', 'management'),
    menu('cloudwatch', 'management'), menu('logs', 'management'),
    catalogMenu('timestream-write', 'database'), catalogMenu('timestream-query', 'database')];
  assert.deepEqual(auditAWSNavigation({entries: legacy, categoryIds}).duplicateProducts, [
    {productId: 'systems-manager', ids: ['ssm', 'ssm-documents']}, {productId: 'cloudwatch', ids: ['cloudwatch', 'logs']},
    {productId: 'timestream-liveanalytics', ids: ['catalog:timestream-write', 'catalog:timestream-query']},
  ]);
  const groups = [menu('ssm', 'management', {targetId: 'ssm-inventory'}), menu('cloudwatch', 'management', {targetId: 'logs'}),
    catalogMenu('timestream-write', 'database')];
  const result = auditAWSNavigation({entries: groups, categoryIds});
  assert.deepEqual(result.duplicateProducts, []);
  assert.deepEqual(result.secondaryEntries, []);
  assert.deepEqual(result.discoveredProducts, ['cloudwatch', 'systems-manager', 'timestream-liveanalytics']);
});

test('generic catalog and unknown or cross-provider rows never certify named product discovery', () => {
  const entries = [menu('catalog', 'management'), menu('not-a-product', 'analytics', {label: 'Amazon Kinesis Data Streams'}),
    catalogMenu('not-kinesis', 'analytics'), catalogMenu('kinesis', 'analytics', {id: 'fake-model-id'}),
    catalogMenu('kinesis', 'analytics', {route: '/catalog?service=kinesis&service=account'}),
    catalogMenu('amplify', 'frontend', {targetId: 'ec2'}), menu('ssm', 'management', {provider: 'gcp'}),
    menu('cloudwatch', 'management', {targetId: 'ssm'})];
  const state = auditAWSNavigation({entries, routeIds, nativeSelection, categoryIds});
  assert.equal(state.genericCatalogVisible, true);
  assert.deepEqual(state.discoveredProducts, []);
  assert.deepEqual(state.unmappedEntries, ['catalog:amplify', 'catalog:kinesis', 'catalog:not-kinesis', 'cloudwatch', 'fake-model-id', 'not-a-product']);
  assert.ok(state.reviewedSelectedModels.includes('kinesis'));
  assert.ok(state.registeredReviewedRoutes.includes('ssm-documents'));
  assert.ok(state.registeredReviewedRoutes.includes('kinesis'));
  assert.ok(!state.discoveredProducts.includes('kinesis')); // a bogus catalog claim cannot substitute for the actual route
  assert.ok(!state.reviewedSelectedModels.includes('timestream-influxdb'));
  assert.ok(state.unmappedRoutes.includes('simpledb'));
  assert.ok(state.unmappedModels.includes('account'));
  assert.ok(!state.unmappedModels.includes('timestream-influxdb'));
  assert.deepEqual(state.missingModelWitnesses, []);
  assert.equal(state.reviewedSelectedModels.length + state.unmappedModels.length, Object.keys(nativeSelection).length);
});

test('missing categories and miscategorized native or catalog entries remain explicit', () => {
  const entries = [menu('ssm'), menu('support', 'management'),
    catalogMenu('amplify', 'compute'), catalogMenu('kinesis', 'analytics', {id: 'catalog'})];
  const result = auditAWSNavigation({entries, categoryIds: categoryIds.filter(id => id !== 'frontend')});
  assert.deepEqual(result.missingCategoryIds, ['frontend']);
  assert.deepEqual(result.categoryMismatches, [
    {productId: 'systems-manager', id: 'ssm', expected: 'management', actual: null},
    {productId: 'support', id: 'support', expected: 'customer-enablement', actual: 'management'},
    {productId: 'amplify', id: 'catalog:amplify', expected: 'frontend', actual: 'compute'},
  ]);
  const missing = auditAWSNavigation({nativeSelection: {...nativeSelection, ecr: ['ListTagsForResource']}, categoryIds});
  assert.ok(!missing.reviewedSelectedModels.includes('ecr'));
  assert.deepEqual(missing.missingModelWitnesses, [{id: 'ecr', witness: 'DescribeRepositories'}]);
});

test('source-only capability fixture does not promote a handoff to broader console discovery', () => {
  const capabilities = {services: {ssm: {
    operations: ['DescribeParameters', 'GetParameter', 'PutParameter', 'DeleteParameter'],
    documentManagement: {definitionOnly: true, execution: false, operations: ['ListDocuments', 'ListDocumentVersions', 'GetDocument']},
    customInventory: {enabled: true, operations: ['PutInventory', 'ListInventoryEntries']},
  }, catalog: {descriptors: '/_simulator/v1/catalog/aws', services: [
    {model: 'appconfig', title: 'AWS AppConfig', serviceId: 'AppConfig', protocol: 'rest-json', operations: nativeSelection.appconfig.length},
  ]}}};
  const classify = options => auditAWSNavigation({entries: servicesForProvider('aws', options), routeIds, nativeSelection, categoryIds});
  const unscoped = classify(capabilities);
  assert.equal(unscoped.genericCatalogVisible, true);
  assert.deepEqual(unscoped.discoveredProducts, ['systems-manager']);
  for (const consoleScope of [{region: 'us-east-1', parameterName: '/scope'},
    {region: 'us-east-1', inventoryInstanceId: 'i-0123456789abcdef0'}, {region: 'us-east-1', instanceId: 'i-0123456789abcdef0'}]) {
    const scoped = classify({...capabilities, consoleScope});
    assert.equal(scoped.genericCatalogVisible, false);
    assert.ok(scoped.discoveredProducts.every(id => id === 'systems-manager'));
    assert.deepEqual(scoped.duplicateProducts, []);
  }
});

test('reference-only differs from an official operation or model not selected locally', () => {
  const evidenceKeys = new Set();
  for (const {model, operation, disposition} of AWS_NAVIGATION_LIMITS) {
    const key = `${model}:${operation}`;
    assert.ok(!evidenceKeys.has(key), key);
    evidenceKeys.add(key);
    if (disposition === 'model-not-selected') {
      assert.equal(operation, null);
      assert.ok(!Object.hasOwn(nativeSelection, model), model);
      assert.equal(known('model', model), undefined);
      continue;
    }
    const pinned = readCatalog(`models/${model}.json`);
    assert.ok(pinned.routes?.[operation], key);
    assert.ok(['reference-only', 'not-selected'].includes(disposition), key);
    assert.equal(nativeSelection[model].includes(operation), disposition === 'reference-only', key);
  }
});

test('reference-only cases are not named actions in their reviewed console panels', () => {
  const catalog = readSource('catalog.jsx');
  const records = readSource('timestream-records.jsx');
  // Positive witnesses keep the selected panel source checks from passing if
  // the wrong source is accidentally read. No UI or operation is executed.
  assert.match(catalog, /<TimestreamRecords\b/);
  assert.match(records, /call\('Query'/);
  assert.match(records, /call\('WriteRecords'/);
  for (const {model, operation} of AWS_NAVIGATION_LIMITS.filter(limit => limit.disposition === 'reference-only')) {
    assert.ok(!(catalog + records).includes(operation), `${model}:${operation}`);
  }
});

test('stored SES templates expose the reviewed native preview only inside their detail', () => {
  const catalog = readSource('catalog.jsx');
  const preview = readSource('ses-template-preview.jsx') + readSource('ses-template-preview.mjs');
  assert.ok(nativeSelection.sesv2.includes('TestRenderEmailTemplate'));
  assert.ok(!AWS_NAVIGATION_LIMITS.some(limit => limit.model === 'sesv2' && limit.operation === 'TestRenderEmailTemplate'));
  assert.match(catalog, /!loading&&page==='detail'&&service\.model==='sesv2'&&resource\.kind==='emailTemplate'&&\s*<SESTemplatePreview\b/);
  assert.match(preview, /TestRenderEmailTemplate/);
  assert.match(preview, /<pre[^>]*>\{result\.mime\}<\/pre>/);
  assert.doesNotMatch(preview, /SendEmail|dangerouslySetInnerHTML/);
  assert.match(catalog, /<SESMail\b/); // existing delivery panel remains separate
});

test('current registered CloudWatch surfaces share one discoverable product', () => {
  const capabilities = {services: {
    cloudwatch: {console: true, alarms: true, operations: ['DescribeAlarms', 'GetMetricStatistics']},
    logs: {},
  }};
  const discovered = auditAWSNavigation({entries: servicesForProvider('aws', capabilities), routeIds, nativeSelection, categoryIds});
  assert.deepEqual(discovered.discoveredProducts, ['cloudwatch']);
  assert.deepEqual(discovered.duplicateProducts, []);
  assert.deepEqual(discovered.categoryMismatches, []);
  assert.ok(discovered.registeredReviewedRoutes.includes('logs'));
  assert.ok(discovered.registeredReviewedRoutes.includes('cloudwatch'));
});

const admin = 'simulator-admin';
const browser = {authenticationRequired:true, principal:admin, origin:'http://127.0.0.1:49154'};
const summary = (model, title) => {
  const {protocol, serviceId} = readCatalog(`models/${model}.json`).metadata;
  return {model, title, protocol, serviceId, operations:nativeSelection[model].length};
};
const summaries = [
  summary('cloudtrail','AWS CloudTrail'), summary('appconfig','AWS AppConfig'),
  summary('timestream-write','Amazon Timestream for LiveAnalytics'),
  summary('timestream-query','Amazon Timestream for LiveAnalytics Query'),
  summary('amplify','AWS Amplify'), summary('kinesis','Amazon Kinesis Data Streams'),
];
const scope = {principal:'', identitySelection:true, regions:[east,west], services:{
  ssm:{operations:['DescribeParameters','GetParameter'],
    customInventory:{enabled:true, operations:['PutInventory','ListInventoryEntries']}},
  catalog:{descriptors:'/_simulator/v1/catalog/aws', services:summaries},
}};
const browse = (term = '', capabilities = scope, region = west, actor = browser) => servicesForProvider('aws',capabilities,term,region,actor);
const audit = (entries, childEntries = [], options = {}) => auditAWSNavigation({entries,childEntries,routeIds,nativeSelection,categoryIds,...options});

// Evaluate the actual shell visibility and left-navigation expressions with
// the actual regional builders. This is a source fixture, not DOM/native IO.
function sidebarItems(service, capabilities, region, actor, hash = '') {
  const amplify = main.match(/^  const amplifyRoute=[\s\S]*?(?=^  const kinesisRoute=)/m)?.[0];
  const amplifyLabel = main.match(/^  const amplifyApplications=.*$/m)?.[0];
  const appConfigVisible = main.match(/^  const appConfigVisible=.*$/m)?.[0];
  const sections = main.match(/^  const ssmSections=[\s\S]*?(?=^  const ssmActive=)/m)?.[0];
  const sideNavigation = main.split('\n').find(line => line.includes('navigation={<SideNavigation'));
  const items = sideNavigation?.match(/ items=\{(\[.*\])\}\/?>/)?.[1];
  assert.ok(amplify && amplifyLabel && appConfigVisible && sections && items, 'read the actual AWS sidebar expressions');
  return Array.from(runInNewContext([amplify,amplifyLabel,appConfigVisible,sections,items].join('\n'), {
    service, capabilities, region, identitySelection:capabilities.identitySelection === true,
    authenticationRequired:actor.authenticationRequired, principal:actor.principal, location:{hash}, t:en => en,
    isSystemsManagerRoute, systemsManagerSections, appConfigApplicationsHref, amplifyAppsHref, amplifyAppsRoute,
    amplifyAppsAvailable:(caps, auth, selectedRegion, principal) =>
      amplifyAppsAvailable(caps, auth, selectedRegion, principal, actor.origin),
    appConfigApplicationsAvailable:(caps, auth, selectedRegion, principal) =>
      appConfigApplicationsAvailable(caps, auth, selectedRegion, principal, actor.origin),
  }));
}
function sidebar(service, capabilities = scope, region = west, actor = browser) {
  return sidebarItems(service,capabilities,region,actor).filter(link => link.type === 'link' && serviceFromHash(link.href) !== service)
    .map(link => ({provider:'aws', parentId:'ssm', id:serviceFromHash(link.href), href:link.href}));
}

test('regional product landings remain distinct from generic catalog search and existing providers', () => {
  for (const region of [east,west]) {
    const results = browse('',scope,region);
    const found = audit(results);
    assert.equal(found.genericCatalogVisible,true);
    assert.deepEqual(found.discoveredProducts,['amplify','cloudtrail','kinesis','systems-manager','timestream-liveanalytics']);
    assert.deepEqual(found.duplicateProducts,[]);
    assert.deepEqual(found.categoryMismatches,[]);
    assert.deepEqual(found.regionalLandings,[
      {productId:'timestream-liveanalytics',id:TIMESTREAM_PRODUCT_ID,routeId:'catalog',selectedModel:'timestream-write',
        region,href:timestreamCatalogLandingHref(scope,region)},
      {productId:'cloudtrail',id:'cloudtrail',routeId:'cloudtrail',region,href:cloudTrailTrailsHref(region)},
      {productId:'kinesis',id:'kinesis',routeId:'kinesis',region,href:kinesisDataStreamsHref(region)},
      {productId:'amplify',id:'amplify',routeId:'amplify',region,href:amplifyAppsHref(region)},
    ]);
    const ts = results.find(item => item.id === TIMESTREAM_PRODUCT_ID), trail = results.find(item => item.id === 'cloudtrail');
    assert.equal(serviceFromHash(ts.href),'catalog');
    assert.equal(timestreamCatalogModelFromHash(ts.href),'timestream-write');
    assert.equal(timestreamCatalogRegionFromHash(ts.href),region);
    assert.equal(timestreamCatalogTableFromHash(ts.href),undefined);
    assert.deepEqual(cloudTrailTrailsRoute(trail.href),{region});
    assert.notEqual(trail.href,ts.href);
  }
  for (const query of ['CloudTrail','AWS CloudTrail','証跡']) {
    assert.deepEqual(browse(query).map(row => row.id),['cloudtrail'],query);
  }
  for (const query of ['Timestream','timestream-query','Ａｍａｚｏｎ Ｔｉｍｅｓｔｒｅａｍ','Amazon Timestream for LiveAnalytics Query']) {
    assert.deepEqual(browse(query).map(row => [row.id,row.href]),[[TIMESTREAM_PRODUCT_ID,timestreamCatalogLandingHref(scope,west)]],query);
  }
  assert.deepEqual(browse('Kinesis').map(({id,href})=>[id,href]),[['kinesis','#/kinesis?region='+west]]);
  for (const query of ['AppConfig','Timestream for Live']) {
    const result = audit(browse(query));
    assert.equal(result.genericCatalogVisible,true,query);
    assert.deepEqual(result.discoveredProducts,[],query);
    assert.deepEqual(result.regionalLandings,[],query);
  }
  for (const caseModel of ['timestream-write','timestream-query']) {
    const hash = '#/catalog?service='+caseModel;
    assert.equal(serviceFromHash(hash),'catalog');
    assert.equal(timestreamCatalogModelFromHash(hash),caseModel);
    assert.equal(timestreamCatalogRegionFromHash(hash),east);
    assert.equal(timestreamCatalogTableFromHash(hash),undefined);
  }
  assert.match(main, /initialTimestreamModel=\{timestreamCatalogModelFromHash\(location.hash\)\}/);
  assert.match(readSource('catalog.jsx'), /timestreamCatalogInitialSelection\(\{\.\.\.namedAuthority,descriptors:list,/);
});

test('Amplify has one authenticated Frontend Web and Mobile landing, using only the native app reads', () => {
  const route=known('route','amplify'), model=known('model','amplify');
  assert.equal(route.primary,true);
  assert.equal(model.primary,false);
  assert.deepEqual(route.nativeRead,{model:'amplify',operations:['ListApps','GetApp']});
  assert.deepEqual(AWS_NAVIGATION_LIMITS.find(item=>item.model==='amplify'),{model:'amplify',operation:'StartJob',disposition:'not-selected'});
  assert.match(readSource('console-home.jsx'),/amplify: \{category:'frontend'/);
  assert.match(readSource('global-navigation.jsx'),/\['frontend','Frontend Web and Mobile'/);
  assert.match(main,/amplify!==undefined\?amplify\?\.region:kinesis!==undefined\?kinesis\?\.region/);
  assert.match(main,/amplifyVisible&&amplifyRoute\?\.region===region/);
  for (const query of ['Amplify','AWS Amplify','Ａｍｐｌｉｆｙ','アンプリファイ']) {
    assert.deepEqual(browse(query).map(({id,href})=>[id,href]),[['amplify',amplifyAppsHref(west)]],query);
  }
  assert.equal(browse('',null,west).some(item=>item.id==='amplify'),false);
  const noModel={...scope,services:{...scope.services,catalog:{...scope.services.catalog,
    services:scope.services.catalog.services.filter(entry=>entry.model!=='amplify')}}};
  for (const [caps,actor] of [[noModel,browser],[scope,{...browser,principal:'learner'}],
    [scope,{...browser,authenticationRequired:false}],[{...scope,consoleScope:{region:west,parameterName:'/scoped'}},browser]]) {
    assert.equal(browse('Amplify',caps,west,actor).some(item=>item.id==='amplify'),false);
  }
  assert.equal(servicesForProvider('gcp',scope,'Amplify',west,browser).some(item=>item.id==='amplify'),false);
  assert.equal(audit(browse()).genericCatalogVisible,true);
});


test('the AWS sidebar retains one scoped Applications link and does not lend CloudFormation Stacks', () => {
  const links = (...args) => sidebarItems(...args).filter(item => item.type === 'link').map(item => [item.text,item.href]);
  for (const region of [east,west]) {
    const hash=amplifyAppsHref(region);
    assert.deepEqual(links('amplify',scope,region,browser,hash),[['Applications',hash]]);
    assert.deepEqual(links('amplify',scope,region,{...browser,principal:'learner'},hash),[]);
    assert.deepEqual(links('amplify',scope,region,{...browser,authenticationRequired:false},hash),[]);
    assert.deepEqual(links('amplify',{...scope,consoleScope:{region}},region,browser,hash),[]);
    assert.deepEqual(links(null,scope,region,browser,'#/amplify?region='+region+'&region='+east),[]);
  }
  assert.deepEqual(links('amplify',scope,east,browser,amplifyAppsHref(west)),[]);
});

test('AppConfig is a mounted regional child of Systems Manager only for the signed-in selected owner', () => {
  assert.equal(serviceProduct('ssm-appconfig'),'ssm');
  assert.equal(isSystemsManagerRoute('ssm-appconfig'),true);
  const links = sidebar('ssm');
  assert.deepEqual(links,[{provider:'aws',parentId:'ssm',id:'ssm-appconfig',href:appConfigApplicationsHref(west)}]);
  const receipt = audit(browse(),links);
  assert.deepEqual(receipt.childLinks,[{productId:'systems-manager',parentId:'ssm',routeId:'ssm-appconfig',region:west,href:appConfigApplicationsHref(west)}]);
  assert.deepEqual(receipt.unmappedChildIds,[]);
  assert.ok(receipt.registeredReviewedRoutes.includes('ssm-appconfig'));
  assert.ok(receipt.reviewedSelectedModels.includes('appconfig'));
  assert.equal(audit(browse()).childLinks.length,0); // registration and selection are neither visibility nor observation
  assert.ok(!browse().some(item => item.id === 'ssm-appconfig'));
  for (const actor of [{...browser,principal:'exercise-reader'}, {...browser,authenticationRequired:false}, {...browser,origin:'https://example.test'}]) {
    assert.deepEqual(sidebar('ssm',scope,west,actor),[]);
    const result = audit(browse('CloudTrail',scope,west,actor));
    // The event history is offered to a selected identity too: the server decides what it can read.
    const offered = actor.principal === 'exercise-reader';
    assert.deepEqual(result.regionalLandings.map(item => item.routeId),offered ? ['cloudtrail'] : []);
    assert.equal(result.genericCatalogVisible,!offered);
  }
  for (const [service, consoleScope] of [['ssm',{region:west, parameterName:'/assigned'}],
    ['ssm-inventory',{region:west, inventoryInstanceId:'i-0123456789abcdef0'}],
    ['ssm-session',{region:west, instanceId:'i-0123456789abcdef0'}]]) {
    const restricted = {...scope,consoleScope};
    const entries = browse('',restricted);
    const result = audit(entries,sidebar(service,restricted));
    assert.deepEqual(entries.map(row => row.id),[service]);
    assert.deepEqual(result.discoveredProducts,['systems-manager']);
    assert.equal(result.genericCatalogVisible,false);
    assert.deepEqual(result.childLinks,[]);
    assert.deepEqual(result.regionalLandings,[]);
  }
  const withoutQuery = {...scope,services:{...scope.services,catalog:{...scope.services.catalog,
    services:summaries.filter(entry => entry.model !== 'timestream-query')}}};
  const unavailable = audit(browse('Timestream',withoutQuery));
  assert.equal(unavailable.genericCatalogVisible,true);
  assert.deepEqual(unavailable.regionalLandings,[]);
});

test('partial, cross-family or malformed regional URLs remain unmapped even when the API model is selected', () => {
  const timestream = browse('Timestream')[0], trail = browse('CloudTrail')[0];
  const tail = appConfigApplicationsHref(west);
  for (const row of [
    {...timestream,href:undefined}, {...timestream,href:'#/catalog?service=timestream-write'},
    {...timestream,href:`#/catalog?region=${west}&service=timestream-query`},
    {...timestream,href:`#/catalog?region=${west}&resource=table&service=timestream-write`},
    {...timestream,href:timestream.href+'&service=timestream-write'},
    {...timestream,href:timestream.href+'&region='+east},
    {...timestream,href:timestream.href.replace(west,'us-west-9')},
    {...timestream,targetId:'catalog'},
    {...trail,href:'#/cloudtrail'}, {...trail,href:trail.href+'&region='+east},
    {...trail,href:trail.href.replace(west,'us-west-9')}, {...trail,href:timestream.href},
    menu('ssm-appconfig','management',{targetId:'ssm'}), menu('ssm','management',{targetId:'ssm-appconfig',href:'#/ssm-appconfig'}),
    menu('catalog','management',{href:timestream.href}), menu('catalog','management',{route:'/catalog?service=timestream-write'}),
  ]) {
    const result = audit([row]);
    assert.equal(result.genericCatalogVisible,false);
    assert.deepEqual(result.discoveredProducts,[],JSON.stringify(row));
    assert.deepEqual(result.regionalLandings,[],JSON.stringify(row));
    assert.deepEqual(result.unmappedEntries,[row.id],JSON.stringify(row));
  }
  const result = audit([],[
    {provider:'aws',parentId:'ssm',id:'ssm-appconfig',href:tail+'&region='+east},
    {provider:'aws',parentId:'ssm',id:'ssm-appconfig',href:'#/ssm-appconfig'},
    {provider:'aws',parentId:'ssm',id:'ssm-appconfig',href:trail.href},
    {provider:'aws',parentId:'cloudtrail',id:'ssm-appconfig',href:tail},
  ]);
  assert.deepEqual(result.childLinks,[]);
  assert.deepEqual(result.unmappedChildIds,['ssm-appconfig']);
  assert.ok(result.reviewedSelectedModels.includes('appconfig'));
});

test('current scope registers the actual regional routes without confusing native models and menu taxonomy', () => {
  const menuLiteral = readSource('global-navigation.jsx').match(/^const categories=(\[[\s\S]*?\]);$/m)?.[1];
  assert.ok(menuLiteral);
  const actualFilters = Array.from(runInNewContext(menuLiteral), ([id]) => id);
  const receipt = audit(browse(),[],{categoryIds:actualFilters});
  const previouslyStatic = SERVICES.filter(service => service.provider === 'aws' && known('route',service.id)).map(service => service.id);
  assert.deepEqual(receipt.registeredReviewedRoutes.filter(id => !previouslyStatic.includes(id)),['amplify','cloudtrail','imagebuilder','kinesis','ssm-appconfig']);
  assert.equal(receipt.reviewedSelectedModels.length + receipt.unmappedModels.length,Object.keys(nativeSelection).length);
  assert.ok(receipt.unmappedModels.includes('account'));
  assert.ok(!receipt.reviewedSelectedModels.includes(TIMESTREAM_PRODUCT_ID));
  assert.deepEqual(receipt.missingCategoryIds,categoryIds.filter(id => !actualFilters.includes(id)));
});

test('Image Builder adds one dedicated Compute landing, independent of the EC2 and generic Catalog entries', () => {
  const imageSummary = summary('imagebuilder','EC2 Image Builder');
  const capabilities = {...scope,services:{
    catalog:{...scope.services.catalog,services:[imageSummary]},
    ec2:{console:true,operations:['DescribeVpcs','DescribeInstances']},
  }};
  assert.match(readSource('console-home.jsx'),/^  imagebuilder: \{category:'compute',/m);
  for (const region of [east,west]) {
    assert.equal(imageBuilderDefinitionsAvailable(capabilities,true,region,admin,browser.origin),true);
    const entries = browse('',capabilities,region);
    assert.deepEqual(entries.filter(row => ['catalog','ec2','imagebuilder'].includes(row.id)).map(row => row.id),['ec2','catalog','imagebuilder']);
    const current = audit(entries);
    assert.equal(current.genericCatalogVisible,true);
    assert.deepEqual(current.duplicateProducts,[]);
    assert.deepEqual(current.regionalLandings,[
      {productId:'imagebuilder',id:'imagebuilder',routeId:'imagebuilder',region,href:imageBuilderDefinitionsHref(region)},
    ]);
    assert.ok(current.reviewedSelectedModels.includes('imagebuilder'));
    assert.ok(!current.unmappedModels.includes('imagebuilder'));
    assert.equal(serviceProduct('imagebuilder'),'imagebuilder');
    for (const term of ['EC2 Image Builder','Image Builder','imagebuilder','イメージビルダー']) {
      const rows = browse(term,capabilities,region);
      assert.deepEqual(rows.map(row => [row.id,row.category,row.href]),[['imagebuilder','compute',imageBuilderDefinitionsHref(region)]],term);
    }
  }
  const legacyHash = `#/catalog?region=${west}&service=imagebuilder`;
  assert.equal(imageBuilderDefinitionsRoute('#/catalog'),undefined);
  assert.equal(imageBuilderDefinitionsRoute(legacyHash),undefined);
  assert.equal(serviceFromHash(legacyHash),'catalog');
  const genericMatch = audit(browse('EC2 Image',capabilities));
  assert.equal(genericMatch.genericCatalogVisible,true);
  assert.deepEqual(genericMatch.regionalLandings,[]);
  assert.deepEqual(genericMatch.discoveredProducts,[]);
  for (const actor of [{...browser,principal:'exercise-reader'},{...browser,authenticationRequired:false},{...browser,origin:'https://example.test'}]) {
    const unprivileged = audit(browse('Image Builder',capabilities,west,actor));
    assert.equal(unprivileged.genericCatalogVisible,true);
    assert.deepEqual(unprivileged.regionalLandings,[]);
    assert.deepEqual(unprivileged.discoveredProducts,[]);
  }
  const restricted = audit(browse('',{...capabilities,consoleScope:{region:west,parameterName:'/assigned'}}));
  assert.equal(restricted.genericCatalogVisible,false);
  assert.deepEqual(restricted.regionalLandings,[]);
  assert.ok(!restricted.discoveredProducts.includes('imagebuilder'));
  const entry = browse('Image Builder',capabilities)[0];
  for (const href of [undefined,'#/imagebuilder',legacyHash,entry.href+'&region='+east,entry.href.replace(west,'us-west-9')]) {
    const invalid = audit([{...entry,href}]);
    assert.deepEqual(invalid.unmappedEntries,['imagebuilder']);
    assert.deepEqual(invalid.discoveredProducts,[]);
  }
  assert.deepEqual(audit([{...entry,category:'management'}]).categoryMismatches,
    [{productId:'imagebuilder',id:'imagebuilder',expected:'compute',actual:'management'}]);
});

test('Image Builder route witnesses only the four pinned distribution and lifecycle definition reads', () => {
  const primary = known('route','imagebuilder');
  const sourceKinds = readSource('image-builder-definitions.mjs').match(/^const kinds = new Map\((\[[\s\S]*?\])\);$/m)?.[1];
  assert.ok(sourceKinds);
  const reads = Array.from(runInNewContext(sourceKinds), ([kind, {list,get}]) => [kind,list,get]);
  assert.deepEqual(reads,[
    ['distribution','ListDistributionConfigurations','GetDistributionConfiguration'],
    ['policy','ListLifecyclePolicies','GetLifecyclePolicy'],
  ]);
  const names = reads.flatMap(([,list,get]) => [list,get]);
  assert.deepEqual(primary.nativeRead,{model:'imagebuilder',operations:names});
  const pinned = readCatalog('models/imagebuilder.json');
  const catalogGo = readFileSync(new URL('../../../internal/aws/catalog/services_compute.go', import.meta.url),'utf8');
  const bindings = catalogGo.match(/var imageBuilder = &Service\{([\s\S]+?)\n\}/)?.[1];
  assert.ok(bindings);
  for (const [,list,get] of reads) {
    for (const [name,method,kind] of [[list,'POST','List'],[get,'GET','Read']]) {
      assert.ok(nativeSelection.imagebuilder.includes(name));
      assert.deepEqual(pinned.operations[name].http,{method,requestUri:'/'+name});
      assert.ok(bindings.includes(`{Name: "${name}", Kind: ${kind}, Resource:`),name);
    }
  }
  assert.ok(nativeSelection.imagebuilder.includes('CreateDistributionConfiguration')); // a separate generic Catalog action
  assert.ok(!primary.nativeRead.operations.includes('CreateDistributionConfiguration'));
});

test('only the authorized regional Kinesis Data Streams landing is counted, with two saved configuration reads',()=>{
  assert.match(readSource('console-home.jsx'),/^  kinesis: \{category:'analytics',/m);
  const primary=known('route','kinesis'), existingModel=known('model','kinesis');
  assert.equal(primary.primary,true);
  assert.equal(existingModel.primary,false);
  assert.equal(existingModel.witness,'ListStreams');
  assert.deepEqual(primary.nativeRead,{model:'kinesis',operations:['ListStreams','DescribeStreamSummary']});
  const pinned=readCatalog('models/kinesis.json');
  const native=readFileSync(new URL('../../../internal/aws/catalog/services_analytics.go',import.meta.url),'utf8');
  for(const [name,kind] of [['ListStreams','List'],['DescribeStreamSummary','Read']]) {
    assert.deepEqual(pinned.operations[name].http,{method:'POST',requestUri:'/'});
    assert.ok(nativeSelection.kinesis.includes(name));
    assert.ok(native.includes(`{Name: "${name}", Kind: ${kind}, Resource: "stream"`));
  }
  const recordPanel=readSource('kinesis-stream-records.jsx');
  assert.match(readSource('kinesis-data-streams.jsx'), /<KinesisStreamRecords\b/);
  for(const op of ['ListShards','GetShardIterator','GetRecords','PutRecord']){
    assert.ok(nativeSelection.kinesis.includes(op));
    assert.ok(recordPanel.includes(`send('${op}'`));
  }
  for(const op of ['SplitShard','MergeShards'])assert.ok(!nativeSelection.kinesis.includes(op));
  const entry=browse('Kinesis')[0];
  for(const href of [undefined,'#/kinesis','#/catalog?region='+west+'&service=kinesis',entry.href+'&region='+east]){
    const rejected=audit([{...entry,href}]);
    assert.deepEqual(rejected.unmappedEntries,['kinesis']);
    assert.deepEqual(rejected.regionalLandings,[]);
  }
  const handoff=audit(browse('',{...scope,consoleScope:{region:west,parameterName:'/own'}}));
  assert.ok(!handoff.discoveredProducts.includes('kinesis'));
  assert.deepEqual(audit(browse('Kinesis')).regionalLandings,
    [{productId:'kinesis',id:'kinesis',routeId:'kinesis',region:west,href:kinesisDataStreamsHref(west)}]);
});
