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
async function send(url, method, headers, body, stopped, judged) {
  if (new URL(url).hostname.endsWith(".amazonaws.com")) {
    const signature = headers.find(([name]) => name.toLowerCase() === "authorization")?.[1] ?? "";
    if (!signature.includes(`Credential=${accessKey}/`)) return refuse("this service accepts only the credentials of the function's own role");
    // Tenka signs the request itself, so it does not get the function's token.
    headers = headers.filter(([name]) => /^(?:content-type|content-encoding|x-amz-(?!date$|security-token$|content-sha256$).+)$/i.test(name));
  }
  const id = post(url, method, headers, body, judged);
  if (id.refused) return id;
  return new Promise(settle => {
    pending.set(id, {stopped, end: Date.now() + patience, settle});
    wait();
  });
}

// Hands a request to Tenka and returns its ID, or a refusal.
function post(url, method, headers, body, judged) {
  const image = isImage(new URL(url));
  if (body.length > bodyLimit + (image ? contextLimit : 0)) return refuse("a request body can have at most 6 MiB");
  const {Bucket, folder, requests} = connect();
  const id = random();
  const request = {id, environment, method, url, headers, body: body.toString("base64"), ...judged};
  if (request.body.length > messageLimit / 2) {
    if (!call("s3", "PutObject", {Bucket, Key: `${folder}/${id}/request`, Body: request.body})) return refuse("the request body was not accepted");
    Object.assign(request, {body: "", stored: true});
  }
  if (!call("sqs", "SendMessage", {QueueUrl: requests, MessageBody: JSON.stringify(request)})) return refuse("the request was not accepted. Its headers may be too large");
  active = image ? 0 : Date.now();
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

// The emulator owns the other services, but cannot evaluate every condition in the
// policies of a role. Tenka gets a request only after such a refusal, and decides
// from the policies whether it may send the request again. "?" in the list of
// hosts tells that Tenka does this.
const lacking = /is not authorized to perform: ([a-z0-9-]+:[A-Za-z0-9]+)(?: on resource: [^"<]*?)? because no identity-based policy allows the \1 action/;
const refused = (status, body) => [400, 403].includes(status) && lacking.test(body);
const encode = text => Buffer.from(text).toString("base64");
const decode = text => Buffer.from(text, "base64").toString();

// signed returns the Region and the service of a request that the function's own
// role signed. The emulator evaluates the policies for Amazon S3 itself.
const signed = (url, signature) => {
  const [, key, area, service] = /Credential=([^/]+)\/\d{8}\/([a-z0-9-]+)\/([a-z0-9-]+)\/aws4_request/.exec(signature) ?? [];
  return key === accessKey && service !== "s3" && url.hostname.endsWith(".amazonaws.com") && hosts.includes("?") ? `${area}/${service}` : undefined;
};

async function repeat(scope, url, method, headers, body, stopped) {
  const first = JSON.parse(runtime.httpSend(method, url, JSON.stringify(headers), body.toString("base64")));
  if (!refused(first.status, decode(first.body ?? ""))) return first;
  const type = first.headers?.find(([name]) => name.toLowerCase() === "x-amzn-errortype")?.[1] ?? "";
  const second = await exchange(url, method, headers, body, stopped, {scope, refusal: {status: first.status, type, body: first.body}});
  return second.refused ? first : second;
}

// How the runtime's own AWS SDK reaches the services with a JSON protocol, by the
// name of its client: the name in the signature and in the host, the prefix of the
// operation, the version of the protocol, and the members with binary values.
const written = {
  cloudwatch: ["monitoring", "GraniteServiceVersion20100801", "1.0"],
  "cloudwatch-logs": ["logs", "Logs_20140328", "1.1"],
  "cognito-identity-provider": ["cognito-idp", "AWSCognitoIdentityProviderService", "1.1"],
  dynamodb: ["dynamodb", "DynamoDB_20120810", "1.0", /^BS?$/],
  eventbridge: ["events", "AWSEvents", "1.1"],
  kms: ["kms", "TrentService", "1.1", /^(?:Ciphertext(?:Blob|ForRecipient)|ImportToken|Mac|Plaintext|PrivateKey(?:CiphertextBlob|Plaintext)|PublicKey|SharedSecret|Signature)$/],
  "secrets-manager": ["secretsmanager", "secretsmanager", "1.1", /^SecretBinary$/],
  sfn: ["states", "AWSStepFunctions", "1.0"],
  sqs: ["sqs", "AmazonSQS", "1.0", /^Binary(?:Value|ListValues)$/],
  ssm: ["ssm", "AmazonSSM", "1.1"],
};

// The SDK learns from the runtime where an answer has binary values and dates. A
// date is a number of seconds. CloudWatch Logs counts milliseconds and has none.
function marks(service, body) {
  const blobs = [], instants = [], binary = written[service][3];
  const look = (value, path, member) => {
    if (typeof value === "string" && binary?.test(member)) blobs.push(path);
    if (typeof value === "number" && service !== "cloudwatch-logs" && /(?:date|time|timestamps?|validto)$/i.test(member)) instants.push(path);
    if (Array.isArray(value)) value.forEach((one, i) => look(one, [...path, i], member));
    else if (value !== null && typeof value === "object") for (const [name, one] of Object.entries(value)) look(one, [...path, name], name);
  };
  look(JSON.parse(body), [], "");
  return {blobs, instants};
}

// The clients of the runtime's own AWS SDK take their answers from awsCall, which
// returns at once. The function therefore waits here, and its timers do too. A
// client with its own credentials or endpoint does not act as the role.
function repeatCall(service, operation, area, text, credentials, endpoint) {
  const first = runtime.awsCall(service, operation, area, text, credentials, endpoint);
  if (!Object.hasOwn(written, service) || credentials || endpoint) return first;
  try {
    const refusal = JSON.parse(first), [name, prefix, version] = written[service];
    const url = `https://${name}.${area}.amazonaws.com/`;
    if (!refused(refusal.status, refusal.body)) return first;
    served(new URL(url)); // reads the list of hosts
    if (!hosts.includes("?")) return first;
    const headers = [["content-type", `application/x-amz-json-${version}`], ["x-amz-target", `${prefix}.${operation}`]];
    const id = post(url, "POST", headers, Buffer.from(text), {scope: `${area}/${name}`, refusal: {status: refusal.status, type: refusal.errorType ?? "", body: encode(refusal.body)}});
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
    if (!second?.status) return first;
    const answer = decode(second.body) || "{}";
    const errorType = second.headers.find(([header]) => header === "x-amzn-errortype")?.[1] ?? null;
    return JSON.stringify({...refusal, status: second.status, body: answer, errorType, ...marks(service, answer)});
  } catch {
    return first; // The function sees why the emulator refused the request.
  }
}

const {prototype} = https.ClientRequest;
const {end} = prototype;
prototype.end = function (chunk, encoding, callback) {
  const url = `${this.protocol}//${this.host}${this.port ? `:${this.port}` : ""}${this.path}`;
  if (this._ended || !URL.canParse(url)) return end.call(this, chunk, encoding, callback);
  const headers = () => Object.entries(this.getHeaders()).flatMap(([name, value]) => [value].flat().map(one => [name, String(one)]));
  const target = new URL(url), own = served(target);
  const scope = own ? undefined : signed(target, headers().find(([name]) => name.toLowerCase() === "authorization")?.[1]);
  if (!own && !scope) return end.call(this, chunk, encoding, callback);
  const done = [chunk, encoding, callback].find(value => typeof value === "function");
  if (chunk !== undefined && chunk !== null && chunk !== done) this.write(chunk, typeof encoding === "string" ? encoding : undefined);
  this._ended = this.writableEnded = true;
  const request = [url, this.method, headers(), Buffer.concat(this._chunks), () => this.destroyed];
  (own ? exchange(...request) : repeat(scope, ...request)).then(answer => {
    const id = random();
    answers.set(id, answer);
    this._ended = false;
    this.setHeader(marker, id);
    end.call(this, done);
  });
  return this;
};
