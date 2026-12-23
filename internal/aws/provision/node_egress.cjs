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
// The stand-in for a container image calls this host. It waits for up to 15
// minutes and does nothing else, so it needs few calls and no timers. Its
// request has the largest event of a function and what belongs to the event.
const isImage = url => url.hostname === "function-images.tenka.internal";
const contextLimit = 1 << 20;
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
  return hosts.includes(url.hostname);
};

const refuse = detail => ({refused: "failed", detail: `TenkaCloud Simulator: ${detail}`});

// One loop waits for the replies to all requests. A long poll needs one call
// and no CPU time, but holds the event loop. Its steps start at one second, so
// that timers still run, and grow, so that a slow host does not use up the calls.
const pending = new Map();
let waiting = false, active = 0;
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
      const WaitTimeSeconds = Math.min(5, 1 + Math.floor((Date.now() - active) / 5_000));
      const batch = call("sqs", "ReceiveMessage", {QueueUrl: connect().replies, MaxNumberOfMessages: 10, WaitTimeSeconds});
      delay = batch ? 0 : Math.min(5_000, delay * 2 || 10); // Tenka creates the queue for the first reply.
      for (const {Body} of batch?.Messages ?? []) {
        const {id, stored, ...answer} = JSON.parse(Body);
        const request = pending.get(id);
        if (!request) continue;
        active = Date.now();
        const body = stored ? read(`${connect().folder}/${id}/response`) : answer.body ?? "";
        pending.delete(id); // Only now: a read that throws refuses every pending request.
        request.settle(body === undefined ? refuse("cannot read the response body") : {...answer, body});
      }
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
  const image = isImage(new URL(url));
  if (new URL(url).hostname.endsWith(".amazonaws.com")) {
    const signature = headers.find(([name]) => name.toLowerCase() === "authorization")?.[1] ?? "";
    if (!signature.includes(`Credential=${accessKey}/`)) return refuse("this service accepts only the credentials of the function's own role");
    headers = headers.filter(([name]) => ["content-type", "x-amz-target"].includes(name.toLowerCase()));
  }
  if (body.length > bodyLimit + (image ? contextLimit : 0)) return refuse("a request body can have at most 6 MiB");
  const {Bucket, folder, requests} = connect();
  const id = random();
  const request = {id, environment, method, url, headers, body: body.toString("base64")};
  if (request.body.length > messageLimit / 2) {
    if (!call("s3", "PutObject", {Bucket, Key: `${folder}/${id}/request`, Body: request.body})) return refuse("the request body was not accepted");
    Object.assign(request, {body: "", stored: true});
  }
  if (!call("sqs", "SendMessage", {QueueUrl: requests, MessageBody: JSON.stringify(request)})) return refuse("the request was not accepted. Its headers may be too large");
  active = image ? 0 : Date.now();
  return new Promise(settle => {
    pending.set(id, {stopped, end: Date.now() + patience, settle});
    wait();
  });
}

// https.request sends synchronously when a request ends. Hold the request back
// until its answer is here, so that timers and other requests keep running.
const answers = new Map();
globalThis.__lambdaRuntime = {...runtime, httpSend(method, url, headers, body) {
  const id = JSON.parse(headers).find(([name]) => name === marker)?.[1];
  if (!answers.has(id)) return runtime.httpSend(method, url, headers, body);
  const answer = answers.get(id);
  answers.delete(id);
  return JSON.stringify(answer);
}};

const {prototype} = https.ClientRequest;
const {end} = prototype;
prototype.end = function (chunk, encoding, callback) {
  const url = `${this.protocol}//${this.host}${this.port ? `:${this.port}` : ""}${this.path}`;
  if (this._ended || !URL.canParse(url) || !served(new URL(url))) return end.call(this, chunk, encoding, callback);
  const done = [chunk, encoding, callback].find(value => typeof value === "function");
  if (chunk !== undefined && chunk !== null && chunk !== done) this.write(chunk, typeof encoding === "string" ? encoding : undefined);
  this._ended = this.writableEnded = true;
  const headers = Object.entries(this.getHeaders()).flatMap(([name, value]) => [value].flat().map(one => [name, String(one)]));
  exchange(url, this.method, headers, Buffer.concat(this._chunks), () => this.destroyed).then(answer => {
    const id = random();
    answers.set(id, answer);
    this._ended = false;
    this.setHeader(marker, id);
    end.call(this, done);
  });
  return this;
};

// The runtime's own fetch loses request headers, ignores the abort signal and
// follows no redirect.
const media = body => typeof body === "string" ? "text/plain;charset=UTF-8"
  : body instanceof URLSearchParams ? "application/x-www-form-urlencoded;charset=UTF-8" : undefined;
const failed = (message, code) => new TypeError("fetch failed", {cause: Object.assign(new Error(message), {code})});
const codes = {unknown_service: "ENOTFOUND", timed_out: "ETIMEDOUT"};
const runtimeFetch = globalThis.fetch;
globalThis.fetch = async function fetch(resource, init) {
  let url = URL.parse(resource?.url ?? resource);
  if (!url || !served(url)) return runtimeFetch(resource, init);
  const request = new Request(resource, init);
  const {signal, redirect} = request;
  const headers = new Headers(request.headers);
  const defaults = {accept: "*/*", "user-agent": "node", "content-type": media(init?.body)};
  for (const [name, value] of Object.entries(defaults)) if (value && !headers.has(name)) headers.set(name, value);
  headers.delete("accept-encoding"); // The answer arrives as it is.
  let {method} = request;
  let body = Buffer.from(await request.arrayBuffer());
  for (let hops = 0; ; hops++) {
    if (signal?.aborted) throw signal.reason;
    if (!served(url)) return runtimeFetch(url.href, {method, headers, redirect, ...(body.length > 0 && {body})});
    const answer = await exchange(url.href.replace(/#.*/s, ""), method, [...headers], body, () => signal?.aborted);
    if (signal?.aborted) continue;
    if (answer.refused) throw failed(answer.detail || `${url.href} addresses no service this emulator serves`, codes[answer.refused] ?? "ECONNREFUSED");
    const location = [301, 302, 303, 307, 308].includes(answer.status) && answer.headers.find(([name]) => name.toLowerCase() === "location")?.[1];
    if (!location || redirect === "manual") {
      const bytes = [101, 204, 205, 304].includes(answer.status) ? null : Buffer.from(answer.body, "base64");
      const response = new Response(bytes, {status: answer.status, statusText: answer.reason, headers: answer.headers});
      return Object.defineProperties(response, {url: {value: url.href}, redirected: {value: hops > 0}});
    }
    if (redirect === "error" || hops === 20) throw failed(redirect === "error" ? "unexpected redirect" : "redirect count exceeded");
    const next = URL.parse(location, url.href);
    if (!next) throw failed("invalid redirect URL");
    // Fetch Standard, "HTTP-redirect fetch".
    if (answer.status === 303 && !["GET", "HEAD"].includes(method) || answer.status < 303 && method === "POST") {
      [method, body] = ["GET", Buffer.alloc(0)];
      for (const name of ["encoding", "language", "location", "type", "length"]) headers.delete(`content-${name}`);
    }
    if (next.origin !== url.origin) for (const name of ["authorization", "proxy-authorization", "cookie", "host"]) headers.delete(name);
    url = next;
  }
};
