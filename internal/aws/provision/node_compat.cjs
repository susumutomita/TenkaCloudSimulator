// Adds what the Lambda runtime of the AWS Emulator lacks: Node.js APIs, the token
// endpoints of user pool domains, and function URLs for forwarded requests of a
// browser. Tenka loads this file before a function's own code
// (docs/aws-service-routing.md).
// Each part leaves an API that the runtime already has, so that a newer
// emulator replaces this file step by step.
"use strict";

const crypto = require("node:crypto");

const set = (owner, name, value) => Object.defineProperty(owner, name, {value, writable: true, configurable: true});
const add = (owner, name, value) => {
  if (owner[name] === undefined) set(owner, name, value);
};

const invalid = (name, kind) => Object.assign(new TypeError(`The "${name}" argument must be ${kind}`), {code: "ERR_INVALID_ARG_TYPE"});

// A bundled AWS SDK adds its invocation state to this object. The emulator
// freezes the object, and may set it after this file runs.
const extensible = value => typeof value !== "object" || value === null || Object.isExtensible(value) ? value : {...value};
let lambda = extensible(globalThis.awslambda);
Object.defineProperty(globalThis, "awslambda", {
  configurable: true, enumerable: true, get: () => lambda, set: value => { lambda = extensible(value); },
});

add(AbortSignal, "abort", reason => {
  const controller = new AbortController();
  controller.abort(reason);
  return controller.signal;
});

// Without a native `any`, a timeout has to abort through a controller too.
(AbortSignal.any === undefined ? set : add)(AbortSignal, "timeout", milliseconds => {
  if (typeof milliseconds !== "number") throw invalid("delay", "of type number");
  if (!Number.isInteger(milliseconds) || milliseconds < 0 || milliseconds > 2 ** 32 - 1) {
    throw new RangeError(`The value of "delay" is out of range. Received ${milliseconds}`);
  }
  const controller = new AbortController();
  const expire = () => controller.abort(new DOMException("The operation was aborted due to timeout", "TimeoutError"));
  setTimeout(expire, milliseconds).unref?.();
  return controller.signal;
});

// Signals that follow others have the order of the DOM standard: they are
// aborted, with the reason of the first source, before a listener of that
// source runs, and their own listeners run after those of the source.
const followers = new WeakMap(); // The signals that follow a signal.
const origins = new WeakMap(); // The signals that such a signal follows.
const {abort} = AbortController.prototype;
const follow = sources => {
  const controller = new AbortController();
  const {signal} = controller;
  const origin = new Set(sources.flatMap(source => origins.get(source) ?? source));
  const listeners = new Map();
  const follower = {
    settle(reason) {
      for (const [source, listener] of listeners) {
        followers.get(source).delete(follower);
        source.removeEventListener("abort", listener);
      }
      const values = {aborted: true, reason, throwIfAborted: () => { throw reason; }};
      for (const [name, value] of Object.entries(values)) Object.defineProperty(signal, name, {value, configurable: true});
    },
    fire(reason) {
      for (const name of ["aborted", "reason", "throwIfAborted"]) delete signal[name];
      abort.call(controller, reason);
    },
  };
  for (const source of origin) {
    if (!followers.has(source)) followers.set(source, new Set());
    followers.get(source).add(follower);
    // A signal that the runtime aborts without a controller still has its event.
    listeners.set(source, () => { follower.settle(source.reason); follower.fire(source.reason); });
    source.addEventListener("abort", listeners.get(source));
  }
  origins.set(signal, [...origin]);
  return signal;
};

if (AbortSignal.any === undefined) {
  AbortController.prototype.abort = function (reason = new DOMException("This operation was aborted", "AbortError")) {
    const reached = this.signal.aborted ? [] : [...followers.get(this.signal) ?? []];
    for (const follower of reached) follower.settle(reason);
    try {
      abort.call(this, reason);
    } finally {
      for (const follower of reached) follower.fire(reason);
    }
  };
}
add(AbortSignal, "any", signals => {
  if (typeof signals?.[Symbol.iterator] !== "function") throw invalid("signals", "a sequence");
  const sources = [...signals];
  if (!sources.every(source => source instanceof AbortSignal)) throw invalid("signals", "a sequence of AbortSignal");
  const aborted = sources.find(source => source.aborted);
  return aborted ? AbortSignal.abort(aborted.reason) : follow(sources);
});

// Only an address that is no URL gives null. A value that is no text throws.
const parse = (...values) => {
  if (values.length === 0) throw Object.assign(new TypeError('The "url" argument must be specified'), {code: "ERR_MISSING_ARGS"});
  const [url, base] = values.slice(0, 2).map(value => value === undefined ? value : `${value}`);
  try {
    return new URL(url, base);
  } catch {
    return null;
  }
};
add(URL, "parse", (...values) => parse(...values));
add(URL, "canParse", (...values) => parse(...values) !== null);

// A bundled AWS SDK writes JSON requests with this method.
add(TextEncoder.prototype, "encodeInto", function (source, destination) {
  if (!(destination instanceof Uint8Array)) throw new TypeError('The "dest" argument must be an instance of Uint8Array');
  const bytes = this.encode(source.toWellFormed()); // The emulator's encoder keeps lone surrogates.
  let written = Math.min(bytes.length, destination.length);
  // Do not cut a character: step back to the first byte of the one that does not fit.
  while ((bytes[written] & 0xc0) === 0x80) written--;
  destination.set(bytes.subarray(0, written));
  let read = 0;
  for (let at = 0; at < written; at++) {
    if ((bytes[at] & 0xc0) !== 0x80) read += bytes[at] < 0xf0 ? 1 : 2; // Four bytes are a surrogate pair.
  }
  return {read, written};
});

// RSASSA-PKCS1-v1_5 signatures with an unencrypted PEM key, as in the JSON Web
// Tokens of a GitHub App. DigestInfo prefixes are from RFC 8017, section 9.2.
const digests = {
  sha256: "3031300d060960864801650304020105000420",
  sha384: "3041300d060960864801650304020205000430",
  sha512: "3051300d060960864801650304020305000440",
};
const unsupported = what => new Error(`The AWS Emulator's Lambda runtime does not support ${what}`);
const number = bytes => BigInt("0x" + (bytes.toString("hex") || "0"));

function* elements(der) {
  for (let at = 0; at < der.length;) {
    const tag = der[at];
    let length = der[at + 1];
    at += 2;
    if (length > 0x80) {
      const size = length & 0x7f;
      length = Number(number(der.subarray(at, at + size)));
      at += size;
    }
    yield {tag, value: der.subarray(at, at + length)};
    at += length;
  }
}

function rsaKey(input) {
  const pem = String(input?.key ?? input);
  const block = /-----BEGIN (RSA )?PRIVATE KEY-----([A-Za-z0-9+/=\s]+)-----END \1?PRIVATE KEY-----/.exec(pem);
  if (!block || input?.padding !== undefined || input?.passphrase !== undefined) throw unsupported("this private key");
  let fields = [...elements([...elements(Buffer.from(block[2], "base64"))][0].value)];
  if (!block[1]) {
    // PKCS #8 wraps the same structure and names the algorithm.
    if (!fields[1].value.toString("hex").startsWith("06092a864886f70d010101")) throw unsupported("this private key type");
    fields = [...elements([...elements(fields[2].value)][0].value)];
  }
  const [, n, , , p, q, dp, dq, inverse] = fields.map(field => number(field.value));
  return {size: fields[1].value.length - (fields[1].value[0] === 0 ? 1 : 0), n, p, q, dp, dq, inverse};
}

function power(base, exponent, modulus) {
  let result = 1n;
  for (base %= modulus; exponent > 0n; exponent >>= 1n) {
    if (exponent & 1n) result = result * base % modulus;
    base = base * base % modulus;
  }
  return result;
}

// The caller can change its buffer later.
function copy(data, encoding) {
  if (typeof data === "string") return Buffer.from(data, encoding);
  if (!ArrayBuffer.isView(data)) throw invalid("data", "of type string or an instance of Buffer, TypedArray, or DataView");
  return Buffer.from(new Uint8Array(data.buffer, data.byteOffset, data.byteLength));
}

function sign(algorithm, data, input) {
  if (typeof algorithm !== "string") throw invalid("algorithm", "of type string");
  const name = String(algorithm).toLowerCase().replace(/^rsa-/, "").replace("sha-", "sha");
  if (!Object.hasOwn(digests, name)) throw unsupported(`signatures with ${algorithm}`);
  const key = rsaKey(input);
  const info = Buffer.concat([Buffer.from(digests[name], "hex"), crypto.createHash(name).update(data).digest()]);
  if (key.size < info.length + 11) throw unsupported("a key this short");
  const block = number(Buffer.concat([Buffer.from([0, 1]), Buffer.alloc(key.size - info.length - 3, 0xff), Buffer.from([0]), info]));
  const low = power(block, key.dq, key.q);
  const high = (power(block, key.dp, key.p) - low % key.p + key.p) * key.inverse % key.p;
  return Buffer.from((low + high * key.q).toString(16).padStart(key.size * 2, "0"), "hex");
}

add(crypto, "sign", (algorithm, data, key, callback) => {
  if (callback !== undefined && typeof callback !== "function") throw invalid("callback", "of type function");
  const signature = sign(algorithm, copy(data), key);
  if (callback === undefined) return signature;
  setTimeout(callback, 0, null, signature);
});
add(crypto, "createSign", algorithm => {
  let parts = [];
  let ended = false;
  const state = () => {
    if (parts === undefined) throw Object.assign(new Error("Not initialised"), {code: "ERR_CRYPTO_INVALID_STATE"});
  };
  const streamed = values => {
    if (values.some(value => typeof value === "function")) throw unsupported("a callback of a signature stream");
    if (ended) throw Object.assign(new Error("write after end"), {code: "ERR_STREAM_WRITE_AFTER_END"});
  };
  return {
    update(data, encoding) {
      state();
      parts.push(copy(data, encoding));
      return this;
    },
    write(...values) {
      streamed(values);
      this.update(...values);
      return true;
    },
    end(...values) {
      if (values[0] !== undefined) {
        streamed(values);
        this.update(...values);
      }
      ended = true;
      return this;
    },
    sign(key, encoding) {
      state();
      const signature = sign(algorithm, Buffer.concat(parts), key);
      parts = undefined;
      return encoding && encoding !== "buffer" ? signature.toString(encoding) : signature;
    },
  };
});

// Node.js accepts request headers as a list, and the runtime's fetch passes
// them so. The emulator's request takes the positions for the names.
const table = headers => {
  const pairs = Array.isArray(headers[0]) ? headers : headers.flatMap((name, at) => at % 2 ? [] : [[name, headers[at + 1]]]);
  const result = Object.create(null);
  for (const [name, value] of pairs) result[name] = result[name] === undefined ? value : [result[name], value].flat();
  return result;
};
for (const client of [require("node:http"), require("node:https")]) {
  for (const name of ["request", "get"]) {
    const start = client[name];
    client[name] = function (...input) {
      const at = input.findIndex(one => Array.isArray(one?.headers));
      if (at >= 0) input[at] = {...input[at], headers: table(input[at].headers)};
      return start.apply(this, input);
    };
  }
}

// The runtime refuses the host of a user pool domain, but serves its token
// endpoints under the host of the Cognito API. Every HTTP client of a function
// ends in httpSend, and keeps the address that the function asked for.
const poolDomain = /^https:\/\/([a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)\.auth\.([a-z]{2}(?:-[a-z]+)+-[0-9])\.amazoncognito\.com(?::443)?(\/oauth2\/(?:token|revoke)(?:\?[^#]*)?)$/;
// The answer of the Cognito API to a path that names no domain.
const noDomain = ({status, body}) => {
  const text = status === 400 ? Buffer.from(body, "base64").toString() : "";
  return text.includes("SerializationException") && text.includes("x-amz-target");
};
// The runtime refuses a request to a function URL that names another site, as if a
// browser sent it. It reads only the first value, and the function gets all.
const functionURL = /^https:\/\/[a-z0-9]+\.lambda-url\.[a-z0-9-]+\.(?:on\.aws|localhost)(?::[0-9]+)?(?:[/?]|$)/;
const named = headers => {
  const list = JSON.parse(headers), own = name => list.filter(([key]) => key.toLowerCase() === name);
  const stated = own("sec-fetch-site"), sites = stated.flatMap(([, value]) => value.split(",").map(site => site.trim()));
  const accepted = ["same-origin", "none"].includes(sites[0]);
  if (stated.length ? accepted && sites.length === stated.length : !own("origin").length) return headers;
  if (!stated.length) sites.push("cross-site");
  if (!accepted) sites.unshift("none");
  return JSON.stringify([...list.filter(header => !stated.includes(header)), ...sites.map(site => ["sec-fetch-site", site])]);
};
const runtime = globalThis.__lambdaRuntime;
if (runtime) globalThis.__lambdaRuntime = {...runtime, httpSend(method, url, headers, body) {
  const first = runtime.httpSend(method, url, functionURL.test(url) ? named(headers) : headers, body);
  const found = poolDomain.exec(url);
  // A refused request reached nothing, so it can be sent again.
  if (!found || JSON.parse(first).refused !== "unknown_service") return first;
  const [, domain, region, path] = found;
  // With x-amz-target the Cognito API would take the request for one of its own.
  const kept = JSON.parse(headers).filter(([name]) => !["host", "x-amz-target"].includes(name.toLowerCase()));
  const second = runtime.httpSend(method, `https://cognito-idp.${region}.amazonaws.com/${domain}${path}`, JSON.stringify(kept), body);
  const answer = JSON.parse(second);
  return answer.refused || noDomain(answer) ? first : second;
}};

require("node:module").syncBuiltinESMExports?.();
