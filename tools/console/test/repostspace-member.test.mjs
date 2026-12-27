import assert from 'node:assert/strict';
import test from 'node:test';
import {
  memberBoard, rePostMemberAdvertised, rePostMemberClient, validBody, validTitle,
} from '../src/repostspace-member.mjs';

const region = 'us-east-1';
const spaces = '/_simulator/v1/repostspace/us-east-1/spaces';
const questions = spaces + '/s-1/channels/c1/questions';
const room = {channelId:'c1', channelName:'General', canAsk:true};
const space = {spaceId:'s-1', name:'Ops', channels:[room]};
const empty = {spaceId:'s-2', name:'Other', channels:[]};
const post = {questionId:'q_1', createdAt:'2026-03-14T12:00:00.732Z', canDelete:true,
  title:'質問', body:'Line 1\nLine 2'};
const signal = new AbortController().signal;

test('only the complete participant service is discoverable and input limits count code points', () => {
  const operations = ['ListMemberships','ListQuestions','AskQuestion','DeleteQuestion'];
  const caps = (operations, visible = true) => ({services:{'repostspace-member':{console:visible, operations}}});
  assert.ok(rePostMemberAdvertised(caps(operations)));
  assert.ok(!rePostMemberAdvertised(caps(operations, false)));
  assert.ok(!rePostMemberAdvertised({...caps(operations), consoleScope:{}}));
  for (const key of operations) assert.ok(!rePostMemberAdvertised(caps(operations.filter(op => op !== key))));
  for (const text of ['', '　 ', '\n', 'a\t', '\0text', 'a\ud800', '\ufffd']) {
    assert.ok(!validTitle(text) && !validBody(text));
  }
  for (const text of ['a\nb', 'a\u2028b', 'a\u2029b']) assert.ok(!validTitle(text) && validBody(text));
  assert.ok(validTitle('𠮷'.repeat(160)) && !validTitle('𠮷'.repeat(161)));
  assert.ok(validBody('𠮷'.repeat(4000)) && !validBody('𠮷'.repeat(4001)));
});

test('load the first visible channel and send only local question data and scoped paths', async () => {
  const calls = [];
  const replies = [Response.json({spaces:[empty, space]}), Response.json({canAsk:true, questions:[post]}),
    Response.json(post, {status:201}), new Response(null, {status:204})];
  const client = rePostMemberClient(async (path, options) => {
    assert.equal(options.signal, signal);
    assert.deepEqual([options.mode, options.redirect, options.cache], ['same-origin', 'error', 'no-store']);
    assert.deepEqual(options.headers, options.body && {'Content-Type':'application/json'});
    calls.push([options.method, path, options.body && JSON.parse(options.body)]);
    return replies.shift();
  }, region);
  const board = await memberBoard(client, {}, signal);
  assert.deepEqual(board.space, space);
  assert.deepEqual(board.channel, room);
  assert.ok(board.canAsk && board.questions[0].canDelete);
  await board.api.ask(post.title, post.body, signal);
  await board.api.remove(post.questionId, signal);
  assert.deepEqual(calls, [['GET', spaces, undefined], ['GET', questions, undefined],
    ['POST', questions, {title:post.title, body:post.body}], ['DELETE', questions + '/q_1', undefined]]);
});

test('recheck memberships, discard old permissions and keep a selected empty space empty', async () => {
  const calls = [];
  const replies = [{spaces:[space]}, {canAsk:false, questions:[{...post, canDelete:false}]},
    {spaces:[space, empty]}, {spaces:[{...space, channels:[]}]}, {spaces:[]}];
  const client = rePostMemberClient(async path => {
    calls.push(path);
    return Response.json(replies.shift());
  }, region);
  const choice = {spaceId:space.spaceId, channelId:room.channelId};
  const board = await memberBoard(client, choice, signal);
  assert.ok(!board.canAsk && !board.questions[0].canDelete);
  const other = await memberBoard(client, {spaceId:empty.spaceId}, signal);
  assert.deepEqual(other.space, empty);
  assert.equal(other.channel, undefined);
  assert.equal((await memberBoard(client, choice, signal)).questions, undefined);
  assert.equal((await memberBoard(client, choice, signal)).space, undefined);
  assert.deepEqual(calls, [spaces, questions, spaces, spaces, spaces]);
});

test('reject bad paths, duplicates, late replies and mismatched writes without exposing rejected data', async () => {
  const invalid = /Invalid re:Post/;
  const replies = [Response.json({spaces:[space, space]}), Response.json({spaces:[{...space, channels:[{...room, channelId:'..'}]}]}),
    Response.json({canAsk:true, questions:[{...post, canDelete:'true'}]}), Response.json({...post, body:'different'}, {status:201}),
    new Response('private', {status:403}), new Response(null, {status:200})];
  const client = rePostMemberClient(async () => replies.shift(), region);
  const api = client.channel('s-1', 'c1');
  assert.throws(() => client.channel('s-1', 'x/../y'), invalid);
  assert.throws(() => api.remove('../hidden', signal), invalid);
  await assert.rejects(api.ask(' ', 'text', signal), invalid);
  await assert.rejects(client.spaces(signal), invalid);
  await assert.rejects(client.spaces(signal), invalid);
  await assert.rejects(api.list(signal), invalid);
  await assert.rejects(api.ask(post.title, post.body, signal), invalid);
  await assert.rejects(api.list(signal), err => err.status === 403 && !err.message.includes('private'));
  await assert.rejects(api.remove('q_1', signal), invalid);
  assert.equal(replies.length, 0);
  const controller = new AbortController();
  const canceled = rePostMemberClient(async () => {
    controller.abort();
    return Response.json({spaces:[space]});
  }, region);
  await assert.rejects(memberBoard(canceled, {}, controller.signal), {name:'AbortError'});
});
