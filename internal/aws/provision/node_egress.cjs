// Hands HTTPS requests for the hosts that the operator selected to Tenka. The
// Lambda runtime of the AWS Emulator reaches no other host
// (docs/aws-service-routing.md). Tenka checks each request again, because this
// file runs with the function's own rights.
"use strict";

const crypto = require("node:crypto");
const https = require("node:https");

const runtime = globalThis.__lambdaRuntime;
const {AWS_REGION: region, AWS_ACCESS_KEY_ID: accessKey} = process.env;
const later = globalThis.setTimeout;
const bodyLimit = 6 << 20;
const messageLimit = 1_000_000; // SQS accepts 1 MiB. Larger bodies go through S3.
const patience = 60_000;
const marker = "x-tenka-answer";
const random = () => crypto.randomBytes(16).toString("hex");

// The runtime signs these calls with the function's role. It allows 256 calls
// in one invocation, and the function's own AWS SDK shares that number.
const call = (service, operation, input) => {
  const {outcome, status, body, detail} = JSON.parse(runtime.awsCall(service, operation, region, JSON.stringify(input)));
  if (outcome !== "answered") throw new Error(detail || `cannot call ${operation}`);
  return status === 200 ? JSON.parse(body) : undefined;
};

// Only this environment of the function can read its queue of replies.
const environment = random();
let channel;
const connect = () => channel ??= (({Account, UserId}) => {
  const queue = `https://sqs.${region}.amazonaws.com/${Account}/tenka-egress`;
  const reader = crypto.createHash("sha256").update(`${UserId}/${environment}`).digest("hex").slice(0, 32);
  return {Bucket: `tenka-egress-${Account}-${region}`, folder: UserId, requests: queue, replies: `${queue}-${reader}`};
})(call("sts", "GetCallerIdentity", {}));
const read = Key => call("s3", "GetObject", {Bucket: connect().Bucket, Key})?.Body;

let hosts = [], checked = 0;
const served = url => {
  if (url.protocol !== "https:" || url.port !== "") return false;
  if (Date.now() - checked > 60_000) {
    try {
      const list = read("hosts.json");
      hosts = list ? JSON.parse(Buffer.from(list, "base64").toString()) : [];
      checked = Date.now();
    } catch {
      // The next request asks again.
    }
  }
  // "*" stands for every other public name, except those that end like a name with "!".
  return hosts.includes(url.hostname) || hosts.includes("*") && /\.[a-z][a-z0-9-]*$/.test(url.hostname) &&
    !hosts.some(name => name[0] === "!" && url.hostname.endsWith(name.slice(1)));
};

const refuse = detail => ({refused: "failed", detail: `TenkaCloud Simulator: ${detail}`});

// One loop waits for the replies to all requests. A long poll needs one call
// and no CPU time, but holds the event loop. Its steps start at one second, so
// that timers still run, and grow, so that a slow host does not use up the calls.
const pending = new Map();
let waiting = false, active = 0;
// Returns false before Tenka creates the queue, which it does for the first reply.
function receive(WaitTimeSeconds) {
  const batch = call("sqs", "ReceiveMessage", {QueueUrl: connect().replies, MaxNumberOfMessages: 10, WaitTimeSeconds});
  for (const {Body} of batch?.Messages ?? []) {
    const {id, stored, ...answer} = JSON.parse(Body);
    const request = pending.get(id);
    if (!request) continue;
    active = Date.now();
    const body = stored ? read(`${connect().folder}/${id}/response`) : answer.body ?? "";
    pending.delete(id); // Only now: a read that throws refuses every pending request.
    request.settle(body === undefined ? refuse("cannot read the response body") : {...answer, body});
  }
  return batch !== undefined;
}
async function wait() {
  if (waiting) return;
  waiting = true;
  for (let delay = 0; pending.size > 0;) {
    await new Promise(resolve => later(resolve, delay));
    for (const [id, {stopped, end, settle}] of pending) {
      if (stopped() || Date.now() > end) {
        pending.delete(id);
        settle(stopped() ? refuse("the function stopped waiting") : {refused: "timed_out", detail: "TenkaCloud Simulator did not answer within 60 seconds"});
      }
    }
    if (pending.size === 0) break;
    try {
      delay = receive(Math.min(5, 1 + Math.floor((Date.now() - active) / 5_000))) ? 0 : Math.min(5_000, delay * 2 || 10);
    } catch (error) {
      for (const {settle} of pending.values()) settle(refuse(error.message));
      pending.clear();
    }
  }
  waiting = false;
}

// Returns an answer in the form of the runtime's own httpSend.
const exchange = (...request) => send(...request).catch(error => refuse(error.message));
async function send(url, method, headers, body, stopped) {
  if (new URL(url).hostname.endsWith(".amazonaws.com")) {
    const signature = headers.find(([name]) => name.toLowerCase() === "authorization")?.[1] ?? "";
    if (!signature.includes(`Credential=${accessKey}/`)) return refuse("this service accepts only the credentials of the function's own role");
    headers = headers.filter(([name]) => ["content-type", "x-amz-target"].includes(name.toLowerCase()));
  }
  const id = post(url, method, headers, body);
  if (id.refused) return id;
  return new Promise(settle => {
    pending.set(id, {stopped, end: active + patience, settle});
    wait();
  });
}

// Hands a request to Tenka and returns its ID, or a refusal.
function post(url, method, headers, body) {
  if (body.length > bodyLimit) return refuse("a request body can have at most 6 MiB");
  const {Bucket, folder, requests} = connect();
  const id = random();
  const request = {id, environment, method, url, headers, body: body.toString("base64")};
  if (request.body.length > messageLimit / 2) {
    if (!call("s3", "PutObject", {Bucket, Key: `${folder}/${id}/request`, Body: request.body})) return refuse("the request body was not accepted");
    Object.assign(request, {body: "", stored: true});
  }
  if (!call("sqs", "SendMessage", {QueueUrl: requests, MessageBody: JSON.stringify(request)})) return refuse("the request was not accepted. Its headers may be too large");
  active = Date.now();
  return id;
}

// https.request sends synchronously when a request ends. Hold the request back
// until its answer is here, so that timers and other requests keep running.
// fetch sends its requests this way too.
const answers = new Map();
globalThis.__lambdaRuntime = {...runtime, awsCall: repeatCall, httpSend(method, url, headers, body) {
  const id = JSON.parse(headers).find(([name]) => name === marker)?.[1];
  if (!answers.has(id)) return runtime.httpSend(method, url, headers, body);
  const answer = answers.get(id);
  answers.delete(id);
  return JSON.stringify(answer);
}};

// The emulator owns these services, but cannot evaluate every condition in the
// policies of a role. Tenka gets a request only after such a refusal.
const evaluated = /^monitoring\.[a-z0-9-]+\.amazonaws\.com$/;
const lacking = /is not authorized to perform: ([a-z0-9-]+:[A-Za-z0-9]+) because no identity-based policy allows the \1 action/;
async function repeat(url, method, headers, body, stopped) {
  const first = JSON.parse(runtime.httpSend(method, url, JSON.stringify(headers), body.toString("base64")));
  if (![400, 403].includes(first.status) || !lacking.test(Buffer.from(first.body, "base64").toString())) return first;
  const second = await exchange(url, method, headers, body, stopped);
  return second.refused ? first : second;
}

// The clients of the runtime's own AWS SDK take their answers from awsCall, which
// returns at once. The function therefore waits here, and its timers do too. A
// client with its own credentials or endpoint does not act as the role.
function repeatCall(service, operation, area, text, credentials, endpoint) {
  const first = runtime.awsCall(service, operation, area, text, credentials, endpoint);
  if (service !== "cloudwatch" || credentials || endpoint) return first;
  try {
    const refusal = JSON.parse(first), url = `https://monitoring.${area}.amazonaws.com/`;
    if (![400, 403].includes(refusal.status) || !lacking.test(refusal.body) || !served(new URL(url))) return first;
    const id = post(url, "POST", [["content-type", "application/x-amz-json-1.0"], ["x-amz-target", `GraniteServiceVersion20100801.${operation}`]], Buffer.from(text));
    if (id.refused) return first;
    let second;
    const end = Date.now() + 10_000;
    pending.set(id, {stopped: () => false, end, settle: answer => { second = answer; }});
    for (let pause = 10; !second && Date.now() < end;) {
      if (receive(1)) continue;
      for (const until = Date.now() + pause; Date.now() < until;); // Nothing else waits without the event loop.
      pause = Math.min(500, pause * 2);
    }
    pending.delete(id);
    if (second?.status !== 200) return first;
    return JSON.stringify({...refusal, status: 200, body: Buffer.from(second.body, "base64").toString() || "{}"});
  } catch {
    return first; // The function sees why the emulator refused the request.
  }
}

const {prototype} = https.ClientRequest;
const {end} = prototype;
prototype.end = function (chunk, encoding, callback) {
  const url = `${this.protocol}//${this.host}${this.port ? `:${this.port}` : ""}${this.path}`;
  if (this._ended || !URL.canParse(url) || !served(new URL(url))) return end.call(this, chunk, encoding, callback);
  const done = [chunk, encoding, callback].find(value => typeof value === "function");
  if (chunk !== undefined && chunk !== null && chunk !== done) this.write(chunk, typeof encoding === "string" ? encoding : undefined);
  this._ended = this.writableEnded = true;
  const headers = Object.entries(this.getHeaders()).flatMap(([name, value]) => [value].flat().map(one => [name, String(one)]));
  const ask = evaluated.test(this.host) ? repeat : exchange;
  ask(url, this.method, headers, Buffer.concat(this._chunks), () => this.destroyed).then(answer => {
    const id = random();
    answers.set(id, answer);
    this._ended = false;
    this.setHeader(marker, id);
    end.call(this, done);
  });
  return this;
};
