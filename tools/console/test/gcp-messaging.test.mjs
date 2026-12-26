import test from 'node:test';
import assert from 'node:assert/strict';
import {decode, encode, messaging, targetOf} from '../src/gcp-messaging.mjs';
import {serviceAvailable} from '../src/console-navigation.mjs';

const pubsub = {console: true, project: 'demo', endpoint: '/_simulator/providers/gcp/pubsub/v1', reference: '/_simulator/docs/gcp-pubsub.html'};
const tasks = {...pubsub, endpoint: '/_simulator/providers/gcp/cloudtasks/v2', reference: '/_simulator/docs/gcp-cloud-tasks.html', locations: ['us-central1']};

test('The pages open only for the discovery of their own service', () => {
  assert.equal(serviceAvailable('gcp-pubsub', {gcpPubSub: pubsub}), true);
  assert.equal(serviceAvailable('gcp-cloud-tasks', {gcpCloudTasks: tasks}), true);
  assert.equal(serviceAvailable('gcp-cloud-scheduler', {gcpCloudScheduler: tasks}), false);
  for (const broken of [undefined, {...pubsub, console: false}, {...pubsub, project: '../other'}, {...pubsub, endpoint: 'https://example.invalid'}])
    assert.equal(serviceAvailable('gcp-pubsub', {gcpPubSub: broken}), false);
  for (const locations of [undefined, [], ['../x']]) assert.equal(serviceAvailable('gcp-cloud-tasks', {gcpCloudTasks: {...tasks, locations}}), false);
});

test('A list reads all pages, and bytes that are no text stay base64', async () => {
  const paths = [];
  const api = messaging(async (path, {method}) => { paths.push(method + ' ' + path); return {json: async () => paths.length === 1 ? {queues: ['a'], nextPageToken: 'x&y'} : {queues: ['b']}}; }, tasks, 'us-central1');
  assert.deepEqual(await api.list(api.parent + '/queues', 'queues'), ['a', 'b']);
  const list = 'GET /_simulator/providers/gcp/cloudtasks/v2/projects/demo/locations/us-central1/queues?pageToken=';
  assert.deepEqual(paths, [list, list + 'x%26y']);
  assert.deepEqual([decode(encode('日本 a')), decode('/w=='), decode()], ['日本 a', '/w==', '']);
  assert.equal(decode(encode('a'.repeat(300_000))).length, 300_000);
  assert.equal(targetOf({pubsubTarget: {topicName: 'projects/demo/topics/news'}}), 'Pub/Sub: news');
});
