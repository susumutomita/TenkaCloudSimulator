// Adds Node.js APIs that the Lambda runtime of the AWS Emulator lacks. Tenka
// loads this file before a function's own code (docs/aws-service-routing.md).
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

// RSASSA-PKCS1-v1_5 signatures with an unencrypted PEM key, as in the JSON Web
// Tokens of a GitHub App. DigestInfo prefixes are from RFC 8017, section 9.2.
const digests = {
  sha256: "3031300d060960864801650304020105000420",
  sha384: "3041300d060960864801650304020205000430",
  sha512: "3051300d060960864801650304020305000440",
};
const unsupported = what => new Error(`The AWS Emulator's Lambda runtime does not support ${what}`);
// The names of a digest that the layer takes, in any case.
const names = new Map(Object.keys(digests).flatMap(hash => [hash, `rsa-${hash}`, hash.replace("sha", "sha-")].map(name => [name, hash])));
function digest(algorithm) {
  if (typeof algorithm !== "string") throw invalid("algorithm", "of type string");
  const hash = names.get(algorithm.toLowerCase());
  if (!hash) throw unsupported(`signatures with ${algorithm}`);
  return hash;
}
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

// What the layer takes as a key. It refuses everything else by name, also what
// Node.js signs with. So no property of a key is ignored without a word.
// A key is a text, the bytes of a Buffer or Uint8Array without other
// properties, or a plain object with these own properties. An option that has no
// entry in `keyOptions` must be undefined.
const keyOptions = {format: value => value === "pem", type: value => value === "pkcs1" || value === "pkcs8", padding: value => value === 1};
const keyNames = new Set(["key", "format", "type", "passphrase", "encoding", "padding", "saltLength", "dsaEncoding", "context"]);
const refusedKey = (code, what = "this private key") => Object.assign(unsupported(what), {code});

function keyText(value) {
  if (typeof value === "string") return value;
  // The only own properties of such bytes are their indices.
  if (![Buffer.prototype, Uint8Array.prototype].includes(Object.getPrototypeOf(value)) ||
      !Reflect.ownKeys(value).every(key => typeof key === "string" && /^(0|[1-9]\d*)$/.test(key))) throw refusedKey("ERR_INVALID_ARG_VALUE");
  return copy(value).toString("latin1");
}

function pemText(input) {
  if (input === undefined || input === null) throw refusedKey("ERR_CRYPTO_SIGN_KEY_REQUIRED");
  if (typeof input === "string" || ArrayBuffer.isView(input)) return keyText(input);
  const {key} = input;
  if (typeof key !== "string" && !ArrayBuffer.isView(key)) throw refusedKey("ERR_INVALID_ARG_TYPE");
  if (![Object.prototype, null].includes(Object.getPrototypeOf(input))) throw refusedKey("ERR_INVALID_ARG_VALUE");
  for (const name of Reflect.ownKeys(input)) {
    const {value, get, set} = Object.getOwnPropertyDescriptor(input, name);
    if (!get && !set && keyNames.has(name) && (name === "key" || value === undefined || keyOptions[name]?.(value))) continue;
    throw refusedKey("ERR_INVALID_ARG_VALUE", `the option ${String(name)} of this private key`);
  }
  return keyText(key);
}

// One PEM block. Its BEGIN and END line each have a line of their own and the
// same label. Only base64 lines are between them, and only empty lines around.
const pemBlock = /^(?:\r?\n)*-----BEGIN ((?:RSA )?PRIVATE KEY)-----\r?\n((?:[A-Za-z0-9+/]+\r?\n)*(?:[A-Za-z0-9+/]+={0,2}|={1,2})\r?\n)-----END \1-----(?:\r?\n)*$/;

function rsaKey(input) {
  const block = pemBlock.exec(pemText(input));
  const base64 = block?.[2].replace(/\r?\n/g, "");
  if (!block || base64.length % 4) throw unsupported("this private key");
  let fields = [...elements([...elements(Buffer.from(base64, "base64"))][0].value)];
  if (block[1] === "PRIVATE KEY") {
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

// Reads a text as Node.js does. The emulator reads lone surrogates, "ascii" and
// text after a base64 "=" otherwise, so it gets a text that it reads the same.
function decode(text, encoding) {
  const name = Buffer.isEncoding(encoding) ? encoding.toLowerCase() : "utf8"; // Node.js reads an unknown one as UTF-8.
  if (name === "utf8" || name === "utf-8") return Buffer.from(text.toWellFormed(), name);
  if (name === "ascii") return Buffer.from(text, "latin1");
  if (name.startsWith("base64")) return Buffer.from(text.split("=")[0], name);
  return Buffer.from(text, name);
}

// The caller can change its buffer later.
function copy(data, encoding) {
  if (typeof data === "string") return decode(data, encoding);
  if (!ArrayBuffer.isView(data)) throw invalid("data", "of type string or an instance of Buffer, TypedArray, or DataView");
  return Buffer.from(new Uint8Array(data.buffer, data.byteOffset, data.byteLength));
}

function sign(name, data, input) {
  const key = rsaKey(input);
  const info = Buffer.concat([Buffer.from(digests[name], "hex"), crypto.createHash(name).update(data).digest()]);
  if (key.size < info.length + 11) throw unsupported("a key this short");
  const block = number(Buffer.concat([Buffer.from([0, 1]), Buffer.alloc(key.size - info.length - 3, 0xff), Buffer.from([0]), info]));
  const low = power(block, key.dq, key.q);
  const high = (power(block, key.dp, key.p) - low % key.p + key.p) * key.inverse % key.p;
  return Buffer.from((low + high * key.q).toString(16).padStart(key.size * 2, "0"), "hex");
}

const unknownEncoding = encoding => Object.assign(new TypeError(`Unknown encoding: ${encoding}`), {code: "ERR_UNKNOWN_ENCODING"});

add(crypto, "sign", (algorithm, data, key, callback) => {
  if (callback !== undefined && typeof callback !== "function") throw invalid("callback", "of type function");
  const signature = sign(digest(algorithm), copy(data), key);
  if (callback === undefined) return signature;
  setTimeout(callback, 0, null, signature);
});
add(crypto, "createSign", (algorithm, options) => {
  const name = digest(algorithm);
  // A stream option can change the signature, so the layer takes none.
  if (options !== undefined) throw unsupported("options of crypto.createSign");
  let parts = [];
  let ended = false;
  const state = () => {
    if (parts === undefined) throw Object.assign(new Error("Not initialised"), {code: "ERR_CRYPTO_INVALID_STATE"});
  };
  const take = (data, encoding) => {
    state();
    parts.push(copy(data, encoding));
  };
  // What `write` and `end` do with a chunk, apart from `update`.
  const push = (values, last) => {
    if (values.some(value => typeof value === "function")) throw unsupported("a callback of a signature stream");
    const [data, encoding] = values;
    if (last && (data === undefined || data === null)) return; // `end` needs no chunk.
    if (ended) throw Object.assign(new Error("write after end"), {code: "ERR_STREAM_WRITE_AFTER_END"});
    const chosen = encoding || "utf8";
    // "buffer" names the encoding of bytes, not of a text.
    if (!Buffer.isEncoding(chosen) && (chosen !== "buffer" || typeof data === "string")) throw unknownEncoding(chosen);
    if (data === null) throw Object.assign(new TypeError("May not write null values to stream"), {code: "ERR_STREAM_NULL_VALUES"});
    take(data, chosen);
  };
  return {
    update(data, encoding) {
      // Only `update` refuses half a byte. A stream drops it, like Node.js.
      if (typeof data === "string" && data.length % 2 && `${encoding}`.toLowerCase() === "hex") {
        throw Object.assign(new TypeError(`The argument 'encoding' is invalid for data of length ${data.length}`), {code: "ERR_INVALID_ARG_VALUE"});
      }
      take(data, encoding);
      return this;
    },
    write(...values) {
      push(values);
      return true;
    },
    end(...values) {
      push(values, true);
      ended = true;
      return this;
    },
    sign(key, encoding) {
      state();
      const signature = sign(name, Buffer.concat(parts), key);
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

require("node:module").syncBuiltinESMExports?.();
