const operations = ['ListMemberships', 'ListQuestions', 'AskQuestion', 'DeleteQuestion'];

export function rePostMemberAdvertised(capabilities) {
  const member = capabilities?.services?.['repostspace-member'];
  return !capabilities?.consoleScope && member?.console === true && Array.isArray(member.operations)
    && operations.every(name => member.operations.includes(name));
}

function validText(value, limit) {
  return typeof value === 'string' && value.length <= limit * 2 && /\P{White_Space}/u.test(value)
    && !/[\p{Cc}\p{Cs}\uFFFD]/u.test(value.replaceAll('\n', '')) && [...value].length <= limit;
}
export const validTitle = value => validText(value, 160) && !/[\n\u2028\u2029]/u.test(value);
export const validBody = value => validText(value, 4000);

function check(condition) {
  if (!condition) throw Error('Invalid re:Post Private member data.');
}

function id(value) {
  check(typeof value === 'string' && /^[a-zA-Z0-9_-]{1,128}$/.test(value));
  return value;
}

function collection(rows, limit, key) {
  check(Array.isArray(rows) && rows.length <= limit && new Set(rows.map(row => id(row?.[key]))).size === rows.length);
}

function checkQuestion(question) {
  id(question?.questionId);
  check(validTitle(question.title) && validBody(question.body) && typeof question.canDelete === 'boolean'
    && typeof question.createdAt === 'string' && Number.isFinite(Date.parse(question.createdAt)));
}

// These are local member routes. Only the authenticated session identifies the
// reader. Never send an accessor ID or a management API role as authority.
export function rePostMemberClient(request, region) {
  async function call(signal, path = '', method = 'GET', data) {
    signal.throwIfAborted();
    check(typeof region === 'string' && /^[a-z]{2}(?:-[a-z]+)+-\d+$/.test(region));
    const options = {method, signal, mode:'same-origin', redirect:'error', cache:'no-store'};
    if (data) {
      options.headers = {'Content-Type':'application/json'};
      options.body = JSON.stringify(data);
    }
    const response = await request('/_simulator/v1/repostspace/' + region + '/spaces' + path, options);
    signal.throwIfAborted();
    if (!response.ok) throw Object.assign(Error('Member request failed.'), {status:response.status});
    check(response.status === (method === 'POST' ? 201 : method === 'DELETE' ? 204 : 200));
    if (method === 'DELETE') return;
    const result = await response.json();
    signal.throwIfAborted();
    return result;
  }

  async function spaces(signal) {
    const result = await call(signal);
    collection(result?.spaces, 3, 'spaceId');
    for (const space of result.spaces) {
      check(typeof space.name === 'string' && space.name);
      collection(space.channels, 20, 'channelId');
      for (const channel of space.channels) {
        check(typeof channel.channelName === 'string' && channel.channelName && typeof channel.canAsk === 'boolean');
      }
    }
    return result.spaces;
  }

  function channel(spaceId, channelId) {
    const path = '/' + id(spaceId) + '/channels/' + id(channelId) + '/questions';
    return {
      async list(signal) {
        const result = await call(signal, path);
        check(typeof result?.canAsk === 'boolean');
        collection(result.questions, 50, 'questionId');
        result.questions.forEach(checkQuestion);
        return result;
      },
      async ask(title, body, signal) {
        check(validTitle(title) && validBody(body));
        const result = await call(signal, path, 'POST', {title, body});
        checkQuestion(result);
        check(result.canDelete && result.title === title && result.body === body);
      },
      remove(questionId, signal) {
        return call(signal, path + '/' + id(questionId), 'DELETE');
      },
    };
  }

  return {spaces, channel};
}

// Resolve selection from a fresh membership list before reading any content.
// A channel ID retained by a refresh cannot select a different space.
export async function memberBoard(client, choice, signal) {
  const spaces = await client.spaces(signal);
  const selected = spaces.find(row => row.spaceId === choice.spaceId);
  const space = selected ?? spaces.find(row => row.channels.length) ?? spaces[0];
  const channel = selected?.channels.find(row => row.channelId === choice.channelId) ?? space?.channels[0];
  if (!channel) return {spaces, space};
  const api = client.channel(space.spaceId, channel.channelId);
  const {canAsk, questions} = await api.list(signal);
  return {spaces, space, channel, api, questions, canAsk:channel.canAsk && canAsk};
}
