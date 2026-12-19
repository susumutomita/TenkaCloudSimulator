import assert from 'node:assert/strict';
import {createHash} from 'node:crypto';
import {readFileSync} from 'node:fs';
import test from 'node:test';

import {auditAWSNavigation, AWS_NAVIGATION_COVERAGE} from '../../tools/console/src/aws-navigation-coverage.mjs';
import {SERVICES, providerForService, serviceFromHash} from '../../tools/console/src/console-navigation.mjs';
import {amplifyAppsHref} from '../../tools/console/src/amplify-apps.mjs';
import {appConfigApplicationsHref} from '../../tools/console/src/appconfig-applications.mjs';
import {cloudTrailTrailsHref} from '../../tools/console/src/cloudtrail-trails.mjs';
import {imageBuilderDefinitionsHref} from '../../tools/console/src/image-builder-definitions.mjs';
import {kinesisDataStreamsHref} from '../../tools/console/src/kinesis-data-streams.mjs';

const read = name => JSON.parse(readFileSync(new URL(name, import.meta.url), 'utf8'));
// The separate native Go TestSelectionMatchesReviewedSpecifications binds this
// file to catalog.Services(). This is not a server capability/mock snapshot.
const nativeSelection = read('../../internal/aws/catalog/selection.json');
const debt = read('./fixtures/aws-navigation-debt.json');
const baseline = {
  commit: '2e04eb4df7fd109a4e5edb7e9de364a138d775c4',
  tree: '6fd2601a53e69447038b85a03f6f8f2ebcfbceff',
  selectionSha256: '4412b2668879e38c1f480ba4150389bc9688545105020baeb97a4454309570ca',
};
const historicalDebtHash = '343ad4994e7a51b680cf64d62e621343929b71c1ffd40d73965d541dae7d5a39';
const hash = value => createHash('sha256').update(JSON.stringify(value)).digest('hex');
const modelKey = id => `model:${id}`;
const routeKey = (id, pathname) => `route:${id}:${pathname}`;
const idPattern = /^[a-z0-9]+(?:-[a-z0-9]+)*$/;
const pathPattern = /^\/[a-z0-9-]+(?:\/[a-z0-9-]+)*$/;
const region = 'us-west-2';

function registeredAWSRoutes() {
  // This enumerates the real SERVICES table plus its five canonical regional
  // builders outside the table. Add future special registrations here as part
  // of their review until there is a single enumerable production registry.
  // Paths for the same ID (aliases/sections), visibility and operations are
  // outside this source check; a catalog-qualified model is not another route.
  const sources = SERVICES.filter(service => service.provider === 'aws')
    .map(({id, route}) => [id, `#${route}?region=${region}`]);
  sources.push(
    ['ssm-appconfig', appConfigApplicationsHref(region)],
    ['cloudtrail', cloudTrailTrailsHref(region)],
    ['imagebuilder', imageBuilderDefinitionsHref(region)],
    ['kinesis', kinesisDataStreamsHref(region)],
    ['amplify', amplifyAppsHref(region)],
  );
  const routes = new Map(), paths = new Set();
  for (const [id, href] of sources) {
    assert.ok(idPattern.test(id) && typeof href === 'string' && href.startsWith('#/'), id);
    assert.equal(providerForService(id), 'aws', id);
    assert.equal(serviceFromHash(href), id, href);
    const path = href.slice(1).split('?')[0];
    assert.ok(pathPattern.test(path) && !routes.has(id) && !paths.has(path), `duplicate or invalid AWS route: ${id} ${path}`);
    routes.set(id, path);
    paths.add(path);
  }
  // This simulator tool is not a product or a substitute for a review mapping.
  assert.equal(routes.get('catalog'), '/catalog');
  return routes;
}

function validateTracking(value, selection, routes) {
  assert.ok(value && (value.kind === 'model' || value.kind === 'route') && typeof value.id === 'string' &&
    idPattern.test(value.id), 'a tracked disposition needs an exact model or route ID');
  assert.ok(['reference-only', 'tracked-gap'].includes(value.disposition), 'unknown tracked disposition');
  assert.ok(Number.isSafeInteger(value.issue) && value.issue > 0 && typeof value.reason === 'string' &&
    value.reason.trim().length > 0, 'a tracked disposition needs an issue and reason');
  if (value.kind === 'model') {
    assert.ok(!Object.hasOwn(value, 'path') && typeof value.witness === 'string' &&
      Object.hasOwn(selection, value.id) && selection[value.id].includes(value.witness),
    `tracked model needs a currently selected native witness: ${value.id}`);
    return modelKey(value.id);
  }
  assert.ok(!Object.hasOwn(value, 'witness') && typeof value.path === 'string' && routes.get(value.id) === value.path,
    `tracked route needs its exact registered path: ${value.id}`);
  return routeKey(value.id, value.path);
}

function regressionProblems(selection, routes, fixture) {
  assert.deepEqual(fixture.baseline, baseline, 'historical AWS navigation baseline changed');
  assert.equal(hash(fixture.inherited), historicalDebtHash,
    'historical AWS navigation gap identities changed; retire a resolved identity or use tracked');
  assert.ok(Array.isArray(fixture.retired) && Array.isArray(fixture.tracked), 'invalid AWS navigation debt fixture');
  const historical = new Set([
    ...fixture.inherited.models.map(modelKey),
    ...fixture.inherited.routes.map(([id, path]) => routeKey(id, path)),
  ]);
  const retired = new Set(fixture.retired);
  assert.equal(retired.size, fixture.retired.length, 'duplicate historical retirement');
  for (const key of retired) assert.ok(historical.has(key), `cannot retire an unlisted historical identity: ${key}`);

  const audit = auditAWSNavigation({routeIds: [...routes.keys()], nativeSelection: selection});
  const gaps = new Set([...audit.unmappedModels.map(modelKey),
    ...audit.unmappedRoutes.map(id => routeKey(id, routes.get(id)))]);
  const problems = audit.missingModelWitnesses.map(({id, witness}) => `Reviewed model ${id} lost its selected witness ${witness}.`);
  for (const {primary, children} of AWS_NAVIGATION_COVERAGE) {
    for (const {id, kind} of [primary, ...children]) {
      if (kind === 'route' && !routes.has(id)) problems.push(`Reviewed route ${id} is no longer registered.`);
    }
  }
  for (const key of historical) {
    if (retired.has(key)) continue; // once retired, the old exemption cannot silently mask a regression
    if (!gaps.delete(key)) problems.push(`Retire historical gap no longer present as the same unmapped identity: ${key}.`);
  }
  const tracked = new Set();
  for (const value of fixture.tracked) {
    const key = validateTracking(value, selection, routes);
    if (tracked.has(key) || historical.has(key) && !retired.has(key)) {
      problems.push(`Duplicate disposition: ${key}.`);
    } else if (!gaps.delete(key)) {
      problems.push(`Remove tracked disposition no longer an unmapped identity: ${key}.`);
    }
    tracked.add(key);
  }
  for (const key of gaps) problems.push(`Unreviewed ${key}: add a reviewed product/child mapping or a tracked issue disposition.`);
  return problems;
}

const routes = registeredAWSRoutes();

test('actual native selection and enumerable AWS registrations do not add untracked navigation debt', () => {
  for (const [id, operations] of Object.entries(nativeSelection)) {
    assert.ok(idPattern.test(id) && Array.isArray(operations) && operations.length > 0 &&
      operations.every(op => typeof op === 'string' && op.length > 0) &&
      new Set(operations).size === operations.length, `invalid native selection: ${id}`);
  }
  assert.deepEqual(regressionProblems(nativeSelection, routes, debt), []);
});

test('a newly selected model needs its own review or explicit issue-backed disposition', () => {
  // Negative controls augment the real inputs in memory; they do not
  // describe new native support or certify any browser behavior.
  const id = 'unreviewed-model-test', witness = 'ListDefinitions';
  const selection = {...nativeSelection, [id]: [witness]};
  assert.match(regressionProblems(selection, routes, debt).join('\n'), /Unreviewed model:unreviewed-model-test/);
  const tracked = {kind: 'model', id, witness, issue: 1, disposition: 'reference-only', reason: 'No named console surface.'};
  const explicit = {...debt, tracked: [...debt.tracked, tracked]};
  assert.deepEqual(regressionProblems(selection, routes, explicit), []);
  const audit = auditAWSNavigation({routeIds: [...routes.keys()], nativeSelection: selection});
  assert.ok(audit.unmappedModels.includes(id));
  assert.ok(!audit.reviewedSelectedModels.includes(id));
  assert.throws(() => regressionProblems(selection, routes, {...debt, tracked: [{...tracked, issue: 0}]}), /issue and reason/);
  assert.throws(() => regressionProblems(selection, routes, {...debt, tracked: [{...tracked, witness: 'DifferentOp'}]}), /currently selected native witness/);
  assert.match(regressionProblems(selection, routes, {...debt, tracked: [tracked, tracked]}).join('\n'), /Duplicate disposition/);
  assert.throws(() => regressionProblems(nativeSelection, routes, explicit), /currently selected native witness/);
});

test('a new child cannot inherit the product review, and a changed path cannot inherit an old exception', () => {
  const id = 'ssm-unreviewed-child-test', path = '/ssm-unreviewed-child-test';
  const observed = new Map([...routes, [id, path]]);
  const tracked = {kind: 'route', id, path, issue: 1, disposition: 'tracked-gap', reason: 'Pending a reviewed child mapping.'};
  assert.match(regressionProblems(nativeSelection, observed, debt).join('\n'), /Unreviewed route:ssm-unreviewed-child-test/);
  // A reviewed SDK model is not also a reviewed dedicated route for that ID.
  assert.match(regressionProblems(nativeSelection, new Map(routes).set('glue', '/glue'), debt).join('\n'),
    /Unreviewed route:glue:\/glue/);
  assert.deepEqual(regressionProblems(nativeSelection, observed, {...debt, tracked: [...debt.tracked, tracked]}), []);
  assert.throws(() => regressionProblems(nativeSelection, observed, {...debt, tracked: [{...tracked, path: '/parameters'}]}), /exact registered path/);
  const moved = new Map(routes).set('simpledb', '/new-simpledb-route-test');
  const problems = regressionProblems(nativeSelection, moved, debt).join('\n');
  assert.match(problems, /Retire historical gap.+route:simpledb:\/simpledb/);
  assert.match(problems, /Unreviewed route:simpledb:\/new-simpledb-route-test/);
});

test('retiring a historical gap does not silently grandfather its reappearance', () => {
  const inherited = structuredClone(debt.inherited);
  inherited.models.push('unreviewed-model-test');
  assert.throws(() => regressionProblems(nativeSelection, routes, {...debt, inherited}), /historical AWS navigation gap identities changed/);
  const {account, ...removed} = nativeSelection;
  assert.match(regressionProblems(removed, routes, debt).join('\n'), /Retire historical gap.+model:account/);
  const retired = {...debt, retired: [...debt.retired, modelKey('account')]};
  assert.ok(account.length > 0);
  assert.deepEqual(regressionProblems(removed, routes, retired), []);
  assert.match(regressionProblems(nativeSelection, routes, retired).join('\n'), /Unreviewed model:account/);
});

test('lack of a current selected witness or registration cannot be relabeled as legacy debt', () => {
  const selection = {...nativeSelection, ecr: nativeSelection.ecr.filter(op => op !== 'DescribeRepositories')};
  const removed = new Map(routes);
  removed.delete('kms');
  assert.deepEqual(regressionProblems(selection, removed, debt), [
    'Reviewed model ecr lost its selected witness DescribeRepositories.',
    'Reviewed route kms is no longer registered.',
  ]);
});
