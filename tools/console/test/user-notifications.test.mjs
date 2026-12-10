import test from 'node:test';
import assert from 'node:assert/strict';
import {channelPath, channelRows, configRows, configsPath, currentToken, errorText, eventDetail, eventRows, eventsPath, firstPage,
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
