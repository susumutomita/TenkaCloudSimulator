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

// Node exposes two spellings of the same unsigned integer methods.
// Leave unsupported widths absent and preserve the runtime's own aliases.
for (const operation of ["read", "write"]) {
  for (const suffix of ["UInt8", "UInt16LE", "UInt16BE", "UInt32LE", "UInt32BE", "UIntLE", "UIntBE", "BigUInt64LE", "BigUInt64BE"]) {
    const method = Buffer.prototype[operation + suffix];
    if (typeof method === "function") add(Buffer.prototype, operation + suffix.replace("UInt", "Uint"), method);
  }
}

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
    throw Object.assign(new RangeError(`The value of "delay" is out of range. Received ${milliseconds}`), {code: "ERR_OUT_OF_RANGE"});
  }
  const controller = new AbortController();
  const expire = () => controller.abort(new DOMException("The operation was aborted due to timeout", "TimeoutError"));
  setTimeout(expire, milliseconds).unref?.();
  return controller.signal;
});

// A combined signal is aborted when one of its sources has aborted = true, and
// it has the reason of the source that aborted first. Its state is kept here.
// The accessors are added while the signal is new, so nothing that a function
// does to the signal later can interrupt the abort of a source. As in the DOM
// standard, it is aborted before a listener of that source runs, and its own
// listeners run after those of a source that a controller aborts.
//
// Who keeps whom alive: a combined signal keeps its sources until it has
// aborted, to read which one did. A source keeps a combined signal only while that one has an abort
// listener and has not aborted. The registry holds both weakly, so this layer
// keeps neither once nothing else refers to them. A timeout of this layer stays
// until it expires: a weak timer would drop one that somebody listens to past
// the methods that the layer sees.
const combined = new WeakMap(); // The state of a combined signal.
const followed = new WeakMap(); // What follows a signal.
const {abort} = AbortController.prototype;
const {throwIfAborted} = AbortSignal.prototype;
const {addAbortListener} = require("node:events"); // Its listeners cannot be stopped.
const Ref = globalThis.WeakRef ?? class { constructor(value) { this.value = value; } deref() { return this.value; } };
const collected = globalThis.FinalizationRegistry && new FinalizationRegistry(({source, ref}) => {
  const alive = source.deref();
  if (alive) forget(alive, ref);
});

function listen(source, listener) {
  if (!addAbortListener) {
    source.addEventListener("abort", listener);
    return () => source.removeEventListener("abort", listener);
  }
  const disposable = addAbortListener(source, listener);
  return () => disposable[Symbol.dispose ?? Symbol.for("nodejs.dispose")]();
}

const states = record => [...record.refs].map(ref => combined.get(ref.deref())).filter(Boolean);

// A source that the runtime aborted has its state before anybody is told.
function check(state) {
  if (!state.done) {
    const first = state.sources.find(source => source.aborted);
    if (first) Object.assign(state, {done: true, reason: first.reason});
  }
  return state.done;
}

function follow(source, ref, signal) {
  let record = followed.get(source);
  if (!record) {
    // Signals are held weakly, and strongly only while they have a listener.
    record = {refs: new Set(), held: new Set()};
    const heard = () => {
      // An event of this name does not abort a signal.
      if (!source.aborted) return void queueMicrotask(() => {
        if (followed.get(source) !== record) return;
        record.stop();
        record.stop = listen(source, heard);
      });
      for (const state of states(record)) if (check(state) && !state.claimed) fire(state);
    };
    record.stop = listen(source, heard);
    followed.set(source, record);
  }
  record.refs.add(ref);
  collected?.register(signal, {source: new Ref(source), ref}, ref);
}

function forget(source, ref) {
  const record = followed.get(source);
  if (!record?.refs.delete(ref) || record.refs.size > 0) return;
  record.stop();
  followed.delete(source);
}

function fire(state) {
  if (state.fired) return;
  state.fired = true; // The signal now reads what its controller sets.
  const signal = state.controller.signal;
  for (const source of state.sources) {
    followed.get(source)?.held.delete(signal);
    forget(source, state.ref);
  }
  state.sources = []; // It has its reason, so it keeps no source alive.
  collected?.unregister(state.ref);
  state.listeners.clear(); // It aborts only once, so they keep nothing alive.
  abort.call(state.controller, state.reason);
}

// Replaces a property of a new signal. The runtime can keep it in the signal
// itself or in its prototype. It stays as writable as it was.
function shadow(signal, name, read, written) {
  let owner = signal;
  while (!Object.getOwnPropertyDescriptor(owner, name)) owner = Object.getPrototypeOf(owner);
  const found = Object.getOwnPropertyDescriptor(owner, name);
  let stored = found.value;
  const original = found.get ? () => found.get.call(signal) : () => stored;
  const write = value => {
    if (found.set) found.set.call(signal, value);
    else stored = value;
    written?.(value);
  };
  Object.defineProperty(signal, name, {
    configurable: true,
    enumerable: owner === signal && found.enumerable,
    get: () => read(original),
    set: found.set || found.writable ? write : undefined,
  });
}

// Whether a signal has aborted and its controller has not set it yet.
const pending = state => !state.fired && check(state);

// The one method of all combined signals, so it is the same at each read.
function throwPending() {
  const state = combined.get(this);
  if (state && pending(state)) throw state.reason;
  return throwIfAborted.call(this);
}

function combine(sources) {
  const controller = new AbortController();
  const {signal} = controller;
  const state = {controller, ref: new Ref(signal), listeners: new Map(), sources: [...new Set(sources.flatMap(source => combined.get(source)?.sources ?? source))]};
  combined.set(signal, state);
  shadow(signal, "aborted", original => pending(state) || original());
  shadow(signal, "reason", original => pending(state) ? state.reason : original());
  Object.defineProperty(signal, "throwIfAborted", {configurable: true, writable: true, value: throwPending});

  const {listeners} = state; // Each listener with its capture flags.
  const hold = () => {
    for (const source of state.sources) {
      followed.get(source)?.held[listeners.size > 0 ? "add" : "delete"](signal);
    }
  };
  const note = (type, listener, options, added) => {
    // The runtime adds no listener whose own signal has aborted.
    if (`${type}` !== "abort" || !listener || (added && options?.signal?.aborted)) return;
    const flags = listeners.get(listener) ?? new Set();
    flags[added ? "add" : "delete"](Boolean(typeof options === "boolean" ? options : options?.capture));
    if (flags.size > 0) listeners.set(listener, flags);
    else listeners.delete(listener);
    hold();
  };
  for (const [name, added] of [["addEventListener", true], ["removeEventListener", false]]) {
    const method = signal[name];
    Object.defineProperty(signal, name, {configurable: true, writable: true, value(type, listener, options) {
      Reflect.apply(method, this, [type, listener, options]);
      note(type, listener, options, added);
    }});
  }
  if ("onabort" in signal) {
    shadow(signal, "onabort", original => original(), value => note("abort", "onabort", undefined, typeof value === "function"));
  }

  for (const source of state.sources) follow(source, state.ref, signal);
  return signal;
}

if (AbortSignal.any === undefined) {
  AbortController.prototype.abort = function (reason = new DOMException("This operation was aborted", "AbortError")) {
    const reached = [];
    const record = !this.signal.aborted && followed.get(this.signal);
    for (const state of record ? states(record) : []) {
      if (check(state)) continue; // Another source aborted first.
      Object.assign(state, {done: true, claimed: true, reason});
      reached.push(state);
    }
    try {
      abort.call(this, reason);
    } finally {
      for (const state of reached) fire(state);
    }
  };
}
add(AbortSignal, "any", signals => {
  const method = Object(signals) === signals ? signals[Symbol.iterator] : undefined;
  if (typeof method !== "function") throw invalid("signals", "a sequence");
  const sources = [];
  // `next` and each item are read once, as the standard says. Like Node.js, the
  // first item that is no signal ends the reading, and the iterator stays open.
  const iterator = Reflect.apply(method, signals, []);
  const next = Object(iterator) === iterator ? iterator.next : undefined;
  for (;;) {
    const step = typeof next === "function" ? Reflect.apply(next, iterator, []) : undefined;
    if (Object(step) !== step) throw invalid("signals", "a sequence of AbortSignal");
    if (step.done) break;
    const item = step.value;
    if (!(item instanceof AbortSignal)) throw invalid("signals", "a sequence of AbortSignal");
    sources.push(item);
  }
  const aborted = sources.find(source => source.aborted);
  return aborted ? AbortSignal.abort(aborted.reason) : combine(sources);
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

// The type of a typed array, also of one from another realm.
const typedArray = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(Uint8Array.prototype), Symbol.toStringTag).get;

// A bundled AWS SDK writes JSON requests with this method.
add(TextEncoder.prototype, "encodeInto", function (source, destination) {
  if (typeof source !== "string") throw invalid("src", "of type string");
  if (typedArray.call(destination) !== "Uint8Array") throw invalid("dest", "an instance of Uint8Array");
  const bytes = this.encode(source.toWellFormed()); // The emulator's encoder keeps lone surrogates.
  let written = Math.min(bytes.length, destination.length);
  // Do not cut a character: step back to the first byte of the one that does not fit.
  while ((bytes[written] & 0xc0) === 0x80) written--;
  // The emulator refuses `set` on a view whose buffer is detached or too short, even of nothing.
  if (written > 0) destination.set(bytes.subarray(0, written));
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
  const ownKeys = new WeakSet(); // The runtime has a class for its keys, but does not show it.
  add(types, "isKeyObject", value => keys().isKeyObject(value));
  add(types, "isCryptoKey", value => ownKeys.has(value) || keys().isCryptoKey(value));
  const constants = {RSA_PKCS1_PADDING: 1, RSA_PKCS1_PSS_PADDING: 6, RSA_PSS_SALTLEN_DIGEST: -1, RSA_PSS_SALTLEN_MAX_SIGN: -2, RSA_PSS_SALTLEN_AUTO: -2};
  for (const [name, value] of Object.entries(constants)) if (crypto.constants[name] === undefined) show(crypto.constants, name, value);
  // These functions of the runtime know the bytes of a key, but no KeyObject.
  for (const name of ["createHmac", "createCipheriv", "createDecipheriv", "hkdf", "hkdfSync"]) {
    const own = crypto[name];
    show(crypto, name, (algorithm, key, ...rest) => own(algorithm, typeof key !== "object" || ArrayBuffer.isView(key) ? key : keys().keyBytes(key), ...rest));
  }
  for (const name of ["importKey", "exportKey", "sign", "verify", "generateKey"]) {
    const own = crypto.subtle[name].bind(crypto.subtle);
    show(crypto.subtle, name, async (...values) => {
      const result = await keys().subtle[name](own, ...values);
      const made = {importKey: () => [result], generateKey: () => result.publicKey ? [result.publicKey, result.privateKey] : [result]}[name]?.() ?? [];
      for (const key of made) ownKeys.add(key);
      return result;
    });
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

// The runtime's own document client refuses a request with an undefined member. The
// AWS SDK leaves such a member out, but not an undefined value inside an item.
const items = ["Item", "Key", "Keys", "ExpressionAttributeValues", "ExclusiveStartKey", "Parameters"];
const stated = value => {
  if (Array.isArray(value)) return value.map(stated);
  if (value === null || typeof value !== "object") return value;
  // Older parameters also hold values, such as a set, bytes or a number of the client.
  const kind = Object.getPrototypeOf(value);
  if (kind !== null && Object.getPrototypeOf(kind) !== null) return value;
  return Object.fromEntries(Object.entries(value).filter(([, held]) => held !== undefined).map(([name, held]) => [name, items.includes(name) ? held : stated(held)]));
};
let documents;
try {
  documents = require("@aws-sdk/lib-dynamodb").DynamoDBDocumentClient?.prototype;
} catch {
  // This runtime has no document client.
}
if (documents) {
  const {send} = documents;
  documents.send = function (command, ...rest) {
    // Only the commands of the runtime's own client have this mark.
    return send.call(this, command?.documentCommand === true ? {...command, input: stated(command.input)} : command, ...rest);
  };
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
// Newer versions give each function URL a port of 127.0.0.1, with or without a path.
const functionURL = /^https:\/\/(?:[a-z0-9]+\.lambda-url\.[a-z0-9-]+\.(?:on\.aws|localhost)(?::[0-9]+)?|(?:127\.0\.0\.1|localhost):[0-9]+)(?:[/?]|$)/;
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
