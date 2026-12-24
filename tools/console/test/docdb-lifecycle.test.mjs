import assert from 'node:assert/strict';
import test from 'node:test';
import {actionForm, actions, allowedActions, createSectionLoader, describeForm, errorText, panelOperations, parsePage, runAction, sections, statusType,
  validSnapshotName, PAGE_SIZE} from '../src/docdb-lifecycle.mjs';

const [clusters, instances, snapshots] = sections;
const wrap = (section, items, marker = '') => `<?xml version="1.0" encoding="UTF-8"?>
<${section.action}Response xmlns="http://rds.amazonaws.com/doc/2014-10-31/"><${section.action}Result>${marker ? `<Marker>${marker}</Marker>` : ''}<${section.list}>${items}</${section.list}></${section.action}Result><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></${section.action}Response>`;
const cluster = (id, status, members = []) => `<DBCluster><DBClusterIdentifier>${id}</DBClusterIdentifier><Status>${status}</Status><Engine>docdb</Engine>` +
  (members.length ? `<DBClusterMembers>${members.map(m => `<DBClusterMember><DBInstanceIdentifier>${m}</DBInstanceIdentifier><IsClusterWriter>true</IsClusterWriter></DBClusterMember>`).join('')}</DBClusterMembers>` : '') + '</DBCluster>';
const failure = '<ErrorResponse xmlns="http://rds.amazonaws.com/doc/2014-10-31/"><Error><Type>Sender</Type><Code>InvalidDBClusterStateFault</Code><Message>The cluster docs is stopping.</Message></Error><RequestId>r</RequestId></ErrorResponse>';
const reply = (status, body) => ({ok: status < 400, status, text: async () => body});

test('the panel needs the three Describe operations and the three cluster actions, and asks for a page size all Describes accept', () => {
  assert.deepEqual(panelOperations, ['DescribeDBClusters', 'DescribeDBInstances', 'DescribeDBClusterSnapshots', 'StopDBCluster', 'StartDBCluster', 'CreateDBClusterSnapshot']);
  assert.deepEqual(actions, ['StopDBCluster', 'StartDBCluster', 'CreateDBClusterSnapshot']);
  assert.equal(PAGE_SIZE, 20);
  assert.equal(describeForm(snapshots, ''), 'Action=DescribeDBClusterSnapshots&Version=2014-10-31&MaxRecords=20');
  assert.equal(describeForm(clusters, 'a b'), 'Action=DescribeDBClusters&Version=2014-10-31&MaxRecords=20&Marker=a+b');
});

test('each Describe response is read with its own list, identifier, status and members', () => {
  assert.deepEqual(parsePage(clusters, wrap(clusters, cluster('c1', 'creating') + cluster('c2', 'available', ['i1', 'i2']).replace('</DBCluster>', '<Endpoint>127.0.0.1</Endpoint><Port>27017</Port></DBCluster>'), 'm1')), {marker: 'm1', rows: [
    {name: 'c1', status: 'creating', Engine: 'docdb', EngineVersion: '', Endpoint: '', members: []},
    {name: 'c2', status: 'available', Engine: 'docdb', EngineVersion: '', Endpoint: '127.0.0.1:27017', members: ['i1', 'i2']}]});
  assert.deepEqual(parsePage(instances, wrap(instances, '<DBInstance><DBInstanceIdentifier>i1</DBInstanceIdentifier><DBInstanceStatus>stopped</DBInstanceStatus><DBClusterIdentifier>c2</DBClusterIdentifier></DBInstance>')),
    {marker: '', rows: [{name: 'i1', status: 'stopped', Engine: '', DBClusterIdentifier: 'c2', DBInstanceClass: ''}]});
  assert.deepEqual(parsePage(snapshots, wrap(snapshots, '<DBClusterSnapshot><DBClusterSnapshotIdentifier>s1</DBClusterSnapshotIdentifier><Status>available</Status><Engine>neptune</Engine><DBClusterIdentifier>a &amp; b</DBClusterIdentifier><SnapshotType>manual</SnapshotType></DBClusterSnapshot>')),
    {marker: '', rows: [{name: 's1', status: 'available', Engine: 'neptune', DBClusterIdentifier: 'a & b', SnapshotType: 'manual', SnapshotCreateTime: ''}]});
  assert.deepEqual(parsePage(snapshots, wrap(snapshots, '')), {marker: '', rows: []});
});

test('a response of another operation, without the list or that is not XML is refused instead of shown as empty', () => {
  assert.throws(() => parsePage(snapshots, wrap(clusters, '')), /Unexpected DescribeDBClusterSnapshots/);
  assert.throws(() => parsePage(clusters, '<DescribeDBClustersResponse><DescribeDBClustersResult/></DescribeDBClustersResponse>'), /Unexpected/);
  assert.throws(() => parsePage(clusters, ''), /well-formed/);
});

test('error text is the service code and message, or the status for an empty or foreign body', () => {
  assert.equal(errorText(400, failure), 'InvalidDBClusterStateFault: The cluster docs is stopping.');
  assert.equal(errorText(204, ''), 'HTTP 204');
  assert.equal(errorText(502, '<html>bad gateway</html>'), 'HTTP 502');
});

test('statuses, identifiers and the actions a cluster accepts follow the API rules', () => {
  assert.equal(statusType('available'), 'success');
  assert.equal(statusType('stopped'), 'stopped');
  for (const status of ['creating', 'stopping', 'starting', 'deleting']) assert.equal(statusType(status), 'in-progress');
  assert.equal(statusType(''), 'pending');
  for (const name of ['s', 'Snap-1', 'a'.repeat(63)]) assert.ok(validSnapshotName(name), name);
  for (const name of ['', '1s', 'snap-', 'sn--ap', 'sn_ap', 'a'.repeat(64), 'has space']) assert.ok(!validSnapshotName(name), name);
  for (const Engine of ['docdb', 'neptune']) {
    assert.deepEqual(allowedActions({Engine, status: 'available'}), ['StopDBCluster', 'CreateDBClusterSnapshot']);
    assert.deepEqual(allowedActions({Engine, status: 'stopped'}), ['StartDBCluster']);
    assert.deepEqual(allowedActions({Engine, status: 'stopping'}), []);
  }
  assert.deepEqual(allowedActions({Engine: 'aurora-mysql', status: 'available'}), []);
  assert.deepEqual(allowedActions(undefined), []);
  assert.equal(actionForm('StopDBCluster', 'docs', 'x'), 'Action=StopDBCluster&Version=2014-10-31&DBClusterIdentifier=docs');
  assert.equal(actionForm('CreateDBClusterSnapshot', 'docs', 's1'), 'Action=CreateDBClusterSnapshot&Version=2014-10-31&DBClusterIdentifier=docs&DBClusterSnapshotIdentifier=s1');
});

test('an action sends the cluster named at the click and accepts only its own response', async () => {
  const calls = [];
  const request = async (path, options) => { calls.push(options); return reply(200, '<StopDBClusterResponse><StopDBClusterResult><DBCluster/></StopDBClusterResult></StopDBClusterResponse>'); };
  assert.equal(await runAction(request, 'ap-northeast-1', 'StopDBCluster', 'docs', ''), 'docs');
  assert.equal(calls[0].headers['X-Simulator-Service'], 'rds');
  assert.equal(calls[0].headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(new URLSearchParams(calls[0].body).get('DBClusterIdentifier'), 'docs');
  await assert.rejects(runAction(async () => reply(400, failure), 'us-east-1', 'StopDBCluster', 'docs', ''), /InvalidDBClusterStateFault: The cluster docs is stopping/);
  // A 204 with an empty body is not the documented answer of these actions.
  await assert.rejects(runAction(async () => reply(204, ''), 'us-east-1', 'StartDBCluster', 'docs', ''), /Unexpected StartDBCluster response/);
  await assert.rejects(runAction(async () => reply(200, '<StopDBClusterResponse/>'), 'us-east-1', 'StopDBCluster', 'docs', ''), /Unexpected/);
  await assert.rejects(runAction(async () => reply(200, 'not xml <'), 'us-east-1', 'StopDBCluster', 'docs', ''), /Unexpected/);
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
  assert.deepEqual([calls[0].marker, calls[0].options.headers['X-Simulator-Service']], ['', 'rds']);
  assert.deepEqual([loader.state().rows[0].name, loader.state().page, loader.state().hasNext], ['a', 0, true]);
  await loader.next();
  assert.deepEqual([loader.state().rows[0].name, loader.state().page, calls[1].marker], ['b', 1, 'm1']);
  await loader.next();
  assert.deepEqual([loader.state().rows[0].name, loader.state().page, loader.state().hasNext, calls[2].marker], ['c', 2, false, 'm2']);
  await loader.next();
  assert.equal(calls.length, 3, 'there is no page after the last one');
  await loader.reload();
  assert.deepEqual([loader.state().page, calls[3].marker], [2, 'm2']);
  await loader.previous();
  assert.deepEqual([loader.state().rows[0].name, calls[4].marker], ['b', 'm1']);
  await loader.refresh();
  assert.deepEqual([loader.state().rows[0].name, loader.state().page, calls[5].marker], ['a', 0, '']);
});

test('a failed load shows its error with no rows, and a later success in another section does not hide it', async () => {
  const failing = lab(snapshots, async () => reply(403, failure.replace('InvalidDBClusterStateFault', 'AccessDenied')));
  const working = lab(instances, async () => reply(200, wrap(instances, '<DBInstance><DBInstanceIdentifier>i1</DBInstanceIdentifier></DBInstance>')));
  await failing.loader.refresh();
  await working.loader.refresh();
  assert.match(failing.loader.state().error, /^AccessDenied/);
  assert.deepEqual(failing.loader.state().rows, []);
  assert.equal(working.loader.state().error, '');
});

test('a response that arrives after a newer load started is dropped and the older request is aborted', async () => {
  let release;
  const signals = [];
  const {loader} = lab(clusters, (marker, n, options) => {
    signals.push(options.signal);
    if (n === 1) return new Promise(resolve => { release = () => resolve(reply(200, wrap(clusters, cluster('old', 'creating')))); });
    return reply(200, wrap(clusters, cluster('new', 'available')));
  });
  const first = loader.refresh();
  await loader.refresh();
  release();
  await first;
  assert.equal(signals[0].aborted, true);
  assert.deepEqual(loader.state().rows.map(row => row.name), ['new']);
  loader.stop();
  assert.equal(signals[1].aborted, true);
});
