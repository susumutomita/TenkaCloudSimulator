// Pure helpers of the AWS User Notifications panel. Paths follow the official
// REST routes; every list is read page by page with the returned nextToken.
const page = (path, token, extra = {}) => {
  const query = new URLSearchParams({...extra, ...(token ? {nextToken: token} : {})}).toString();
  return path + (query ? '?' + query : '');
};

export const configsPath = token => page('/notification-configurations', token);
export const configPath = arn => '/notification-configurations/' + encodeURIComponent(arn);
export const rulesPath = (config, token) => page('/event-rules', token, {notificationConfigurationArn: config});
export const rulePath = arn => '/event-rules/' + encodeURIComponent(arn);
export const channelsPath = (config, token) => page('/channels', token, {notificationConfigurationArn: config});
export const channelPath = (action, arn) => '/channels/' + action + '/' + encodeURIComponent(arn);
export const eventsPath = token => page('/notification-events', token);
export const eventPath = arn => '/notification-events/' + encodeURIComponent(arn);

// A 200 or 201 with an empty body (Delete, Associate, Disassociate) is valid.
export function parseBody(text) {
  if (!text) return {};
  const value = JSON.parse(text);
  if (!value || typeof value !== 'object' || Array.isArray(value)) throw Error('Invalid response body.');
  return value;
}

export const errorText = (status, body) => (body.message || body.Message || 'HTTP ' + status) + (body.__type ? ' (' + body.__type + ')' : '');

// Pager: the first page is tokenless; each returned nextToken is stored at
// the index of the page it opens.
export const firstPage = () => ({tokens: [''], index: 0});
export function loaded(pager, nextToken) {
  const tokens = pager.tokens.slice(0, pager.index + 1);
  if (nextToken) tokens[pager.index + 1] = nextToken;
  return {tokens, index: pager.index};
}
export const hasNext = pager => pager.index + 1 < pager.tokens.length;
export const nextPage = pager => hasNext(pager) ? {tokens: pager.tokens, index: pager.index + 1} : pager;
export const previousPage = pager => ({tokens: pager.tokens, index: Math.max(0, pager.index - 1)});
export const currentToken = pager => pager.tokens[pager.index];

const text = value => typeof value === 'string';

function list(data, member) {
  if (!Array.isArray(data?.[member])) throw Error('Invalid ' + member + ' response.');
  return data[member];
}

export function configRows(data) {
  return list(data, 'notificationConfigurations').map(item => {
    if (!['arn', 'name', 'status', 'creationTime'].every(name => text(item?.[name]))) throw Error('Invalid notification configuration.');
    return {arn: item.arn, name: item.name, description: item.description || '', status: item.status,
      aggregation: item.aggregationDuration || '', created: item.creationTime};
  });
}

export function regionStatuses(summary) {
  return Object.entries(summary || {}).sort(([a], [b]) => a.localeCompare(b))
    .map(([region, value]) => ({region, status: value?.status || '', reason: value?.reason || ''}));
}

export function ruleRows(data) {
  return list(data, 'eventRules').map(item => {
    if (!['arn', 'source', 'eventType'].every(name => text(item?.[name])) || !Array.isArray(item.regions)) throw Error('Invalid event rule.');
    return {arn: item.arn, source: item.source, eventType: item.eventType, pattern: item.eventPattern || '', regions: regionStatuses(item.statusSummaryByRegion)};
  });
}

export function channelRows(data) {
  return list(data, 'channels').map(arn => {
    if (!text(arn)) throw Error('Invalid channel.');
    return {arn};
  });
}

export function eventRows(data) {
  return list(data, 'notificationEvents').map(item => {
    const summary = item?.notificationEvent;
    if (!text(item?.arn) || !text(item.creationTime) || !text(summary?.messageComponents?.headline)) throw Error('Invalid notification event.');
    return {arn: item.arn, config: item.notificationConfigurationArn, created: item.creationTime, headline: summary.messageComponents.headline,
      source: summary.sourceEventMetadata?.source || '', type: summary.notificationType || '', status: summary.eventStatus || ''};
  });
}

// The en_US text of a text part referenced by a message component.
export function eventText(content, reference) {
  return content?.textParts?.[reference]?.textByLocale?.en_US || '';
}

export function eventDetail(data) {
  const content = data?.content;
  if (!text(data?.arn) || !content?.messageComponents) throw Error('Invalid notification event.');
  const parts = content.messageComponents;
  return {arn: data.arn, headline: eventText(content, parts.headline), description: eventText(content, parts.completeDescription),
    dimensions: (parts.dimensions || []).map(d => ({name: eventText(content, d.name), value: eventText(content, d.value)})),
    occurred: content.sourceEventMetadata?.eventOccurrenceTime || '', region: content.sourceEventMetadata?.eventOriginRegion || ''};
}

export const splitRegions = value => value.split(/[\s,]+/).filter(Boolean);

const emptyFeedback = () => ({configs: null, rules: null, channels: null, events: null});

// The panel's requests and state. Reads of the selected configuration, the
// configuration list, the notification list and one notification detail each
// run in their own stream: starting a stream aborts its previous request, and a
// response is published only while its request is still current and, for the
// selected configuration, only while that configuration is still chosen.
// Writes run one at a time and report into the feedback of their own panel.
export function createNotificationsController(call, onChange) {
  let state = {configs: [], configPager: firstPage(), chosen: null, rules: [], rulePager: firstPage(), channels: [], channelPager: firstPage(),
    events: [], eventPager: firstPage(), detail: null, writing: false, loading: {}, feedback: emptyFeedback()};
  const streams = {};
  const set = patch => { state = {...state, ...patch}; onChange(state); };
  const feedback = (panel, value) => set({feedback: {...state.feedback, [panel]: value}});
  const begin = name => { streams[name]?.abort(); const handle = new AbortController(); streams[name] = handle; return handle; };
  const current = (name, handle) => streams[name] === handle && !handle.signal.aborted;
  async function read(name, panel, path, apply, still = () => true) {
    const handle = begin(name);
    set({loading: {...state.loading, [name]: true}});
    try {
      const data = await call(path, 'GET', handle.signal);
      if (current(name, handle) && still()) apply(data);
    } catch (error) {
      if (current(name, handle) && still()) feedback(panel, {type: 'error', message: error.message});
    } finally {
      if (current(name, handle)) { delete streams[name]; set({loading: {...state.loading, [name]: false}}); }
    }
  }
  const chosenIs = arn => () => state.chosen?.arn === arn;
  const loadConfigs = (pager = firstPage()) => read('configs', 'configs', configsPath(currentToken(pager)),
    data => set({configs: configRows(data), configPager: loaded(pager, data.nextToken)}));
  const loadEvents = (pager = firstPage()) => read('events', 'events', eventsPath(currentToken(pager)),
    data => set({events: eventRows(data), eventPager: loaded(pager, data.nextToken)}));
  const loadRules = (arn, pager = firstPage()) => read('rules', 'rules', rulesPath(arn, currentToken(pager)),
    data => set({rules: ruleRows(data), rulePager: loaded(pager, data.nextToken)}), chosenIs(arn));
  const loadChannels = (arn, pager = firstPage()) => read('channels', 'channels', channelsPath(arn, currentToken(pager)),
    data => set({channels: channelRows(data), channelPager: loaded(pager, data.nextToken)}), chosenIs(arn));
  const loadSelected = arn => Promise.all([loadRules(arn), loadChannels(arn)]);
  function select(item) {
    for (const name of ['rules', 'channels', 'detail']) { streams[name]?.abort(); delete streams[name]; }
    set({chosen: item || null, rules: [], channels: [], rulePager: firstPage(), channelPager: firstPage(), detail: null,
      feedback: {...state.feedback, rules: null, channels: null}});
    return item ? loadSelected(item.arn) : Promise.resolve();
  }
  const showEvent = arn => read('detail', 'events', eventPath(arn), data => set({detail: eventDetail(data)}));
  async function write(panel, work, done) {
    if (state.writing) return false;
    set({writing: true, feedback: {...state.feedback, [panel]: null}});
    try {
      await work();
      feedback(panel, {type: 'success', message: done});
    } catch (error) {
      feedback(panel, {type: 'error', message: error.message});
    } finally {
      set({writing: false});
    }
    return true;
  }
  const json = (path, method, body) => call(path, method, undefined, body);
  return {
    get state() { return state; },
    refresh: () => Promise.all([loadConfigs(), loadEvents()]),
    loadConfigs, loadEvents, select, showEvent,
    moveRules: pager => state.chosen && loadRules(state.chosen.arn, pager),
    moveChannels: pager => state.chosen && loadChannels(state.chosen.arn, pager),
    createConfig: (name, description, done) => write('configs', async () => {
      await json('/notification-configurations', 'POST', {name, description, aggregationDuration: 'NONE'});
      await loadConfigs();
    }, done),
    deleteConfig: done => {
      const target = state.chosen;
      return target ? write('configs', async () => {
        await json(configPath(target.arn), 'DELETE');
        if (state.chosen?.arn === target.arn) select(null);
        set({detail: null});
        await Promise.all([loadConfigs(), loadEvents()]);
      }, done) : Promise.resolve(false);
    },
    createRule: (body, done) => {
      const arn = state.chosen?.arn;
      return write('rules', async () => {
        await json('/event-rules', 'POST', {...body, notificationConfigurationArn: arn});
        await Promise.all([loadConfigs(state.configPager), state.chosen?.arn === arn && loadRules(arn)]);
      }, done);
    },
    deleteRule: (rule, done) => {
      const arn = state.chosen?.arn;
      return write('rules', async () => {
        await json(rulePath(rule), 'DELETE');
        await Promise.all([loadConfigs(state.configPager), state.chosen?.arn === arn && loadRules(arn)]);
      }, done);
    },
    changeChannel: (action, channel, done) => {
      const arn = state.chosen?.arn;
      return write('channels', async () => {
        await json(channelPath(action, channel), 'POST', {notificationConfigurationArn: arn});
        if (state.chosen?.arn === arn) await loadChannels(arn);
      }, done);
    },
    dispose: () => { for (const handle of Object.values(streams)) handle.abort(); },
  };
}
