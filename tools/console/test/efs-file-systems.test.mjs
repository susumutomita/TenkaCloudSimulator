import assert from 'node:assert/strict';
import {test} from 'node:test';
import {accessPointInput, accessPointRows, collectPages, efsRequest, errorText, fileSystemInput, fileSystemRows, latestGuard,
  loadDetailLists, mountTargetInput, mountTargetRows, parseBody, stateType} from '../src/efs-file-systems.mjs';

test('an empty or 204 body parses to an empty object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody(' \n'), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.throws(() => parseBody('[]'));
  assert.throws(() => parseBody('null'));
});

test('a failure names the EFS error code and message', () => {
  assert.equal(errorText(409, {ErrorCode: 'FileSystemInUse', Message: 'has mount targets'}), 'FileSystemInUse: has mount targets');
  assert.equal(errorText(403, {message: 'denied'}), 'denied');
  assert.equal(errorText(500, {}), 'HTTP 500');
});

test('a request carries the service, Region, query and JSON body', () => {
  const list = efsRequest('GET', '/mount-targets', 'ap-northeast-1', {query: {FileSystemId: 'fs-1', Marker: undefined}});
  assert.equal(list.path, '/2015-02-01/mount-targets?FileSystemId=fs-1');
  assert.equal(list.options.method, 'GET');
  assert.equal(list.options.headers['X-Simulator-Service'], 'elasticfilesystem');
  assert.equal(list.options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(list.options.body, undefined);
  const create = efsRequest('POST', '/file-systems', 'us-east-1', {body: {CreationToken: 't'}});
  assert.equal(create.path, '/2015-02-01/file-systems');
  assert.equal(create.options.headers['Content-Type'], 'application/json');
  assert.equal(create.options.body, '{"CreationToken":"t"}');
  assert.equal(efsRequest('DELETE', '/access-points/fsap-1', 'us-east-1').path, '/2015-02-01/access-points/fsap-1');
});

test('pages are followed from a tokenless first request through each returned token', async () => {
  const sent = [];
  const pages = [{FileSystems: [{FileSystemId: 'fs-a', LifeCycleState: 'available', ThroughputMode: 'bursting'}], NextMarker: 'm1'},
    {FileSystems: [{FileSystemId: 'fs-b', ThroughputMode: 'provisioned', ProvisionedThroughputInMibps: 64, Name: 'b', NumberOfMountTargets: 2}], NextMarker: 'm2'},
    {FileSystems: [{FileSystemId: 'fs-c', ThroughputMode: 'elastic', AvailabilityZoneName: 'us-east-1a'}]}];
  const result = await collectPages(async marker => {sent.push(marker); return pages[sent.length - 1];}, 'NextMarker');
  assert.deepEqual(sent, [undefined, 'm1', 'm2']);
  assert.equal(result.truncated, false);
  const rows = fileSystemRows(result.pages);
  assert.deepEqual(rows.map(r => r.id), ['fs-a', 'fs-b', 'fs-c']);
  assert.equal(rows[1].throughput, 'provisioned (64 MiBps)');
  assert.equal(rows[1].mountTargets, 2);
  assert.equal(rows[0].mountTargets, 0);
  assert.equal(rows[2].zone, 'us-east-1a');
});

test('access point pages use NextToken and stop at the bound', async () => {
  const sent = [];
  const result = await collectPages(async token => {sent.push(token); return {AccessPoints: [{AccessPointId: 'fsap-' + sent.length}], NextToken: 'n' + sent.length};}, 'NextToken', 3);
  assert.deepEqual(sent, [undefined, 'n1', 'n2']);
  assert.equal(result.truncated, true);
  assert.deepEqual(accessPointRows(result.pages).map(r => r.id), ['fsap-1', 'fsap-2', 'fsap-3']);
});

test('access point and mount target rows read the official members', () => {
  assert.deepEqual(accessPointRows([{AccessPoints: [{AccessPointId: 'fsap-1', Name: 'app', LifeCycleState: 'available',
    RootDirectory: {Path: '/data'}, PosixUser: {Uid: 1000, Gid: 50}}, {AccessPointId: 'fsap-2'}]}]),
  [{id: 'fsap-1', name: 'app', state: 'available', path: '/data', user: '1000:50'}, {id: 'fsap-2', name: '', state: undefined, path: '/', user: ''}]);
  assert.deepEqual(mountTargetRows([{MountTargets: [{MountTargetId: 'fsmt-1', LifeCycleState: 'available', SubnetId: 'subnet-1',
    AvailabilityZoneName: 'us-east-1a', IpAddress: '10.0.0.4', VpcId: 'vpc-1'}]}, {}]),
  [{id: 'fsmt-1', state: 'available', subnet: 'subnet-1', zone: 'us-east-1a', ip: '10.0.0.4', vpc: 'vpc-1'}]);
});

test('inputs are built from the form fields', () => {
  assert.deepEqual(fileSystemInput('t', '', 'elastic'), {CreationToken: 't', ThroughputMode: 'elastic'});
  assert.deepEqual(fileSystemInput('t', 'n', ''), {CreationToken: 't', ThroughputMode: 'bursting', Tags: [{Key: 'Name', Value: 'n'}]});
  assert.deepEqual(accessPointInput('c', 'fs-1', '', '', ''), {ClientToken: 'c', FileSystemId: 'fs-1'});
  assert.deepEqual(accessPointInput('c', 'fs-1', '/a', '0', '7'), {ClientToken: 'c', FileSystemId: 'fs-1', RootDirectory: {Path: '/a'}, PosixUser: {Uid: 0, Gid: 7}});
  assert.throws(() => accessPointInput('c', 'fs-1', '', '5', ''));
  assert.throws(() => accessPointInput('c', 'fs-1', '', '-1', '2'));
  assert.deepEqual(mountTargetInput('fs-1', ' subnet-1 ', 'sg-1, sg-2,', ''), {FileSystemId: 'fs-1', SubnetId: 'subnet-1', SecurityGroups: ['sg-1', 'sg-2']});
  assert.equal(mountTargetInput('fs-1', 'subnet-1', 'sg-1', ' 10.0.0.9 ').IpAddress, '10.0.0.9');
});

test('states map to indicator types', () => {
  assert.equal(stateType('available'), 'success');
  assert.equal(stateType('error'), 'error');
  assert.equal(stateType('deleted'), 'stopped');
  assert.equal(stateType('creating'), 'in-progress');
  assert.equal(stateType(undefined), 'pending');
});

// The panel's detail load, as the component runs it: a result is applied only while its load is
// the latest one. The first selection's response resolves after the second selection's.
async function detailLoads(guard) {
  const shown = [];
  const resolvers = {};
  const fetchFor = id => new Promise(resolve => {resolvers[id] = resolve;});
  const load = async id => {
    const current = guard.begin(id);
    const body = await fetchFor(id);
    if (guard.current(current)) shown.push(body);
  };
  const first = load('fs-a');
  const second = load('fs-b');
  resolvers['fs-b']('details of fs-b');
  resolvers['fs-a']('details of fs-a');
  await Promise.all([first, second]);
  return shown;
}

test('a detail load for an earlier selection is aborted and its late result dropped', async () => {
  const guard = latestGuard();
  assert.deepEqual(await detailLoads(guard), ['details of fs-b']);
  assert.equal(guard.key(), 'fs-b');
  const load = guard.begin('fs-c');
  const next = guard.begin('fs-d');
  assert.equal(load.controller.signal.aborted, true);
  assert.equal(guard.current(load), false);
  assert.equal(guard.current(next), true);
  guard.clear();
  assert.equal(next.controller.signal.aborted, true);
  assert.equal(guard.current(next), false);
  assert.equal(guard.key(), null);
});

test('a guard that keeps every result would show the stale detail', async () => {
  const naive = {begin: key => ({key, controller: new AbortController()}), current: () => true};
  assert.deepEqual(await detailLoads(naive), ['details of fs-b', 'details of fs-a']);
});

// A sink that records every update of one detail list in order.
function recorder() {
  const log = [];
  return {log, sink: {loading: value => log.push(['loading', value]), rows: value => log.push(['rows', value]), error: value => log.push(['error', value])}};
}

const pointPage = {AccessPoints: [{AccessPointId: 'fsap-1', RootDirectory: {Path: '/data'}}]};
const targetPage = {MountTargets: [{MountTargetId: 'fsmt-1', SubnetId: 'subnet-1'}]};

test('a failed access point list keeps its own error and the mount targets still load', async () => {
  const points = recorder();
  const targets = recorder();
  const call = async (method, route) => {
    if (route === '/access-points') throw Error('AccessDeniedException: no');
    return targetPage;
  };
  await loadDetailLists(call, 'fs-1', undefined, () => true, {points: points.sink, targets: targets.sink});
  assert.deepEqual(points.log, [['error', null], ['loading', true], ['error', 'AccessDeniedException: no'], ['loading', false]]);
  assert.deepEqual(targets.log, [['error', null], ['loading', true], ['rows', mountTargetRows([targetPage])], ['loading', false]]);
});

test('a failed mount target list keeps its own error and the access points still load', async () => {
  const points = recorder();
  const targets = recorder();
  const call = async (method, route) => {
    if (route === '/mount-targets') throw Error('FileSystemNotFound: gone');
    return pointPage;
  };
  await loadDetailLists(call, 'fs-1', undefined, () => true, {points: points.sink, targets: targets.sink});
  assert.deepEqual(points.log, [['error', null], ['loading', true], ['rows', accessPointRows([pointPage])], ['loading', false]]);
  assert.deepEqual(targets.log, [['error', null], ['loading', true], ['error', 'FileSystemNotFound: gone'], ['loading', false]]);
});

test('the mount targets load without waiting for the access points', async () => {
  const points = recorder();
  const targets = recorder();
  let release;
  const routes = [];
  const call = (method, route, extra) => {
    routes.push(route + ' ' + extra.query.FileSystemId);
    if (route === '/access-points') return new Promise(resolve => {release = () => resolve(pointPage);});
    return Promise.resolve(targetPage);
  };
  const done = loadDetailLists(call, 'fs-1', undefined, () => true, {points: points.sink, targets: targets.sink});
  await new Promise(resolve => setTimeout(resolve, 0));
  assert.deepEqual(routes.sort(), ['/access-points fs-1', '/mount-targets fs-1']);
  assert.deepEqual(targets.log.at(-1), ['loading', false]);
  assert.deepEqual(points.log, [['error', null], ['loading', true]]);
  release();
  await done;
  assert.deepEqual(points.log.at(-2), ['rows', accessPointRows([pointPage])]);
});

test('a superseded detail load reports nothing after it starts', async () => {
  const points = recorder();
  const targets = recorder();
  const call = async (method, route) => {
    if (route === '/access-points') throw Error('late failure');
    return targetPage;
  };
  await loadDetailLists(call, 'fs-1', undefined, () => false, {points: points.sink, targets: targets.sink});
  assert.deepEqual(points.log, [['error', null], ['loading', true]]);
  assert.deepEqual(targets.log, [['error', null], ['loading', true]]);
});
