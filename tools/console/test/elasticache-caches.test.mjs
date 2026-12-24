import assert from 'node:assert/strict';
import test from 'node:test';
import {createSectionLoader, describeForm, errorText, panelOperations, parsePage, sections, statusType, PAGE_SIZE} from '../src/elasticache-caches.mjs';

const [clusters, groups, snapshots] = sections;
const wrap = (section, items, marker = '') => `<?xml version="1.0" encoding="UTF-8"?>
<${section.action}Response xmlns="http://elasticache.amazonaws.com/doc/2015-02-02/"><${section.action}Result>${marker ? `<Marker>${marker}</Marker>` : ''}<${section.list}>${items}</${section.list}></${section.action}Result><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></${section.action}Response>`;
const cluster = (id, status) => `<CacheCluster><CacheClusterId>${id}</CacheClusterId><CacheClusterStatus>${status}</CacheClusterStatus><Engine>valkey</Engine><CacheNodeType>cache.t3.micro</CacheNodeType><NumCacheNodes>1</NumCacheNodes></CacheCluster>`;
const failure = '<ErrorResponse xmlns="http://elasticache.amazonaws.com/doc/2015-02-02/"><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>IAM evaluation: explicit-deny</Message></Error><RequestId>r</RequestId></ErrorResponse>';
const reply = (status, body) => ({ok: status < 400, status, text: async () => body});

test('the panel needs exactly the three Describe operations and asks for a page size all of them accept', () => {
  assert.deepEqual(panelOperations, ['DescribeCacheClusters', 'DescribeReplicationGroups', 'DescribeSnapshots']);
  assert.equal(PAGE_SIZE, 20);
  assert.equal(describeForm(snapshots, ''), 'Action=DescribeSnapshots&Version=2015-02-02&MaxRecords=20');
  assert.equal(describeForm(clusters, 'a b'), 'Action=DescribeCacheClusters&Version=2015-02-02&MaxRecords=20&ShowCacheNodeInfo=true&Marker=a+b');
});

test('each Describe response is read with its own list, identifier and status member', () => {
  assert.deepEqual(parsePage(clusters, wrap(clusters, cluster('c1', 'creating') + cluster('c2', 'available').replace('</CacheCluster>', '<CacheNodes><CacheNode><CacheNodeId>0001</CacheNodeId><Endpoint><Address>127.0.0.1</Address><Port>40001</Port></Endpoint></CacheNode></CacheNodes></CacheCluster>'), 'm1')), {marker: 'm1', rows: [
    {name: 'c1', status: 'creating', Engine: 'valkey', CacheNodeType: 'cache.t3.micro', NumCacheNodes: '1', Endpoint: ''},
    {name: 'c2', status: 'available', Engine: 'valkey', CacheNodeType: 'cache.t3.micro', NumCacheNodes: '1', Endpoint: '127.0.0.1:40001'}]});
  assert.deepEqual(parsePage(groups, wrap(groups, '<ReplicationGroup><ReplicationGroupId>g1</ReplicationGroupId><Status>modifying</Status><Description>a &amp; b</Description><NodeGroups><NodeGroup><NodeGroupId>0001</NodeGroupId><PrimaryEndpoint><Address>127.0.0.1</Address><Port>40002</Port></PrimaryEndpoint></NodeGroup></NodeGroups></ReplicationGroup>')),
    {marker: '', rows: [{name: 'g1', status: 'modifying', Engine: '', CacheNodeType: '', Description: 'a & b', Endpoint: '127.0.0.1:40002'}]});
  assert.deepEqual(parsePage(snapshots, wrap(snapshots, '<Snapshot><SnapshotName>s1</SnapshotName><SnapshotStatus>available</SnapshotStatus><CacheClusterId>c1</CacheClusterId><Engine>redis</Engine></Snapshot>')),
    {marker: '', rows: [{name: 's1', status: 'available', CacheClusterId: 'c1', ReplicationGroupId: '', Engine: 'redis'}]});
  assert.deepEqual(parsePage(snapshots, wrap(snapshots, '')), {marker: '', rows: []});
});

test('a response of another operation, without the list or that is not XML is refused instead of shown as empty', () => {
  assert.throws(() => parsePage(snapshots, wrap(clusters, '')), /Unexpected DescribeSnapshots/);
  assert.throws(() => parsePage(clusters, '<DescribeCacheClustersResponse><DescribeCacheClustersResult/></DescribeCacheClustersResponse>'), /Unexpected/);
  assert.throws(() => parsePage(clusters, ''), /well-formed/);
  assert.throws(() => parsePage(clusters, '{"CacheClusters":[]}'), /well-formed/);
});

test('error text is the service code and message, or the status for an empty or foreign body', () => {
  assert.equal(errorText(403, failure), 'AccessDenied: IAM evaluation: explicit-deny');
  assert.equal(errorText(204, ''), 'HTTP 204');
  assert.equal(errorText(502, '<html>bad gateway</html>'), 'HTTP 502');
  assert.equal(errorText(500, 'oops'), 'HTTP 500');
});

test('only available is settled', () => {
  assert.equal(statusType('available'), 'success');
  for (const status of ['creating', 'modifying', 'snapshotting', 'deleting']) assert.equal(statusType(status), 'in-progress');
  assert.equal(statusType(''), 'pending');
});

function lab(section, answers) {
  const calls = [], states = [];
  const request = (path, options) => {
    const marker = new URLSearchParams(options.body).get('Marker') || '';
    calls.push({path, marker, options});
    return answers(marker, calls.length, options);
  };
  const loader = createSectionLoader(request, 'us-east-1', section, state => states.push(state));
  return {loader, calls, states};
}

test('the first page is tokenless, each Marker is kept for the next page, and Next works twice and back', async () => {
  const pages = {'': ['a', 'm1'], m1: ['b', 'm2'], m2: ['c', '']};
  const {loader, calls} = lab(clusters, async marker => reply(200, wrap(clusters, cluster(pages[marker][0], 'available'), pages[marker][1])));
  await loader.refresh();
  assert.deepEqual([calls[0].path, calls[0].marker, calls[0].options.method], ['/', '', 'POST']);
  assert.equal(calls[0].options.headers['X-Simulator-Service'], 'elasticache');
  assert.equal(calls[0].options.headers['X-Simulator-Region'], 'us-east-1');
  assert.deepEqual([loader.state().rows[0].name, loader.state().page, loader.state().hasNext], ['a', 0, true]);
  await loader.next();
  assert.deepEqual([loader.state().rows[0].name, loader.state().page, loader.state().hasNext], ['b', 1, true]);
  await loader.next();
  assert.deepEqual([loader.state().rows[0].name, loader.state().page, loader.state().hasNext], ['c', 2, false]);
  await loader.next();
  assert.equal(calls.length, 3, 'there is no page after the last one');
  await loader.previous();
  assert.deepEqual([loader.state().rows[0].name, loader.state().page, calls[3].marker], ['b', 1, 'm1']);
  await loader.previous();
  assert.deepEqual([loader.state().rows[0].name, loader.state().page, calls[4].marker], ['a', 0, '']);
  await loader.previous();
  assert.equal(calls.length, 5, 'there is no page before the first one');
  await loader.refresh();
  assert.deepEqual([loader.state().page, calls[5].marker], [0, '']);
});

test('a failure is kept in its own section with no rows, and the next successful load clears it', async () => {
  let fail = true;
  const {loader} = lab(snapshots, async () => fail ? reply(403, failure) : reply(200, wrap(snapshots, '')));
  const other = lab(clusters, async () => reply(200, wrap(clusters, cluster('c1', 'available'))));
  await loader.refresh();
  await other.loader.refresh();
  assert.deepEqual([loader.state().error, loader.state().rows, loader.state().loading], ['AccessDenied: IAM evaluation: explicit-deny', [], false]);
  assert.deepEqual([other.loader.state().error, other.loader.state().rows.length], ['', 1], 'a success elsewhere does not hide the failure');
  assert.equal(loader.state().error, 'AccessDenied: IAM evaluation: explicit-deny');
  fail = false;
  await loader.refresh();
  assert.deepEqual([loader.state().error, loader.state().rows], ['', []]);
});

test('a rejected request and an unreadable success are reported as errors', async () => {
  const rejected = lab(groups, async () => { throw Error('network down'); });
  await rejected.loader.refresh();
  assert.equal(rejected.loader.state().error, 'network down');
  const empty = lab(groups, async () => reply(204, ''));
  await empty.loader.refresh();
  assert.match(empty.loader.state().error, /well-formed/);
  assert.equal(empty.loader.state().loading, false);
});

test('a newer load aborts the previous one and a response that resolves last is dropped', async () => {
  const waiting = [];
  const {loader, calls} = lab(clusters, (marker, n, options) => new Promise(resolve => waiting.push({resolve, signal: options.signal})));
  const first = loader.refresh();
  const second = loader.refresh();
  assert.equal(waiting[0].signal.aborted, true, 'the first request is aborted');
  assert.equal(waiting[1].signal.aborted, false);
  waiting[1].resolve(reply(200, wrap(clusters, cluster('new', 'available'))));
  await second;
  waiting[0].resolve(reply(200, wrap(clusters, cluster('old', 'creating'), 'stale')));
  await first;
  assert.deepEqual([loader.state().rows[0].name, loader.state().hasNext, loader.state().loading], ['new', false, false]);
  await loader.next();
  assert.equal(calls.length, 2, 'the dropped response left no Marker behind');
});

test('a stale failure never replaces newer rows and stop drops a response in flight', async () => {
  const waiting = [];
  const {loader, states} = lab(snapshots, (marker, n, options) => new Promise(resolve => waiting.push({resolve, signal: options.signal})));
  const first = loader.refresh();
  const second = loader.refresh();
  waiting[1].resolve(reply(200, wrap(snapshots, '<Snapshot><SnapshotName>s</SnapshotName><SnapshotStatus>available</SnapshotStatus></Snapshot>')));
  await second;
  waiting[0].resolve(reply(403, failure));
  await first;
  assert.deepEqual([loader.state().error, loader.state().rows[0].name], ['', 's']);
  const third = loader.refresh();
  const published = states.length;
  loader.stop();
  assert.equal(waiting[2].signal.aborted, true);
  waiting[2].resolve(reply(200, wrap(snapshots, '')));
  await third;
  assert.equal(states.length, published, 'nothing is published after stop');
});

test('after a failed Next, Previous returns to the page the user was on and Refresh starts over', async () => {
  let fail = false;
  const pages = {'': ['a', 'm1'], m1: ['b', 'm2']};
  const {loader, calls} = lab(clusters, async marker => fail ? reply(500, 'oops') : reply(200, wrap(clusters, cluster(pages[marker][0], 'available'), pages[marker][1])));
  await loader.refresh();
  await loader.next();
  assert.deepEqual([loader.state().rows[0].name, loader.state().page], ['b', 1]);
  fail = true;
  await loader.next();
  assert.deepEqual([loader.state().error, loader.state().rows, loader.state().page, loader.state().hasNext, calls.at(-1).marker], ['HTTP 500', [], 2, false, 'm2']);
  fail = false;
  await loader.previous();
  assert.deepEqual([loader.state().rows[0].name, loader.state().page, loader.state().error, calls.at(-1).marker], ['b', 1, '', 'm1']);
  await loader.refresh();
  assert.deepEqual([loader.state().rows[0].name, loader.state().page], ['a', 0]);
});
