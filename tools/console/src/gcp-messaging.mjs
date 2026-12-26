import {base64} from './lambda-source.mjs';

const identifier = /^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
const providers = '/_simulator/providers/gcp/';

// The three services that hand messages on, by the ID of their page.
const services = {
  'gcp-pubsub': {capability: 'gcpPubSub', endpoint: providers + 'pubsub/v1', reference: '/_simulator/docs/gcp-pubsub.html', regional: false},
  'gcp-cloud-tasks': {capability: 'gcpCloudTasks', endpoint: providers + 'cloudtasks/v2', reference: '/_simulator/docs/gcp-cloud-tasks.html', regional: true},
  'gcp-cloud-scheduler': {capability: 'gcpCloudScheduler', endpoint: providers + 'cloudscheduler/v1', reference: '/_simulator/docs/gcp-cloud-scheduler.html', regional: true},
};
export const isMessaging = id => Object.hasOwn(services, id);

// Discovery is presentation only. The service checks its owner on every request.
export function messagingScope(id, capabilities) {
  const known = services[id], value = capabilities?.[known.capability];
  return value?.console === true && value.endpoint === known.endpoint && value.reference === known.reference
    && typeof value.project === 'string' && identifier.test(value.project)
    && (!known.regional || Array.isArray(value.locations) && value.locations.length > 0
      && value.locations.every(location => typeof location === 'string' && identifier.test(location))) ? value : null;
}

export const idOf = name => name.slice(name.lastIndexOf('/') + 1);

// encode and decode are the bytes fields of the APIs. Bytes that are no text stay base64.
export const encode = text => base64(new TextEncoder().encode(text));
export function decode(data = '') {
  try {
    return new TextDecoder('utf-8', {fatal: true}).decode(Uint8Array.from(atob(data), char => char.charCodeAt(0)));
  } catch {
    return data;
  }
}

// messaging calls a service. Paths begin after the project, or after the location when one is given.
export function messaging(request, scope, location) {
  const parent = 'projects/' + scope.project + (location ? '/locations/' + location : '');
  const base = scope.endpoint + '/';
  async function call(method, path, signal, body) {
    const response = await request(base + path, {method, signal, redirect: 'error',
      ...(body && {headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)})});
    return response.json();
  }
  async function list(path, member, signal) {
    const all = [];
    let token = '';
    do {
      const page = await call('GET', path + '?pageToken=' + encodeURIComponent(token), signal);
      all.push(...page[member] || []);
      token = page.nextPageToken || '';
    } while (token);
    return all;
  }
  return {parent, call, list};
}

// targetOf shows where a job sends.
export const targetOf = job => job.pubsubTarget ? 'Pub/Sub: ' + idOf(job.pubsubTarget.topicName)
  : 'App Engine: ' + job.appEngineHttpTarget.httpMethod + ' ' + job.appEngineHttpTarget.relativeUri;
