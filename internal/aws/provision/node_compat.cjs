// Adds what the Lambda runtime of the AWS Emulator lacks: Node.js APIs, and the
// token endpoints of user pool domains. Tenka loads this file before a
// function's own code (docs/aws-service-routing.md).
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

// Public keys, signatures and certificates. Their file takes longer to load than
// this one, so a function loads it when it uses the first of these names. A
// runtime with keys of its own could not use the keys of that file.
const keyNames = [
  "KeyObject", "createPublicKey", "createPrivateKey", "createSecretKey", "X509Certificate", "hash", "Sign", "Verify", "sign", "verify", "createSign", "createVerify",
  "generateKey", "generateKeySync", "generateKeyPair", "generateKeyPairSync", "ECDH", "createECDH", "DiffieHellman", "DiffieHellmanGroup", "createDiffieHellman",
  "createDiffieHellmanGroup", "getDiffieHellman", "diffieHellman", "encapsulate", "decapsulate", "publicEncrypt", "publicDecrypt", "privateEncrypt", "privateDecrypt",
  "scrypt", "scryptSync",
];
if (crypto.KeyObject === undefined) {
  const keys = () => require("./tenka-crypto.cjs");
  const show = (owner, name, value) => Object.defineProperty(owner, name, {value, writable: true, configurable: true, enumerable: true});
  const later = (owner, name, read) => {
    if (owner[name] !== undefined) return;
    Object.defineProperty(owner, name, {
      configurable: true, enumerable: true, set: value => { show(owner, name, value); },
      get() {
        show(owner, name, read());
        return owner[name];
      },
    });
  };
  for (const name of keyNames) later(crypto, name, () => keys().additions[name]);
  for (const owner of [globalThis, crypto.webcrypto]) later(owner, "CryptoKey", () => keys().CryptoKey);
  const {types} = require("node:util");
  for (const name of ["isKeyObject", "isCryptoKey"]) add(types, name, value => keys()[name](value));
  const constants = {RSA_PKCS1_PADDING: 1, RSA_PKCS1_PSS_PADDING: 6, RSA_PSS_SALTLEN_DIGEST: -1, RSA_PSS_SALTLEN_MAX_SIGN: -2, RSA_PSS_SALTLEN_AUTO: -2};
  for (const [name, value] of Object.entries(constants)) if (crypto.constants[name] === undefined) show(crypto.constants, name, value);
  // These functions of the runtime know the bytes of a key, but no KeyObject.
  for (const name of ["createHmac", "createCipheriv", "createDecipheriv", "hkdf", "hkdfSync"]) {
    const own = crypto[name];
    show(crypto, name, (algorithm, key, ...rest) => own(algorithm, typeof key !== "object" || ArrayBuffer.isView(key) ? key : keys().keyBytes(key), ...rest));
  }
  for (const name of ["importKey", "exportKey", "sign", "verify", "generateKey"]) {
    const own = crypto.subtle[name].bind(crypto.subtle);
    show(crypto.subtle, name, async (...values) => keys().subtle[name](own, ...values));
  }
}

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
const runtime = globalThis.__lambdaRuntime;
if (runtime) globalThis.__lambdaRuntime = {...runtime, httpSend(method, url, headers, body) {
  const first = runtime.httpSend(method, url, headers, body);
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
