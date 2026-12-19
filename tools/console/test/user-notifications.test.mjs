import test from 'node:test';
import assert from 'node:assert/strict';
import {createNotificationsController, channelPath, channelRows, configRows, configsPath, currentToken, errorText, eventDetail, eventRows, eventsPath, firstPage,
  hasNext, loaded, nextPage, parseBody, previousPage, regionStatuses, ruleRows, rulesPath, splitRegions} from '../src/user-notifications.mjs';

const config = 'arn:aws:notifications::000000000000:configuration/abcdefghijklmnopqrstuvwxyz0';

test('build the official routes with an encoded ARN and only a returned nextToken', () => {
  assert.equal(configsPath(''), '/notification-configurations');
  assert.equal(configsPath('t+1/='), '/notification-configurations?nextToken=t%2B1%2F%3D');
  assert.equal(rulesPath(config, ''), '/event-rules?notificationConfigurationArn=' + encodeURIComponent(config));
  assert.equal(channelPath('associate', 'arn:aws:consoleapp:us-east-1:000000000000:destination/a'), '/channels/associate/arn%3Aaws%3Aconsoleapp%3Aus-east-1%3A000000000000%3Adestination%2Fa');
  assert.equal(eventsPath('n'), '/notification-events?nextToken=n');
});

test('page forward twice and back with tokens stored at the page they open', () => {
  let pager = firstPage();
  assert.equal(currentToken(pager), '');
  pager = loaded(pager, 'second');
  assert.ok(hasNext(pager));
  pager = nextPage(pager);
  assert.equal(currentToken(pager), 'second');
  pager = loaded(pager, 'third');
  pager = nextPage(pager);
  assert.equal(currentToken(pager), 'third');
  pager = loaded(pager, undefined);
  assert.equal(hasNext(pager), false);
  assert.deepEqual(nextPage(pager), pager);
  pager = previousPage(previousPage(pager));
  assert.equal(currentToken(pager), '');
  // Reloading the first page without a token drops later pages.
  assert.deepEqual(loaded(pager, undefined), {tokens: [''], index: 0});
});

test('accept the empty body of Delete, AssociateChannel and DisassociateChannel', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{}'), {});
  assert.throws(() => parseBody('[]'), /Invalid/);
  assert.equal(errorText(402, {message: 'quota', __type: 'ServiceQuotaExceededException'}), 'quota (ServiceQuotaExceededException)');
  assert.equal(errorText(500, {}), 'HTTP 500');
});

test('show configurations, rules by Region, channels and notifications as listed', () => {
  assert.deepEqual(configRows({notificationConfigurations: [{arn: config, name: 'ops', description: 'd', status: 'PARTIALLY_ACTIVE', creationTime: '2026-11-06T12:00:00.123Z', aggregationDuration: 'NONE'}]}),
    [{arn: config, name: 'ops', description: 'd', status: 'PARTIALLY_ACTIVE', aggregation: 'NONE', created: '2026-11-06T12:00:00.123Z'}]);
  assert.deepEqual(regionStatuses({'us-east-1': {status: 'ACTIVE', reason: 'a'}, 'eu-west-1': {status: 'INACTIVE', reason: 'b'}}),
    [{region: 'eu-west-1', status: 'INACTIVE', reason: 'b'}, {region: 'us-east-1', status: 'ACTIVE', reason: 'a'}]);
  const [rule] = ruleRows({eventRules: [{arn: config + '/rule/x', source: 'aws.codecommit', eventType: 'CodeCommit Repository State Change', eventPattern: '', regions: ['us-east-1'],
    statusSummaryByRegion: {'us-east-1': {status: 'ACTIVE', reason: 'r'}}}]});
  assert.equal(rule.regions[0].status, 'ACTIVE');
  assert.deepEqual(channelRows({channels: ['arn:a']}), [{arn: 'arn:a'}]);
  const [event] = eventRows({notificationEvents: [{arn: 'e', notificationConfigurationArn: config, creationTime: 't',
    notificationEvent: {messageComponents: {headline: 'CodeCommit branch main created in app'}, sourceEventMetadata: {source: 'aws.codecommit'}, notificationType: 'INFORMATIONAL', eventStatus: 'HEALTHY'}}]});
  assert.equal(event.headline, 'CodeCommit branch main created in app');
  for (const bad of [null, {}, {notificationConfigurations: [{arn: config}]}, {eventRules: [{arn: 'a', source: 's', eventType: 'e'}]}]) {
    assert.throws(() => configRows(bad), /Invalid/);
  }
  assert.throws(() => eventRows({notificationEvents: [{arn: 'e', creationTime: 't', notificationEvent: {}}]}), /Invalid/);
  assert.throws(() => channelRows({channels: [5]}), /Invalid/);
});

test('resolve message components through their en_US text parts', () => {
  const text = value => ({type: 'LOCALIZED_TEXT', textByLocale: {en_US: value}});
  const detail = eventDetail({arn: 'e', content: {messageComponents: {headline: 'h', completeDescription: 'd', dimensions: [{name: 'k', value: 'v'}]},
    textParts: {h: text('Headline'), d: text('Description'), k: text('Branch'), v: text('main')},
    sourceEventMetadata: {eventOccurrenceTime: '2026-11-06T12:00:00.123Z', eventOriginRegion: 'us-east-1'}}});
  assert.deepEqual(detail, {arn: 'e', headline: 'Headline', description: 'Description', dimensions: [{name: 'Branch', value: 'main'}], occurred: '2026-11-06T12:00:00.123Z', region: 'us-east-1'});
  assert.throws(() => eventDetail({arn: 'e'}), /Invalid/);
  assert.deepEqual(splitRegions(' us-east-1, ap-northeast-1 ,,'), ['us-east-1', 'ap-northeast-1']);
});

// A fake transport: every request waits until the test answers it.
function transport() {
  const pending = [];
  const call = (path, method, signal, body) => new Promise((resolve, reject) => pending.push({path, method, signal, body, resolve, reject}));
  const take = prefix => {
    const index = pending.findIndex(item => item.path.startsWith(prefix));
    assert.ok(index >= 0, 'no pending ' + prefix + ' in ' + pending.map(p => p.path).join(', '));
    return pending.splice(index, 1)[0];
  };
  return {call, pending, take};
}
const settle = () => new Promise(resolve => setTimeout(resolve, 0));
const rulesOf = arn => ({eventRules: [{arn: arn + '/rule/r', source: 'aws.codecommit', eventType: 'CodeCommit Repository State Change', regions: ['us-east-1'], statusSummaryByRegion: {}}]});
const A = {arn: config.replace('0', 'a'), name: 'a'}, B = {arn: config.replace('0', 'b'), name: 'b'};

test('a configuration chosen later wins over the late rules of the previous one', async () => {
  const net = transport();
  const c = createNotificationsController(net.call, () => {});
  c.select(A);
  const aRules = net.take('/event-rules'), aChannels = net.take('/channels');
  c.select(B);
  assert.ok(aRules.signal.aborted && aChannels.signal.aborted);
  net.take('/event-rules').resolve(rulesOf(B.arn));
  net.take('/channels').resolve({channels: []});
  await settle();
  aRules.resolve(rulesOf(A.arn));
  aChannels.resolve({channels: ['arn:a']});
  await settle();
  assert.equal(c.state.chosen.arn, B.arn);
  assert.deepEqual(c.state.rules.map(r => r.arn), [B.arn + '/rule/r']);
  assert.deepEqual(c.state.channels, []);
});

test('a selection made while the first lists are loading still loads its rules', async () => {
  const net = transport();
  const c = createNotificationsController(net.call, () => {});
  c.refresh();
  c.select(A);
  net.take('/event-rules').resolve(rulesOf(A.arn));
  net.take('/channels').resolve({channels: ['arn:aws:consoleapp:us-east-1:000000000000:destination/x']});
  net.take('/notification-configurations').resolve({notificationConfigurations: [{...A, status: 'INACTIVE', creationTime: 't'}]});
  net.take('/notification-events').resolve({notificationEvents: []});
  await settle();
  assert.equal(c.state.rules.length, 1);
  assert.equal(c.state.channels.length, 1);
  assert.equal(c.state.configs.length, 1);
});

test('changing the selection and deleting the configuration clear the notification detail', async () => {
  const net = transport();
  const c = createNotificationsController(net.call, () => {});
  const detail = {arn: 'e', content: {messageComponents: {headline: 'h'}, textParts: {h: {textByLocale: {en_US: 'Headline'}}}}};
  c.showEvent('e');
  net.take('/notification-events/e').resolve(detail);
  await settle();
  assert.equal(c.state.detail.headline, 'Headline');
  c.select(A);
  assert.equal(c.state.detail, null);
  c.showEvent('e');
  net.take('/notification-events/e').resolve(detail);
  await settle();
  assert.ok(c.state.detail);
  const done = c.deleteConfig('deleted');
  const removal = net.take('/notification-configurations/');
  assert.equal(removal.method, 'DELETE');
  removal.resolve({});
  await settle();
  assert.equal(c.state.detail, null);
  assert.equal(c.state.chosen, null);
  net.take('/notification-configurations').resolve({notificationConfigurations: []});
  net.take('/notification-events').resolve({notificationEvents: []});
  assert.equal(await done, true);
  assert.deepEqual(c.state.feedback.configs, {type: 'success', message: 'deleted'});
});

test('each panel reports its own failure and writes run one at a time', async () => {
  const net = transport();
  const c = createNotificationsController(net.call, () => {});
  c.select(A);
  net.take('/event-rules').resolve(rulesOf(A.arn));
  net.take('/channels').reject(Error('channels unavailable'));
  await settle();
  assert.deepEqual(c.state.feedback.channels, {type: 'error', message: 'channels unavailable'});
  assert.equal(c.state.feedback.rules, null);
  assert.equal(c.state.feedback.configs, null);
  const first = c.createRule({source: 's', eventType: 'e', regions: ['us-east-1']}, 'created');
  assert.equal(await c.changeChannel('associate', 'arn:x', 'associated'), false);
  const create = net.take('/event-rules');
  assert.equal(create.method, 'POST');
  assert.equal(create.body.notificationConfigurationArn, A.arn);
  create.reject(Error('quota'));
  assert.equal(await first, true);
  assert.deepEqual(c.state.feedback.rules, {type: 'error', message: 'quota'});
  assert.deepEqual(c.state.feedback.channels, {type: 'error', message: 'channels unavailable'});
  assert.equal(c.state.writing, false);
});

test('a new selection starts empty: no rules, channels, detail or panel errors of the previous one', async () => {
  const net = transport();
  const c = createNotificationsController(net.call, () => {});
  c.select(A);
  net.take('/event-rules').resolve(rulesOf(A.arn));
  net.take('/channels').reject(Error('channels unavailable'));
  await settle();
  assert.equal(c.state.rules.length, 1);
  assert.deepEqual(c.state.feedback.channels, {type: 'error', message: 'channels unavailable'});
  c.select(B);
  assert.deepEqual(c.state.rules, []);
  assert.deepEqual(c.state.channels, []);
  assert.equal(c.state.feedback.channels, null);
  assert.equal(c.state.feedback.rules, null);
});

test('a delete clears the detail even when another configuration was chosen meanwhile', async () => {
  const net = transport();
  const c = createNotificationsController(net.call, () => {});
  const detail = {arn: 'e', content: {messageComponents: {headline: 'h'}, textParts: {h: {textByLocale: {en_US: 'Headline'}}}}};
  c.select(A);
  const done = c.deleteConfig('deleted');
  const removal = net.take('/notification-configurations/');
  c.select(B);
  c.showEvent('e');
  net.take('/notification-events/e').resolve(detail);
  await settle();
  assert.ok(c.state.detail);
  removal.resolve({});
  await settle();
  assert.equal(c.state.detail, null);
  assert.equal(c.state.chosen.arn, B.arn);
  net.take('/notification-configurations').resolve({notificationConfigurations: []});
  net.take('/notification-events').resolve({notificationEvents: []});
  await done;
});

test('a newer list request replaces a pending one instead of being dropped', async () => {
  const net = transport();
  const c = createNotificationsController(net.call, () => {});
  c.loadConfigs();
  c.loadConfigs();
  const [first, second] = net.pending.splice(0, 2);
  assert.ok(first && second, 'the second request was not sent');
  assert.ok(first.signal.aborted && !second.signal.aborted);
  second.resolve({notificationConfigurations: [{...B, status: 'ACTIVE', creationTime: 't'}]});
  first.resolve({notificationConfigurations: [{...A, status: 'INACTIVE', creationTime: 't'}]});
  await settle();
  assert.deepEqual(c.state.configs.map(r => r.name), ['b']);
});
