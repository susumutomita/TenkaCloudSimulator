// Pure helpers for the Amazon Q Developer in chat applications (AWS Chatbot)
// local notification panel. The simulator never posts to Amazon Chime; it
// records, for each Chime webhook configuration, the SNS messages published to
// the topics the configuration names, and the team operator reads them here.
const record = value => !!value && typeof value === 'object' && !Array.isArray(value);
const NAME = /^[A-Za-z0-9_-]{1,128}$/;

export function validName(name) {
  return typeof name === 'string' && NAME.test(name);
}

export function sinkPath(name) {
  if (!validName(name)) throw new RangeError('A configuration name has 1 to 128 letters, digits, hyphens or underscores.');
  return '/_simulator/v1/chatbot/sink/chime-webhook/' + encodeURIComponent(name) + '/notifications';
}

// Rows of the sink list; anything that is not a list of delivery records is an
// error, never an empty list.
export function notificationRows(body) {
  if (!record(body) || !Array.isArray(body.notifications) || typeof body.truncated !== 'boolean') {
    throw new TypeError('Unexpected local chat notification list.');
  }
  const rows = body.notifications.map(item => {
    if (!record(item) || !Number.isInteger(item.sequence) || typeof item.published !== 'number' ||
        ['messageId', 'topicArn', 'subject', 'message'].some(key => typeof item[key] !== 'string')) {
      throw new TypeError('Unexpected local chat notification.');
    }
    return {id: item.messageId, sequence: item.sequence, topic: item.topicArn, subject: item.subject, message: item.message,
      published: new Date(item.published * 1000).toISOString()};
  });
  return {rows, truncated: body.truncated};
}

// createLoader runs one load at a time. A new load aborts the previous one,
// and a result that arrives for a name that is no longer current is dropped,
// so one configuration's notifications are never shown under another name.
export function createLoader(request, setState) {
  let current = null;
  return {
    load(name) {
      current?.controller.abort();
      const controller = new AbortController();
      const run = {name, controller};
      current = run;
      setState({name, busy: true, error: '', page: null});
      let path;
      try {
        path = sinkPath(name);
      } catch (error) {
        setState({name, busy: false, error: error.message, page: null});
        return Promise.resolve();
      }
      return (async () => {
        try {
          const response = await request(path, {signal: controller.signal});
          const text = await response.text();
          if (response.status === 404) throw Error('No Amazon Chime webhook configuration has this name.');
          if (!response.ok) throw Error(text.trim() || 'The local notifications could not be read.');
          const page = notificationRows(JSON.parse(text));
          if (current === run) setState({name, busy: false, error: '', page});
        } catch (error) {
          if (current === run && error.name !== 'AbortError') setState({name, busy: false, error: error.message, page: null});
        }
      })();
    },
    cancel() {
      current?.controller.abort();
      current = null;
    },
  };
}
