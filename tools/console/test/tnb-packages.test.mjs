import test from 'node:test';
import assert from 'node:assert/strict';
import {INSTANCES, KINDS, canCreateInstance, canDeleteInstance, canDeletePackage, canDisable, canEnable, canReadDescriptor, canUpload, collectPages,
  descriptorResult, errorText, failureAnswer, itemPath, listAll, listPath, packageRow, parseBody, regionSession, selectPackage, updateBody} from '../src/tnb-packages.mjs';

test('an empty 204 body is an empty object and errors keep the service message', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"id":"np-1"}'), {id: 'np-1'});
  assert.equal(errorText(400, {message: 'must be disabled'}), 'must be disabled');
  assert.equal(errorText(500, {}), 'HTTP 500');
  assert.deepEqual(failureAnswer(Error('404: missing')), {status: 404, ok: false, body: {message: 'missing'}});
  assert.throws(() => failureAnswer(Error('network down')), /network down/);
});

test('paths use the SOL routes and the official page token parameter', () => {
  assert.equal(listPath(KINDS.function.base), '/sol/vnfpkgm/v1/vnf_packages');
  assert.equal(listPath(KINDS.network.base, 'a b'), '/sol/nsd/v1/ns_descriptors?nextpage_opaque_marker=a%20b');
  assert.equal(itemPath(KINDS.function.base, 'fp-1', KINDS.function.content + '/validate'), '/sol/vnfpkgm/v1/vnf_packages/fp-1/package_content/validate');
  assert.equal(itemPath(KINDS.network.base, 'np-1', KINDS.network.descriptor), '/sol/nsd/v1/ns_descriptors/np-1/nsd');
  assert.equal(itemPath(INSTANCES, 'ni-1'), '/sol/nslcm/v1/ns_instances/ni-1');
  assert.deepEqual(updateBody('function', 'ENABLED'), {operationalState: 'ENABLED'});
  assert.deepEqual(updateBody('network', 'DISABLED'), {nsdOperationalState: 'DISABLED'});
});

test('lists are followed through next tokens and a repeated token stops', async () => {
  const pages = {undefined: {functionPackages: [{id: 'fp-1'}], nextToken: 'a'}, a: {functionPackages: [{id: 'fp-2'}]}};
  const asked = [];
  const items = await collectPages(async token => { asked.push(token); return pages[token]; }, 'functionPackages');
  assert.deepEqual(items.map(i => i.id), ['fp-1', 'fp-2']);
  assert.deepEqual(asked, [undefined, 'a']);
  await assert.rejects(collectPages(async () => ({functionPackages: [], nextToken: 'x'}), 'functionPackages'), /repeated/);
});

test('listAll reads every page of both package lists and the instances with the Region headers', async () => {
  const bodies = {
    '/sol/vnfpkgm/v1/vnf_packages': {functionPackages: [{id: 'fp-1', vnfProductName: 'VNF', vnfdId: 'd1', onboardingState: 'ONBOARDED', operationalState: 'ENABLED', usageState: 'IN_USE'}], nextToken: 't'},
    '/sol/vnfpkgm/v1/vnf_packages?nextpage_opaque_marker=t': {functionPackages: [{id: 'fp-2', onboardingState: 'CREATED', operationalState: 'DISABLED', usageState: 'NOT_IN_USE'}]},
    '/sol/nsd/v1/ns_descriptors': {networkPackages: [{id: 'np-1', nsdName: 'NS', nsdId: 'n1', nsdOnboardingState: 'ONBOARDED', nsdOperationalState: 'ENABLED', nsdUsageState: 'IN_USE'}]},
    '/sol/nslcm/v1/ns_instances': {networkInstances: [{id: 'ni-1', nsState: 'NOT_INSTANTIATED'}]},
  };
  const seen = [];
  const request = async (path, init) => { seen.push([path, init.headers['X-Simulator-Service'], init.headers['X-Simulator-Region']]); return {text: async () => JSON.stringify(bodies[path])}; };
  const lists = await listAll(request, 'ap-northeast-1', undefined);
  assert.deepEqual(lists.packages.map(p => p.kind + '/' + p.id), ['function/fp-1', 'function/fp-2', 'network/np-1']);
  assert.deepEqual(lists.packages[2], {id: 'np-1', kind: 'network', name: 'NS', descriptorId: 'n1', onboarding: 'ONBOARDED', operational: 'ENABLED', usage: 'IN_USE'});
  assert.deepEqual(lists.instances.map(i => i.id), ['ni-1']);
  assert.ok(seen.every(([, service, region]) => service === 'tnb' && region === 'ap-northeast-1'));
  const refused = async () => { throw Error('403: denied'); };
  await assert.rejects(listAll(refused, 'us-east-1'), /^Error: denied$/);
});

test('actions follow the package states', () => {
  const created = packageRow('function', {id: 'fp-1', onboardingState: 'CREATED', operationalState: 'DISABLED', usageState: 'NOT_IN_USE'});
  const onboarded = {...created, onboarding: 'ONBOARDED'};
  const network = packageRow('network', {id: 'np-1', nsdOnboardingState: 'ONBOARDED', nsdOperationalState: 'ENABLED', nsdUsageState: 'IN_USE'});
  assert.ok(canUpload(created) && !canUpload(onboarded));
  assert.ok(!canReadDescriptor(created) && canReadDescriptor(onboarded));
  assert.ok(!canEnable(created) && canEnable(onboarded) && !canEnable(network));
  assert.ok(canDisable(network) && !canDisable(onboarded));
  assert.ok(canDeletePackage(created) && !canDeletePackage(network) && !canDeletePackage({...network, operational: 'DISABLED'}));
  assert.ok(canCreateInstance(network) && !canCreateInstance({...network, operational: 'DISABLED'}) && !canCreateInstance({...onboarded, operational: 'ENABLED'}));
  assert.ok(canDeleteInstance({nsState: 'NOT_INSTANTIATED'}) && !canDeleteInstance({nsState: 'INSTANTIATED'}) && !canDeleteInstance(null));
  assert.ok(!canUpload(null) && !canEnable(null) && !canDeletePackage(null));
});

test('a descriptor answer for another selection is ignored', () => {
  const state = selectPackage('function', 'fp-1');
  assert.deepEqual(selectPackage('network', ''), {kind: '', id: '', descriptor: null, descriptorError: null});
  assert.equal(descriptorResult(state, 'function', 'fp-2', 200, 'other'), state);
  assert.equal(descriptorResult(state, 'network', 'fp-1', 200, 'other'), state);
  assert.equal(descriptorResult(state, 'function', 'fp-1', 200, 'tosca').descriptor, 'tosca');
  assert.deepEqual(descriptorResult(state, 'function', 'fp-1', 400, 'no content'), {...state, descriptor: null, descriptorError: 'no content'});
});

test('only the latest Region load is current', () => {
  const regions = regionSession();
  const first = regions.begin('us-east-1');
  const second = regions.begin('ap-northeast-1');
  assert.ok(first.controller.signal.aborted && !regions.isCurrent(first));
  assert.ok(regions.isCurrent(second));
  regions.end();
  assert.ok(!regions.isCurrent(second));
});
