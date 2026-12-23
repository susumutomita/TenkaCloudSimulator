// Runs the layer that hands selected HTTPS requests to Tenka in a copy of the
// request API of the emulator's Lambda runtime, with queues and objects in memory.
import assert from "node:assert/strict";
import {createHash} from "node:crypto";
import {EventEmitter} from "node:events";
import {readFileSync} from "node:fs";
import Module, {createRequire} from "node:module";
import {Readable} from "node:stream";
import test, {beforeEach} from "node:test";
import {gzipSync} from "node:zlib";

const require = createRequire(import.meta.url);
const path = "../../internal/aws/provision/node_egress.cjs";
const fetchPath = "../../internal/aws/provision/node_fetch.cjs";
const session = "AROATESTROLE0001:reports";
const bucket = "tenka-egress-000000000000-us-east-1";
const requests = "https://sqs.us-east-1.amazonaws.com/000000000000/tenka-egress";
const api = "https://api.example.com";

// The runtime sends a request in the microtask after end, and gets the answer
// from httpSend at once.
const codes = {unknown_service: "ENOTFOUND", timed_out: "ETIMEDOUT", failed: "ECONNREFUSED"};
class ClientRequest extends EventEmitter {
  constructor(url, options, callback) {
    super();
    const {protocol, hostname, port, pathname, search} = new URL(url);
    Object.assign(this, {protocol, host: hostname, port, path: pathname + search, method: options.method ?? "GET", _held: {}, _chunks: [], _ended: false, writableEnded: false, destroyed: false});
    for (const [name, value] of Object.entries(options.headers ?? {})) this.setHeader(name, value);
    if (callback) this.once("response", callback);
  }
  setHeader(name, value) { this._held[name.toLowerCase()] = value; }
  getHeaders() { return {...this._held}; }
  write(chunk, encoding) {
    if (this._ended) return this.emit("error", new Error("write after end"));
    this._chunks.push(Buffer.from(chunk, encoding));
  }
  end(chunk, encoding, callback) {
    const done = [chunk, encoding, callback].find(value => typeof value === "function");
    if (chunk && chunk !== done) this.write(chunk, encoding);
    if (this._ended) return this;
    this._ended = this.writableEnded = true;
    if (done) this.once("finish", done);
    Promise.resolve().then(() => {
      if (this.destroyed) return;
      const headers = Object.entries(this._held).flatMap(([name, value]) => [value].flat().map(one => [name, String(one)]));
      const answer = JSON.parse(globalThis.__lambdaRuntime.httpSend(this.method, `${this.protocol}//${this.host}${this.port && `:${this.port}`}${this.path}`, JSON.stringify(headers), Buffer.concat(this._chunks).toString("base64")));
      this.emit("finish");
      if (answer.refused) this.emit("error", Object.assign(new Error(answer.detail), {code: codes[answer.refused]}));
      else this.emit("response", Object.assign(Readable.from([Buffer.from(answer.body, "base64")]), answer, {statusCode: answer.status, statusMessage: answer.reason, rawHeaders: answer.headers.flat()}));
    });
    return this;
  }
  destroy(error) {
    this.destroyed = true;
    if (error) this.emit("error", error);
  }
}

let calls, objects, queues, sent, native, tenka, clock, budget, stores, due;
const replies = ({environment}) => `${requests}-${createHash("sha256").update(`${session}/${environment}`).digest("hex").slice(0, 32)}`;
const answered = (status, body = {}) => ({outcome: "answered", status, body: JSON.stringify(body)});
function awsCall(service, operation, region, text) {
  const input = JSON.parse(text);
  calls.push(operation);
  assert.equal(region, "us-east-1");
  if (budget-- <= 0) return {outcome: "not_made", detail: "one invocation may make at most 256 AWS SDK calls"};
  switch (operation) {
    case "GetCallerIdentity": return answered(200, {Account: "000000000000", UserId: session});
    case "GetObject":
      assert.equal(input.Bucket, bucket);
      return objects.has(input.Key) ? answered(200, {Body: objects.get(input.Key)}) : answered(403);
    case "PutObject":
      if (!stores) return answered(403);
      objects.set(input.Key, input.Body);
      return answered(200);
    case "SendMessage": {
      assert.equal(input.QueueUrl, requests);
      if (input.MessageBody.length > 1 << 20) return answered(400);
      const message = JSON.parse(input.MessageBody);
      const name = replies(message);
      sent.push(message);
      tenka(message, reply => queues.set(name, [...queues.get(name) ?? [], {Body: JSON.stringify({id: message.id, headers: [], body: null, ...reply})}]));
      return answered(200);
    }
    case "ReceiveMessage": {
      calls.push(input.WaitTimeSeconds);
      if (due.at <= clock + input.WaitTimeSeconds * 1000) {
        const {at, arrive} = due;
        [clock, due] = [Math.max(clock, at), {}];
        arrive();
      }
      const messages = queues.get(input.QueueUrl);
      if (!messages) return answered(400);
      if (messages.length === 0) clock += input.WaitTimeSeconds * 1000;
      queues.set(input.QueueUrl, []);
      return answered(200, {Messages: messages});
    }
  }
  throw new Error(`unexpected ${operation}`);
}

const load = Module._load;
const client = {ClientRequest, request: (...input) => new ClientRequest(...input)};
Module._load = (name, ...rest) => ["node:http", "node:https"].includes(name) ? client : name === "/opt/nodejs/tenka-compat.cjs" ? {} : load(name, ...rest);
globalThis.Response = class {}; // The runtime's own has no body.
require(fetchPath);
const {end} = ClientRequest.prototype;
const now = Date.now;
beforeEach(() => {
  [calls, sent, native, clock, budget, stores, due] = [[], [], [], 0, 256, true, {}];
  objects = new Map([["hosts.json", Buffer.from('["api.example.com","files.example.com","codebuild.us-east-1.amazonaws.com"]').toString("base64")]]);
  queues = new Map();
  tenka = (message, reply) => reply({status: 200, reason: "OK", body: Buffer.from("fine").toString("base64")});
  Date.now = () => now() + clock;
  Object.assign(process.env, {AWS_REGION: "us-east-1", AWS_ACCESS_KEY_ID: "ASIAOWNKEY"});
  globalThis.__lambdaRuntime = Object.freeze({
    awsCall: (...request) => JSON.stringify(awsCall(...request)),
    httpSend: (...request) => { native.push(request); return JSON.stringify({refused: "unknown_service", detail: ""}); },
  });
  ClientRequest.prototype.end = end;
  delete require.cache[require.resolve(path)];
  require(path);
});

const send = (url, options = {}, ...body) => new Promise((resolve, reject) => {
  const request = new ClientRequest(url, options, resolve);
  request.on("error", reject);
  request.end(...body);
});
const text = message => Buffer.from(message.body, "base64").toString();

test("fetch hands over the whole request and returns the whole answer", async () => {
  tenka = (message, reply) => reply({status: 201, reason: "Created", headers: [["set-cookie", "a=1"], ["set-cookie", "b=2"], ["x-id", "7"]], body: Buffer.from("made").toString("base64")});
  const response = await fetch(`${api}/items?a=%20b#part`, {method: "POST", body: '{"a":1}', headers: {Authorization: "Bearer t", "Accept-Encoding": "gzip"}});
  assert.deepEqual([response.status, response.statusText, response.url, response.redirected, response.headers.getSetCookie(), response.headers.get("x-id"), await response.text()],
    [201, "Created", `${api}/items?a=%20b`, false, ["a=1", "b=2"], "7", "made"]);
  const [{id, environment, ...message}] = sent;
  assert.match(id + environment, /^[0-9a-f]{64}$/);
  assert.deepEqual({...message, headers: Object.fromEntries(message.headers), body: text(message)}, {method: "POST", url: `${api}/items?a=%20b`, body: '{"a":1}',
    headers: {accept: "*/*", "accept-encoding": "gzip", "accept-language": "*", authorization: "Bearer t", "content-length": "7", "content-type": "text/plain;charset=UTF-8", "sec-fetch-mode": "cors", "user-agent": "node"}});
  await fetch(new URL(api), {method: "POST", body: new URLSearchParams({grant_type: "x"}), headers: {"user-agent": "mine"}});
  assert.equal(new Headers(sent[1].headers).get("content-type"), "application/x-www-form-urlencoded;charset=UTF-8");
  assert.equal(new Headers(sent[1].headers).get("user-agent"), "mine");
  await fetch(new Request(api, {method: "PUT", body: "z", headers: {"content-type": "a/b"}}));
  assert.deepEqual([sent[2].method, text(sent[2]), new Headers(sent[2].headers).get("content-type")], ["PUT", "z", "a/b"]);
  tenka = (message, reply) => reply({status: 204});
  assert.equal((await fetch(api)).status, 204);
  assert.deepEqual(native, []);
  // Tenka does not unpack a body, and reads the bytes of a header as UTF-8.
  tenka = (message, reply) => reply({status: 200, headers: [["content-encoding", "gzip"], ["x-name", "日本"], ["x-city", "Zürich"]], body: gzipSync("unpacked").toString("base64")});
  const packed = await fetch(api);
  assert.deepEqual([await packed.text(), Buffer.from(packed.headers.get("x-name"), "latin1").toString(), packed.headers.get("x-city")], ["unpacked", "日本", "Zürich"]);
  // It hands over the address of a redirect as text, not as bytes.
  for (const [location, path] of [["/é", "/%C3%A9"], ["/Zürich/日本", "/Z%C3%BCrich/%E6%97%A5%E6%9C%AC"]]) {
    tenka = (message, reply) => reply(message.url.endsWith("/from") ? {status: 302, headers: [["location", location]]} : {status: 200});
    assert.equal((await fetch(`${api}/from`)).url, new URL(path, api).href);
  }
});

test("https.request gets the answer in the runtime's own form", async () => {
  let finished = false;
  const answer = await send(`${api}/a%2Fb?c`, {method: "PATCH", headers: {"X-Multi": ["1", "2"], "X-N": 3}}, "68656c6c6f", "hex", () => { finished = true; });
  assert.deepEqual([answer.status, text(answer), finished], [200, "fine", true]);
  assert.deepEqual([sent[0].method, sent[0].url, sent[0].headers, text(sent[0])], ["PATCH", `${api}/a%2Fb?c`, [["x-multi", "1"], ["x-multi", "2"], ["x-n", "3"]], "hello"]);
  await send(api, {}, () => { finished = "again"; });
  assert.equal(finished, "again");
  for (const [refused, detail] of [["timed_out", "late"], ["failed", "no route"]]) {
    tenka = (message, reply) => reply({refused, detail});
    await assert.rejects(send(api), {code: codes[refused], message: detail});
  }
  assert.deepEqual(native, []);
});

test("a request that ended accepts nothing more", async () => {
  const request = new ClientRequest(api, {});
  const errors = [];
  request.on("error", error => errors.push(error.message));
  const response = new Promise(resolve => request.once("response", resolve));
  request.end("a");
  request.write("b");
  assert.equal(request.end(), request);
  await response;
  assert.deepEqual([errors, sent.length, text(sent[0])], [["write after end"], 1, "a"]);
});

test("other requests stay with the runtime", async () => {
  for (const url of ["https://www.example.com/", "https://old.api.example.com/", "https://oldapi.example.com/", "http://api.example.com/", `${api}:8443/`]) {
    await assert.rejects(fetch(url, {method: "POST"}), error => error.message === "fetch failed" && error.cause.code === "ENOTFOUND");
    assert.deepEqual(native.pop().slice(0, 2), ["POST", url]);
    await assert.rejects(send(url), {code: "ENOTFOUND"});
    assert.equal(native.pop()[1], url);
  }
  await assert.rejects(fetch("/relative"), {name: "TypeError", message: "Failed to parse URL from /relative"});
  assert.deepEqual(sent, []);
  // The list is read once a minute, and Tenka removes the hosts when it stops.
  assert.equal(calls.filter(name => name === "GetObject").length, 1);
  objects.delete("hosts.json");
  assert.equal((await fetch(api)).status, 200);
  clock += 61_000;
  await assert.rejects(fetch(api), error => error.cause.code === "ENOTFOUND");
  assert.equal(native.length, 1);
});

test("fetch follows redirects and checks each host", async () => {
  const redirect = (status, location) => { tenka = (message, reply) => reply(sent.length === 1 ? {status, headers: [["Location", location]]} : {status: 200, body: ""}); };
  for (const [status, method, next, body] of [[301, "POST", "GET", ""], [302, "POST", "GET", ""], [303, "PUT", "GET", ""], [303, "HEAD", "HEAD", ""], [302, "PUT", "PUT", "b"], [307, "POST", "POST", "b"], [308, "POST", "POST", "b"]]) {
    sent = [];
    redirect(status, "/next");
    const response = await fetch(`${api}/first`, {method, ...(method !== "HEAD" && {body: "b"}), headers: {authorization: "t"}});
    assert.deepEqual([response.url, response.redirected, sent[1].method, text(sent[1]), new Headers(sent[1].headers).get("authorization"), new Headers(sent[1].headers).has("content-type")],
      [`${api}/next`, true, next, body, "t", body !== ""], `${status} ${method}`);
  }
  sent = [];
  redirect(302, "https://files.example.com/x");
  await fetch(api, {headers: {authorization: "t", cookie: "c", "x-kept": "1"}});
  assert.deepEqual(["authorization", "cookie", "x-kept"].map(name => new Headers(sent[1].headers).has(name)), [false, false, true]);
  sent = [];
  redirect(302, "https://www.example.com/x");
  await assert.rejects(fetch(api, {headers: {authorization: "t"}}), error => error.cause.code === "ENOTFOUND");
  const [[, url, headers]] = native;
  assert.deepEqual([url, new Headers(JSON.parse(headers)).has("authorization"), sent.length], ["https://www.example.com/x", false, 1]);
  sent = [];
  assert.equal((await fetch(api, {redirect: "manual"})).status, 302);
  sent = [];
  await assert.rejects(fetch(api, {redirect: "error"}), {name: "TypeError", message: "fetch failed"});
  tenka = (message, reply) => reply({status: 302, headers: [["location", "/again"]]});
  sent = [];
  await assert.rejects(fetch(api), error => error.cause.message === "redirect count exceeded");
  assert.equal(sent.length, 21);
  assert.equal(new Set(sent.map(({id}) => id)).size, 21);
});

test("fetch reports refusals and aborts", async () => {
  for (const [refused, code] of [["unknown_service", "ENOTFOUND"], ["timed_out", "ETIMEDOUT"], ["failed", "ECONNREFUSED"]]) {
    tenka = (message, reply) => reply({refused, detail: refused});
    await assert.rejects(fetch(api), error => error.name === "TypeError" && error.message === "fetch failed" && error.cause.code === code);
  }
  const count = sent.length;
  await assert.rejects(fetch(api, {signal: AbortSignal.abort(new Error("before"))}), {message: "before"});
  assert.equal(sent.length, count);
  tenka = () => {};
  queues = new Map(); // Without a queue, the wait uses real pauses.
  const start = Date.now();
  const controller = new AbortController();
  setTimeout(() => controller.abort(new Error("during")), 20);
  await assert.rejects(fetch(api, {signal: controller.signal}), {message: "during"});
  const request = new ClientRequest(api, {});
  const received = [];
  for (const name of ["response", "error"]) request.on(name, value => received.push(value.message));
  setTimeout(() => request.destroy(new Error("gone")), 20);
  request.end();
  await new Promise(resolve => setTimeout(resolve, 60));
  assert.deepEqual([received, sent.length - count], [["gone"], 2]);
  assert.ok(Date.now() - start < 5_000, "an abort ends the wait");
});

test("large bodies go through the function's own folder", async () => {
  const large = Buffer.alloc(6 << 20, "large body ");
  tenka = ({id, stored}, reply) => {
    assert.equal(stored, true);
    objects.set(`${session}/${id}/response`, objects.get(`${session}/${id}/request`));
    reply({status: 200, stored: true});
  };
  const response = await fetch(api, {method: "PUT", body: large});
  assert.ok(Buffer.from(await response.arrayBuffer()).equals(large));
  assert.equal(sent[0].body, "");
  await assert.rejects(fetch(api, {method: "PUT", body: Buffer.alloc((6 << 20) + 1)}), error => /at most 6 MiB/.test(error.cause.message));
  await assert.rejects(fetch(api, {headers: {"x-long": "x".repeat(1 << 20)}}), error => /headers may be too large/.test(error.cause.message));
  tenka = (message, reply) => reply({status: 200, stored: true});
  await assert.rejects(fetch(api), error => /cannot read the response body/.test(error.cause.message));
  stores = false;
  await assert.rejects(fetch(api, {method: "PUT", body: large}), error => /request body was not accepted/.test(error.cause.message));
  assert.equal(sent.length, 2);
});

test("a service of Tenka gets the operation, not the credentials", async () => {
  const headers = {authorization: "AWS4-HMAC-SHA256 Credential=ASIAOWNKEY/20261222/us-east-1/codebuild/aws4_request, Signature=s", "x-amz-security-token": "secret",
    "x-amz-target": "CodeBuild_20161006.StartBuild", "content-type": "application/x-amz-json-1.1"};
  const url = "https://codebuild.us-east-1.amazonaws.com/";
  assert.equal((await send(url, {method: "POST", headers}, "{}")).status, 200);
  assert.deepEqual(sent[0].headers, [["x-amz-target", "CodeBuild_20161006.StartBuild"], ["content-type", "application/x-amz-json-1.1"]]);
  for (const authorization of ["AWS4-HMAC-SHA256 Credential=ASIAOWNKEYS/20261222/us-east-1/codebuild/aws4_request", ""]) {
    await assert.rejects(send(url, {method: "POST", headers: {...headers, authorization}}, "{}"), /only the credentials of the function's own role/);
  }
  assert.equal(sent.length, 1);
});

test("requests in parallel share one wait", async () => {
  const replies = [];
  tenka = (message, reply) => {
    replies.unshift(() => reply({status: 200, body: Buffer.from(message.url).toString("base64")}));
    if (replies.length === 3) for (const answer of replies) answer();
  };
  const bodies = await Promise.all(["a", "b", "c"].map(name => fetch(`${api}/${name}`).then(response => response.text())));
  assert.deepEqual(bodies, ["a", "b", "c"].map(name => `${api}/${name}`));
  assert.deepEqual(calls.filter(call => typeof call === "string"), ["GetCallerIdentity", "GetObject", "SendMessage", "SendMessage", "SendMessage", "ReceiveMessage"]);
  calls = [];
  tenka = (message, reply) => reply({status: 200});
  await fetch(api);
  assert.deepEqual(calls, ["SendMessage", "ReceiveMessage", 1]);
  // Until Tenka has created the queue, the pauses get longer.
  queues = new Map();
  calls = [];
  tenka = (message, reply) => setTimeout(reply, 60, {status: 200});
  await Promise.all(["a", "b", "c"].map(name => fetch(`${api}/${name}`)));
  const waits = calls.filter(call => call === "ReceiveMessage").length;
  assert.ok(waits <= 6, `${waits} calls`);
});

test("a wait costs few calls and ends", async () => {
  tenka = () => {}; // Tenka creates the queue, and never answers.
  setTimeout(() => queues.set(replies(sent[0]), []), 30);
  let ticks = 0;
  const timer = setInterval(() => ticks++, 1);
  await assert.rejects(fetch(api), error => error.cause.code === "ETIMEDOUT" && /within 60 seconds/.test(error.cause.message));
  clearInterval(timer);
  const waits = calls.filter(call => typeof call === "number");
  assert.ok(ticks > 0 && waits.length < 30, `${ticks} ticks, ${waits.length} waits`);
  assert.deepEqual([waits.at(0), waits.at(-1), waits.every((wait, i) => i === 0 || wait >= waits[i - 1])], [1, 5, true]);
});

test("the end of the call budget is an error, not a wait", async () => {
  assert.equal((await fetch(api)).status, 200);
  budget = 0;
  await assert.rejects(fetch(api), error => error.message === "fetch failed" && /at most 256/.test(error.cause.message));
  budget = 1;
  await assert.rejects(send(api), /at most 256/);
  budget = 0;
  clock += 61_000; // The list of hosts cannot be read again, and stays.
  await assert.rejects(fetch(api), error => /at most 256/.test(error.cause.message));
  // The last call receives a reply whose body needs one more.
  tenka = ({id}, reply) => {
    objects.set(`${session}/${id}/response`, "");
    reply({status: 200, stored: true});
  };
  budget = 2;
  await assert.rejects(fetch(api), error => /at most 256/.test(error.cause.message));
  budget = 2;
  await assert.rejects(send(api), /at most 256/);
  budget = 256;
  assert.equal((await fetch(api)).status, 200);
  assert.deepEqual(native, []);
});

const lacks = (action, resource = "") => `{"message":"User: x is not authorized to perform: ${action}${resource} because no identity-based policy allows the ${action} action"}`;
const base64 = value => Buffer.from(value).toString("base64");

test("Tenka decides about a request that the emulator refused", async () => {
  const url = "https://cognito-idp.us-east-1.amazonaws.com/", target = "AWSCognitoIdentityProviderService.AdminDisableUser";
  const sign = (key, service) => ({authorization: `AWS4-HMAC-SHA256 Credential=${key}/20200101/us-east-1/${service}/aws4_request, SignedHeaders=host`});
  const headers = {...sign("ASIAOWNKEY", "cognito-idp"), "x-amz-target": target, "x-amz-date": "20200101T000000Z", "X-Amz-Security-Token": "own", "x-amz-invocation-type": "Event", accept: "*/*"};
  const refusal = {status: 400, headers: [["X-Amzn-ErrorType", "AccessDeniedException:"]], body: base64(lacks("cognito-idp:AdminDisableUser", " on resource: arn:aws:cognito-idp:us-east-1:000000000000:userpool/readers"))};
  objects.set("hosts.json", base64('["?"]'));
  let first = refusal;
  globalThis.__lambdaRuntime = Object.freeze({
    awsCall: (...request) => JSON.stringify(awsCall(...request)),
    httpSend: (...request) => { native.push(request); return JSON.stringify(first); },
  });
  ClientRequest.prototype.end = end;
  delete require.cache[require.resolve(path)];
  require(path);
  const status = async (more = {}, to = url) => (await send(to, {method: "POST", headers: {...headers, ...more}}, "{}")).statusCode;
  assert.equal(await status(), 200);
  assert.deepEqual([native.length, sent.length, text(sent[0])], [1, 1, "{}"]);
  assert.deepEqual([sent[0].scope, sent[0].refusal], ["us-east-1/cognito-idp", {status: 400, type: "AccessDeniedException:", body: refusal.body}]);
  assert.deepEqual(sent[0].headers.map(([name]) => name.toLowerCase()).sort(), ["x-amz-invocation-type", "x-amz-target"]);
  assert.equal(await status({}, "https://iam.amazonaws.com/"), 200); // a name without a Region
  tenka = (message, reply) => reply({refused: "failed", detail: "no"});
  assert.equal(await status(), 400); // The function sees the first answer.
  assert.equal(sent.length, 3);
  for (const other of [sign("ASIAOTHER", "cognito-idp"), sign("ASIAOWNKEY", "s3"), {authorization: ""}]) assert.equal(await status(other), 400);
  assert.equal(await status({}, "https://elsewhere.example/"), 400);
  for (first of [{status: 200, headers: [], body: ""}, {status: 400, headers: [], body: base64("other")}]) assert.equal(await status(), first.status);
  assert.equal(sent.length, 3);
  first = refusal;
  objects.set("hosts.json", base64("[]"));
  clock += 61_000;
  assert.equal(await status(), 400); // Nobody evaluates conditions.
  assert.equal(sent.length, 3);
});

test("Tenka decides about a refused call of the runtime's own AWS SDK too", () => {
  const refusal = {outcome: "answered", status: 403, body: lacks("cloudwatch:PutMetricData"), errorType: null, requestId: "r1", blobs: [], instants: []};
  objects.set("hosts.json", base64('["?"]'));
  let first = refusal, asked = 0;
  globalThis.__lambdaRuntime = Object.freeze({awsCall(service, operation, area, input, ...more) {
    if (more.length === 0) return JSON.stringify(awsCall(service, operation, area, input));
    asked++;
    return JSON.stringify(first);
  }});
  delete require.cache[require.resolve(path)];
  require(path);
  const call = (service, operation, input, ...rest) => JSON.parse(globalThis.__lambdaRuntime.awsCall(service, operation, "us-east-1", JSON.stringify(input), ...rest.length ? rest : ["", ""]));
  const put = (...rest) => call("cloudwatch", "PutMetricData", {Namespace: "App"}, ...rest);
  tenka = (message, reply) => reply({status: 200, body: base64("{}")});
  assert.deepEqual(put(), {...refusal, status: 200, body: "{}"});
  assert.deepEqual([asked, sent.length, sent[0].url, text(sent[0]), sent[0].headers], [1, 1, "https://monitoring.us-east-1.amazonaws.com/", '{"Namespace":"App"}', [["content-type", "application/x-amz-json-1.0"], ["x-amz-target", "GraniteServiceVersion20100801.PutMetricData"]]]);
  assert.deepEqual([sent[0].scope, sent[0].refusal], ["us-east-1/monitoring", {status: 403, type: "", body: base64(refusal.body)}]);
  const answers = {
    "cognito-identity-provider ListUsers": [{Users: [{Username: "a", UserCreateDate: 1.5}]}, [], [["Users", 0, "UserCreateDate"]]],
    "dynamodb GetItem": [{Item: {a: {S: "x"}, "x.y": {M: {B: {B: "aGk="}}}, d: {BS: ["MQ=="]}}}, [["Item", "x.y", "M", "B", "B"], ["Item", "d", "BS", 0]], []],
    "kms Decrypt": [{Plaintext: "aGk=", KeyId: "k"}, [["Plaintext"]], []],
    "cloudwatch-logs DescribeLogGroups": [{logGroups: [{creationTime: 1}]}, [], []],
  };
  for (const [name, [body, blobs, instants]] of Object.entries(answers)) {
    tenka = (message, reply) => reply({status: 200, body: base64(JSON.stringify(body))});
    assert.deepEqual(call(...name.split(" "), {}), {...refusal, status: 200, body: JSON.stringify(body), blobs, instants}, name);
  }
  tenka = (message, reply) => reply({status: 400, headers: [["x-amzn-errortype", "UserNotFoundException:"]], body: base64('{"__type":"UserNotFoundException"}')});
  assert.deepEqual(put(), {...refusal, status: 400, body: '{"__type":"UserNotFoundException"}', errorType: "UserNotFoundException:"}); // the service's own error
  assert.equal(sent.length, 6);
  tenka = (message, reply) => reply({refused: "failed", detail: "no"});
  assert.deepEqual(put(), refusal); // The function sees the first answer.
  assert.deepEqual([put("{}", ""), put("", "https://a.example"), call("lambda", "Invoke", {})], [refusal, refusal, refusal]);
  for (first of [{...refusal, status: 200, body: "{}"}, {...refusal, body: '{"message":"other"}'}, {outcome: "not_made", detail: "x"}]) assert.deepEqual(put(), first);
  assert.equal(sent.length, 7);
  first = refusal;
  objects.set("hosts.json", base64("[]"));
  clock += 61_000;
  assert.deepEqual(put(), refusal); // Nobody evaluates conditions.
  assert.equal(sent.length, 7);
});

// The stand-in for a container image asks again and again until the image has
// its answer. Tenka answers each request after this time. Its way can take seconds.
const answerTime = Number(/imageAnswerTime\s+= (\d+) \* time\.Second/.exec(readFileSync(new URL("../../internal/aws/function_containers.go", import.meta.url), "utf8"))[1]);
const standIn = async (seconds, event, way = 0.25) => {
  objects.set("hosts.json", Buffer.from('["function-images.tenka.internal"]').toString("base64"));
  const asked = [];
  tenka = (message, reply) => {
    const stored = message.stored && objects.get(`${session}/${message.id}/request`);
    if (!queues.has(replies(message))) setTimeout(() => queues.set(replies(message), []), 200);
    asked.push([new URL(message.url).pathname, JSON.parse(Buffer.from(stored || message.body, "base64"))]);
    const at = Math.min(clock + (answerTime + way) * 1000, seconds * 1000);
    const answer = at < seconds * 1000 ? {running: true} : {payload: "high tide"};
    due = {at, arrive: () => reply({status: 200, body: Buffer.from(JSON.stringify(answer)).toString("base64")})};
  };
  const {handler} = require("../../internal/aws/provision/function_image.cjs");
  const context = {awsRequestId: "event-1", getRemainingTimeInMillis: () => 900_000 - clock, invokedFunctionArn: "arn", logGroupName: "group", logStreamName: "stream"};
  return {asked, answer: await handler(event, context)};
};

test("a container image can work for 15 minutes", async () => {
  for (const way of [0.25, 1, 2.25, 3, 5, 10]) {
    [clock, budget] = [0, 256];
    const {asked, answer} = await standIn(899, {tide: 1}, way);
    assert.equal(answer, "high tide");
    assert.deepEqual([asked[0][0], asked[0][1].event, asked.slice(1).every(([path, {id}]) => path === "/wait" && id === "event-1")], ["/invoke", {tide: 1}, true]);
    assert.ok(budget >= 8, `${256 - budget} calls`);
  }
});

test("a container image gets the largest event", async () => {
  const event = "x".repeat((6 << 20) - 2);
  const {asked, answer} = await standIn(1, event);
  assert.deepEqual([answer, asked.length, asked[0][1].event === event], ["high tide", 1, true]);
});
