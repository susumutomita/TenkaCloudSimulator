// Removes the APIs that the emulator lacks, loads the compatibility file and
// compares its versions with the originals of this Node.js.
import assert from "node:assert/strict";
import {getEventListeners} from "node:events";
import {createRequire} from "node:module";
import {setTimeout as sleep} from "node:timers/promises";
import test from "node:test";
import {setFlagsFromString} from "node:v8";
import {runInNewContext} from "node:vm";

const require = createRequire(import.meta.url);
const path = "../../internal/aws/provision/node_compat.cjs";
const crypto = require("node:crypto");
const native = {sign: crypto.sign, createSign: crypto.createSign, any: AbortSignal.any, timeout: AbortSignal.timeout, parse: URL.parse.bind(URL), canParse: URL.canParse, encodeInto: TextEncoder.prototype.encodeInto};
const pairs = {
  pkcs8: crypto.generateKeyPairSync("rsa", {modulusLength: 2048}),
  odd: crypto.generateKeyPairSync("rsa", {modulusLength: 1031}),
};

// The emulator's clients do not know a list of headers.
const sent = [];
for (const [scheme, client] of [["http", require("node:http")], ["https", require("node:https")]]) {
  for (const name of ["request", "get"]) client[name] = function (...input) { return sent.push([scheme, name, this, ...input]); };
}

globalThis.awslambda = Object.freeze({streamifyResponse: () => "kept"});
require(path);
const kept = crypto.createSign === native.createSign && AbortSignal.any === native.any && URL.canParse === native.canParse && TextEncoder.prototype.encodeInto === native.encodeInto;
test("leaves the APIs that the runtime has", () => assert.ok(kept));

for (const [owner, names] of [[crypto, ["sign", "createSign"]], [AbortSignal, ["any", "timeout", "abort"]], [URL, ["canParse", "parse"]], [TextEncoder.prototype, ["encodeInto"]]]) {
  for (const name of names) Object.defineProperty(owner, name, {value: undefined, writable: true, configurable: true});
}
delete require.cache[require.resolve(path)];
require(path);

test("lets a bundled SDK extend the frozen awslambda object", () => {
  globalThis.awslambda.InvokeStore = "state";
  assert.equal(globalThis.awslambda.InvokeStore, "state");
  assert.equal(globalThis.awslambda.streamifyResponse(), "kept");
  globalThis.awslambda = Object.freeze({HttpResponseStream: 1}); // The runtime may set it later.
  globalThis.awslambda.InvokeStore = "again";
  assert.deepEqual(globalThis.awslambda, {HttpResponseStream: 1, InvokeStore: "again"});
  const own = {};
  globalThis.awslambda = own;
  assert.equal(globalThis.awslambda, own);
});

// The same error, or the same result.
const outcome = call => {
  try {
    return {result: call()};
  } catch (error) {
    return {name: error.name, code: error.code};
  }
};
// Not every version of Node.js gives each of its errors a code. The layer has to
// give the code of an error that has one.
const same = (actual, expected, message) => {
  const [one, other] = [outcome(actual), outcome(expected)];
  if (other.name !== undefined && other.code === undefined) one.code = undefined;
  assert.deepEqual(one, other, message);
};

test("encodes text into a buffer like Node.js", () => {
  assert.notEqual(TextEncoder.prototype.encodeInto, native.encodeInto);
  const encoder = new TextEncoder();
  for (const text of ["", "plain", "é", "日本語", "a😀b", "\ud83d", "x\ude00y"]) {
    for (let size = 0; size < 14; size++) {
      const [actual, expected] = [new Uint8Array(size).fill(7), new Uint8Array(size).fill(7)];
      assert.deepEqual({...encoder.encodeInto(text, actual)}, {...native.encodeInto.call(encoder, text, expected)}, `${text} in ${size}`);
      assert.deepEqual(actual, expected, `${text} in ${size}`);
    }
  }
  for (const source of [undefined, 1, null, new String("hello"), {toWellFormed: () => "x"}]) {
    assert.throws(() => encoder.encodeInto(source, new Uint8Array(4)), TypeError);
    assert.throws(() => native.encodeInto.call(encoder, source, new Uint8Array(4)), TypeError);
  }
  for (const [source, destination] of [["x", []], ["x", {}], ["x", new Uint16Array(4)], ["x", new ArrayBuffer(4)], ["x", undefined], [1, new Uint8Array(4)]]) {
    same(() => encoder.encodeInto(source, destination), () => native.encodeInto.call(encoder, source, destination));
  }
  const foreign = runInNewContext("new Uint8Array(8)");
  assert.deepEqual({...encoder.encodeInto("Hi", foreign)}, {read: 2, written: 2});
  assert.deepEqual([...foreign.subarray(0, 3)], [72, 105, 0]);
});

// The emulator, unlike Node.js, refuses `set` on such a view.
test("writes nothing into a view without bytes like Node.js", () => {
  const detached = new Uint8Array(3);
  detached.buffer.transfer();
  const buffer = new ArrayBuffer(8, {maxByteLength: 8});
  const outside = new Uint8Array(buffer, 4, 4);
  buffer.resize(2);
  for (const destination of [detached, outside]) {
    destination.set = () => { throw new TypeError("ArrayBuffer is detached or resized"); };
    assert.deepEqual({...new TextEncoder().encodeInto("x", destination)}, {read: 0, written: 0});
  }
});

test("signs like Node.js", () => {
  assert.notEqual(crypto.createSign, native.createSign);
  for (const [algorithm, hash] of [["RSA-SHA256", "sha256"], ["SHA384", "sha384"], ["sha512", "sha512"]]) {
    for (const {privateKey} of Object.values(pairs)) {
      for (const type of ["pkcs1", "pkcs8"]) {
        const pem = privateKey.export({type, format: "pem"});
        const expected = native.sign(hash, Buffer.from("header.payload"), pem);
        const signer = crypto.createSign(algorithm);
        signer.update("header.").update(Buffer.from("pay")).write("load");
        signer.end();
        assert.deepEqual(signer.sign(pem), expected);
        assert.equal(crypto.createSign(algorithm).end("header.payload").sign({key: Buffer.from(pem)}, "base64url"), expected.toString("base64url"));
        assert.deepEqual(crypto.sign(algorithm, Buffer.from("header.payload"), pem), expected);
      }
    }
  }
});

test("refuses keys and algorithms that it cannot sign with", () => {
  const rsa = pairs.pkcs8.privateKey.export({type: "pkcs8", format: "pem"});
  const curve = crypto.generateKeyPairSync("ec", {namedCurve: "P-256"}).privateKey.export({type: "pkcs8", format: "pem"});
  const locked = pairs.pkcs8.privateKey.export({type: "pkcs8", format: "pem", cipher: "aes-256-cbc", passphrase: "x"});
  const short = crypto.generateKeyPairSync("rsa", {modulusLength: 512}).privateKey.export({type: "pkcs1", format: "pem"});
  for (const [algorithm, key] of [["RSA-SHA1", rsa], ["constructor", rsa], ["RSA-SHA256", curve], ["RSA-SHA256", locked], ["RSA-SHA512", short], ["RSA-SHA256", "text"],
    ["RSA-SHA256", undefined], ["RSA-SHA256", {key: rsa, padding: crypto.constants.RSA_PKCS1_PSS_PADDING}], ["RSA-SHA256", {key: rsa, passphrase: "x"}]]) {
    assert.throws(() => crypto.createSign(algorithm).update("x").sign(key), /does not support/);
  }
  assert.throws(() => crypto.sign("RSA-SHA256", Buffer.from("x"), rsa, "no function"), {name: "TypeError", code: "ERR_INVALID_ARG_TYPE"});
});

// The layer refuses some options that Node.js ignores or accepts.
test("takes only the options of a key that leave the signature as it is", () => {
  const key = pairs.pkcs8.privateKey.export({type: "pkcs8", format: "pem"});
  const both = input => [
    () => crypto.sign("sha256", "abc", input),
    () => crypto.createSign("sha256").update("abc").sign(input),
  ];
  const expected = native.sign("sha256", "abc", key);
  for (const input of [Buffer.from(key), new Uint8Array(Buffer.from(key)), {key}, {key: Buffer.from(key)},
    {key, format: "pem", type: "pkcs8", padding: 1, passphrase: undefined}, {key, type: "pkcs1"}]) {
    for (const call of both(input)) assert.deepEqual(call(), expected);
  }
  const refusedByNode = [{key, format: "der"}, {key, format: null}, {key, type: "bad"}, {key, type: "spki"}, {key, dsaEncoding: "bad"},
    {key, saltLength: "a"}, {key, padding: "a"}, {key, passphrase: 1}, Object.create({key, format: "der"}),
    new (class { key = key; get format() { return "der"; } })(), null, undefined, 1, {}, {key: 1}, {key: {key}}, [key],
    {toString: () => key}, {key: {toString: () => key}}, new String(key)];
  for (const [at, input] of refusedByNode.entries()) {
    for (const [method, call] of both(input).entries()) {
      const {code} = outcome(() => (method ? native.createSign("sha256").update("abc").sign(input) : native.sign("sha256", "abc", input)));
      assert.ok(code, `${at}`);
      assert.throws(call, {code, message: /does not support/}, `${at}`);
    }
  }
  for (const [name, value] of [["encoding", "hex"], ["dsaEncoding", "der"], ["saltLength", 32], ["passphrase", ""], ["type", "sec1"], ["padding", 6], ["foo", 1], ["constructor", 1]]) {
    for (const call of both({key, [name]: value})) assert.throws(call, new RegExp(`does not support the option ${name} of this private key`));
  }
});

// The layer states what it takes as a key. It refuses the rest, also what Node.js signs with.
test("refuses a key outside the permitted forms by name, also one that Node.js signs with", () => {
  const key = pairs.pkcs8.privateKey.export({type: "pkcs8", format: "pem"});
  const body = key.split("\n").slice(1, -2);
  const block = lines => `-----BEGIN PRIVATE KEY-----\n${lines}\n-----END PRIVATE KEY-----\n`;
  const view = (name, value, bytes = Buffer.from(key)) => Object.defineProperty(bytes, name, {value});
  const expected = native.sign("sha256", "abc", key);
  const both = input => [
    [() => native.sign("sha256", "abc", input), () => crypto.sign("sha256", "abc", input)],
    [() => native.createSign("sha256").update("abc").sign(input), () => crypto.createSign("sha256").update("abc").sign(input)],
  ];
  const taken = [key.replaceAll("\n", "\r\n"), `\n\n${key}\n`, key.trimEnd(), block(body.join("")),
    {__proto__: null, key}, {key: new Uint8Array(Buffer.from(key))}];
  for (const [at, input] of taken.entries()) {
    for (const calls of both(input)) for (const call of calls) assert.deepEqual(call(), expected, `${at}`);
  }
  const hidden = (name, value) => Object.defineProperty({key}, name, {value});
  const refused = [
    // Node.js refuses these, and the layer gives its code.
    ...["padding", "saltLength", "dsaEncoding"].flatMap(name => [view(name, "bad"), {key: view(name, "bad")}, hidden(name, "bad")]),
    hidden("format", "der"),
    // Node.js refuses these texts.
    key.replaceAll("\n", " "), key.replaceAll("\n", ""), key.replaceAll("\n", "\r"), ` ${key}`, key.replace(/^/gm, "  "),
    key.replace("END PRIVATE", "END RSA PRIVATE"), key.replace("KEY-----\n", "KEY----- "), key.replace("\n-----END", "-----END"),
    Buffer.from(key.replaceAll("\n", " ")), {key: key.replaceAll("\n", "")},
    key.replace(/[A-Za-z0-9+/](={0,2}\n-----END)/, "$1"),
    // Node.js signs with these.
    block(body.join("\n\n")), `comment\n${key}`, block(body.join(" \n")), view("name", "x"), view(Symbol("name"), 1),
    view("padding", undefined), Object.setPrototypeOf(Buffer.from(key), {__proto__: Buffer.prototype}),
    {key, foo: undefined}, {key, [Symbol("name")]: 1}, {key, get padding() { return 1; }}, {get key() { return key; }},
    hidden("unknown", 1), Object.create({key}), new (class { key = key; })(),
  ];
  let answered = 0;
  for (const [at, input] of refused.entries()) {
    for (const [original, added] of both(input)) {
      const {result, code} = outcome(original);
      if (result) answered++;
      assert.throws(added, error => /does not support/.test(error.message) && (Boolean(result) || code === "ERR_OSSL_UNSUPPORTED" || error.code === code), `${at}`);
    }
  }
  assert.ok(answered > 20);
});

test("signs the bytes of a view like Node.js", () => {
  const key = pairs.pkcs8.privateKey.export({type: "pkcs8", format: "pem"});
  const words = new Uint16Array([0, 257, 258, 9]);
  const views = [words, words.subarray(1, 3), new DataView(words.buffer, 1, 5), new Float64Array([1.5]), Buffer.from("text"), "text", new Uint8Array()];
  for (const view of views) {
    const expected = native.sign("sha256", view, key);
    assert.deepEqual(crypto.sign("sha256", view, key), expected);
    for (const method of ["update", "write", "end"]) {
      const signer = crypto.createSign("sha256");
      signer[method](view);
      assert.deepEqual(signer.sign(key, "buffer"), expected, method);
    }
  }
  const [bytes, signer] = [Buffer.from("before"), crypto.createSign("sha256")];
  signer.update(bytes);
  bytes.fill(0);
  assert.deepEqual(signer.sign(key), native.sign("sha256", Buffer.from("before"), key));
  assert.deepEqual(crypto.createSign("sha256").update("é", "latin1").sign(key), native.createSign("sha256").update("é", "latin1").sign(key));
});

test("finishes a signature once like Node.js", async () => {
  const key = pairs.pkcs8.privateKey.export({type: "pkcs8", format: "pem"});
  for (const misuse of [
    create => { const signer = create("sha256"); signer.sign(key); return signer.sign(key); },
    create => { const signer = create("sha256"); signer.sign(key); return signer.update("x"); },
    create => create("sha256").update(new ArrayBuffer(4)),
    create => create("sha256").update(4),
    create => create("sha256").update(),
  ]) same(() => misuse(crypto.createSign), () => misuse(native.createSign));
  for (const callback of [null, 1]) {
    same(() => crypto.sign("sha256", "x", key, callback), () => native.sign("sha256", "x", key, callback));
  }
  const [error, signature] = await new Promise(resolve => {
    let returned = false;
    assert.equal(crypto.sign("sha256", "x", key, (...result) => { assert.ok(returned); resolve(result); }), undefined);
    returned = true;
  });
  assert.deepEqual([error, signature], [null, native.sign("sha256", "x", key)]);
  const signer = crypto.createSign("sha256").end("x");
  assert.throws(() => signer.write("y"), {code: "ERR_STREAM_WRITE_AFTER_END"});
  assert.throws(() => crypto.createSign("sha256").write("x", "utf8", () => {}), /does not support/);
  for (const values of [[() => {}], ["x", () => {}], [null, () => {}], [undefined, () => {}], [null, "utf8", () => {}], ["x", "utf8", () => {}]]) {
    assert.throws(() => crypto.createSign("sha256").end(...values), /does not support a callback/, String(values));
    assert.throws(() => crypto.createSign("sha256").write(...values), /does not support a callback/, String(values));
  }
  assert.throws(() => crypto.sign(undefined, "x", key), TypeError);
});

test("takes the usual names of a digest and refuses the others", () => {
  const key = pairs.pkcs8.privateKey.export({type: "pkcs8", format: "pem"});
  for (const bits of [256, 384, 512]) {
    const expected = native.sign(`sha${bits}`, Buffer.from("x"), key);
    for (const name of [`sha${bits}`, `SHA${bits}`, `sha-${bits}`, `Sha-${bits}`, `rsa-sha${bits}`, `RSA-SHA${bits}`]) {
      assert.deepEqual(crypto.sign(name, "x", key), expected, name);
      assert.deepEqual(crypto.createSign(name).end("x").sign(key), expected, name);
    }
    // Node.js has no digest of these names either.
    for (const name of [`RSA-SHA-${bits}`, `rsasha${bits}`, `sha_${bits}`]) {
      assert.throws(() => native.createSign(name));
      assert.throws(() => crypto.createSign(name), /does not support/, name);
      assert.throws(() => crypto.sign(name, "x", key), /does not support/, name);
    }
  }
  for (const name of [undefined, null, 1]) assert.throws(() => crypto.createSign(name), {code: "ERR_INVALID_ARG_TYPE"});
});

test("signs a text as Node.js reads it, on a runtime that reads it otherwise", () => {
  const key = pairs.pkcs8.privateKey.export({type: "pkcs8", format: "pem"});
  // Like the runtime of the emulator, but with one wrong answer for all texts that it reads otherwise.
  const otherwise = {utf8: /\p{Surrogate}/u, "utf-8": /\p{Surrogate}/u, ascii: /[^\0-\x7f]/, base64: /=./, base64url: /=./};
  const {from} = Buffer;
  for (const [text, encoding] of [["a\ud800", undefined], ["a\udc00", "UTF-8"], ["a\ud800", "bogus"], ["é€", "ASCII"], ["ab==cd", "base64"], ["ab==cd", "base64url"]]) {
    const expected = native.createSign("sha256").update(text, encoding).sign(key);
    const signer = crypto.createSign("sha256");
    try {
      Buffer.from = (value, name = "utf8", ...rest) => otherwise[String(name).toLowerCase()]?.test(value) ? from("wrong") : from(value, name, ...rest);
      signer.update(text, encoding);
    } finally {
      Buffer.from = from;
    }
    assert.deepEqual(signer.sign(key), expected, `${encoding}`);
  }
});

test("reads written text like Node.js", () => {
  const key = pairs.pkcs8.privateKey.export({type: "pkcs8", format: "pem"});
  const writes = [
    signer => signer.end("é1"),
    signer => { signer.write("é1"); },
    signer => signer.update("é1"),
    signer => signer.end("é1", "utf8"),
    signer => signer.end("é1", ""),
    signer => signer.end(Buffer.from("é1")),
    signer => signer.end(null),
    signer => signer.write(null),
    ...["abc", "a", "abzz", "zz"].flatMap(text => ["hex", "HEX"].flatMap(encoding => [
      signer => signer.update(text, encoding), signer => { signer.write(text, encoding); }, signer => signer.end(text, encoding),
    ])),
    signer => signer.update(Buffer.from("abc"), "hex"),
    signer => signer.end(null, "bogus"),
    signer => signer.end(undefined),
    ...["buffer", "bogus", "UCS2", "latin1", "hex", 5].flatMap(encoding => [
      signer => signer.update("é1", encoding), signer => { signer.write("é1", encoding); }, signer => signer.end("é1", encoding),
    ]),
  ];
  for (const write of writes) {
    const [actual, expected] = [crypto, native].map(({createSign}) => () => {
      const signer = createSign("sha256", undefined);
      write(signer);
      return signer.sign(key, "hex");
    });
    same(actual, expected, `${write}`);
  }
});

test("refuses every option of createSign by name, also one that Node.js accepts", () => {
  class Options { write(chunk, encoding, done) { done(); } }
  const hidden = Object.defineProperty({}, "highWaterMark", {value: -1});
  for (const options of [new Options(), hidden, null, {}, {defaultEncoding: "utf8"}, {defaultEncoding: "latin1"}, {decodeStrings: false}, "latin1", 1]) {
    assert.throws(() => crypto.createSign("sha256", options), /does not support options of crypto\.createSign/, String(Object.keys(Object(options))));
  }
});

test("aborts after a timeout", async () => {
  const signal = AbortSignal.timeout(20);
  assert.equal(signal.aborted, false);
  await sleep(60);
  assert.equal(signal.reason.name, "TimeoutError");
  assert.equal(signal.reason.message, native.timeout(0) && "The operation was aborted due to timeout");
  for (const value of [-1, 1.1, 1.5, NaN, 2 ** 32, "5", undefined, 1n]) {
    const {name, code} = outcome(() => native.timeout(value));
    assert.ok(code);
    assert.throws(() => AbortSignal.timeout(value), {name, code});
  }
});

test("follows the first aborted signal", () => {
  const [a, b] = [new AbortController(), new AbortController()];
  const signal = AbortSignal.any([a.signal, b.signal]);
  let calls = 0;
  signal.addEventListener("abort", () => calls++);
  b.abort("second");
  a.abort("first");
  assert.deepEqual([signal.aborted, signal.reason, calls], [true, "second", 1]);
  assert.equal(AbortSignal.any([new AbortController().signal, AbortSignal.abort("early")]).reason, "early");
  assert.equal(AbortSignal.any([]).aborted, false);
  assert.equal(AbortSignal.abort().reason.name, "AbortError");
});

// What the listeners of two sources see and in which order, when one of them aborts the other source.
const reentrant = (any, first, make) => {
  const [a, b] = [make(), make()];
  const sources = {a, b};
  const [outer, inner] = first === "a" ? [a, b] : [b, a];
  const seen = [];
  let signal, nested;
  const thrown = () => {
    try {
      return signal.throwIfAborted();
    } catch (reason) {
      return reason;
    }
  };
  const watch = name => () => seen.push([name, signal.aborted, signal.reason, thrown(), nested.aborted, nested.reason]);
  outer.signal.addEventListener("abort", () => { watch("outer")(); inner.abort("inner"); });
  inner.signal.addEventListener("abort", watch("inner"));
  signal = any([sources.a.signal, sources.b.signal, sources.a.signal]);
  nested = any([signal, new AbortController().signal]);
  for (const [name, source] of Object.entries({...sources, signal: {signal}, nested: {signal: nested}})) source.signal.addEventListener("abort", watch(name));
  outer.abort("outer");
  return [...seen, signal.reason, nested.reason, Object.keys(signal)];
};

test("keeps the first reason when a listener aborts another source", () => {
  assert.notEqual(AbortSignal.any, native.any);
  for (const first of ["a", "b"]) {
    for (const make of [() => new AbortController(), () => new (class extends AbortController {})()]) {
      const seen = reentrant(AbortSignal.any, first, make);
      assert.deepEqual(seen, reentrant(native.any.bind(AbortSignal), first, make));
      assert.deepEqual(seen[0].slice(0, 5), ["outer", true, "outer", "outer", true]);
    }
  }
});

// The runtime of the emulator keeps the state of a signal in its own properties.
test("combines signals that keep their own state", () => {
  const original = {AbortController, AbortSignal};
  class Signal {
    aborted = false;
    reason = undefined;
    listeners = [];
    addEventListener(_, listener) { this.listeners.push(listener); }
    removeEventListener(_, listener) { this.listeners = this.listeners.filter(one => one !== listener); }
    throwIfAborted() { if (this.aborted) throw this.reason; }
  }
  class Controller {
    signal = new Signal();
    abort(reason) {
      if (this.signal.aborted) return;
      Object.assign(this.signal, {aborted: true, reason});
      for (const listener of this.signal.listeners) listener();
    }
  }
  try {
    Object.assign(globalThis, {AbortController: Controller, AbortSignal: Signal});
    delete require.cache[require.resolve(path)];
    require(path);
    const [source, other] = [new Controller(), new Controller()];
    const signal = Signal.any([source.signal, other.signal]);
    assert.deepEqual([signal.aborted, signal.reason], [false, undefined]);
    const seen = [];
    source.signal.addEventListener("abort", () => seen.push(["source", signal.aborted, signal.reason]));
    signal.addEventListener("abort", () => seen.push(["signal", signal.aborted, signal.reason]));
    source.abort("first");
    other.abort("late");
    assert.deepEqual(seen, [["source", true, "first"], ["signal", true, "first"]]);
    assert.deepEqual([signal.aborted, signal.reason], [true, "first"]);
    assert.throws(() => signal.throwIfAborted(), error => error === "first");
    const [third, fourth] = [new Controller(), new Controller()];
    const frozen = Signal.any([third.signal, fourth.signal]);
    Object.freeze(frozen);
    fourth.abort("kept");
    assert.deepEqual([fourth.signal.aborted, frozen.aborted, frozen.reason], [true, true, "kept"]);
  } finally {
    Object.assign(globalThis, original);
  }
});

test("replaces a timeout that aborts without a controller", async () => {
  const added = {any: AbortSignal.any, timeout: AbortSignal.timeout};
  const {abort} = AbortController.prototype;
  Object.assign(AbortSignal, {any: undefined, timeout: native.timeout});
  delete require.cache[require.resolve(path)];
  require(path);
  const other = new AbortController();
  const source = AbortSignal.timeout(1);
  const seen = new Promise(resolve => source.addEventListener("abort", () => { other.abort("late"); resolve([signal.aborted, signal.reason?.name]); }));
  const signal = AbortSignal.any([other.signal, source]);
  assert.deepEqual(await Promise.race([seen, sleep(1000)]), [true, "TimeoutError"]);
  AbortController.prototype.abort = abort;
  Object.assign(AbortSignal, added);
});

test("follows a signal that aborts without a controller", async () => {
  const signal = AbortSignal.any([native.timeout.call(AbortSignal, 1), new AbortController().signal]);
  await new Promise(resolve => { signal.addEventListener("abort", resolve); setTimeout(resolve, 1000); });
  assert.deepEqual([signal.aborted, signal.reason?.name], [true, "TimeoutError"]);
});

test("keeps the reason of a timeout of the runtime that aborted first", async () => {
  // The listener runs before the combined signal hears of the timeout, and may stop the event.
  for (const stops of [false, true]) {
    for (const any of [AbortSignal.any, native.any.bind(AbortSignal)]) {
      const [source, other] = [native.timeout.call(AbortSignal, 1), new AbortController()];
      let signal;
      const seen = new Promise(resolve => source.addEventListener("abort", event => {
        if (stops) event.stopImmediatePropagation();
        const before = [signal.aborted, signal.reason?.name];
        other.abort("inner");
        resolve([...before, signal.aborted, signal.reason?.name]);
      }));
      signal = any([source, other.signal]);
      let calls = 0;
      signal.addEventListener("abort", () => calls++);
      assert.deepEqual(await Promise.race([seen, sleep(1000)]), [true, "TimeoutError", true, "TimeoutError"], `${stops}`);
      await sleep(5);
      assert.deepEqual([calls, signal.reason.name], [1, "TimeoutError"], `${stops}`);
    }
  }
});

test("stays live when a source only dispatches an abort event", async () => {
  for (const any of [AbortSignal.any, native.any.bind(AbortSignal)]) {
    const controller = new AbortController();
    const signal = any([controller.signal]);
    controller.signal.dispatchEvent(new Event("abort"));
    await sleep(1);
    assert.deepEqual([controller.signal.aborted, signal.aborted], [false, false]);
    controller.abort("real");
    assert.deepEqual([signal.aborted, signal.reason], [true, "real"]);
  }
  const [runtime, listened] = [native.timeout.call(AbortSignal, 20), []];
  const signal = AbortSignal.any([runtime]);
  runtime.addEventListener("abort", event => listened.push(event.type));
  signal.onabort = () => listened.push("combined");
  runtime.dispatchEvent(new Event("abort"));
  await sleep(60);
  assert.deepEqual([signal.aborted, signal.reason.name], [true, "TimeoutError"]);
  // The dispatched event reaches only the listeners of the source.
  assert.deepEqual(listened, ["abort", "abort", "combined"]);
});

test("aborts a source whose combined signal takes no new property", () => {
  for (const seal of [Object.preventExtensions, Object.seal]) {
    for (const any of [AbortSignal.any, native.any.bind(AbortSignal)]) {
      const controller = new AbortController();
      const signal = any([controller.signal]);
      seal(signal);
      controller.abort("ok");
      assert.deepEqual([controller.signal.aborted, signal.aborted, signal.reason], [true, true, "ok"], seal.name);
      assert.throws(() => signal.throwIfAborted(), error => error === "ok");
    }
  }
});

test("discards an unheard combined signal of a live source", async () => {
  setFlagsFromString("--expose-gc");
  const gc = runInNewContext("gc");
  const source = new AbortController();
  const calls = [];
  const dropped = Array.from({length: 20}, () => new WeakRef(AbortSignal.any([source.signal])));
  // A combined signal stays while it has a listener.
  const heard = (name, listen) => {
    listen(AbortSignal.any([source.signal]), () => calls.push(name));
  };
  heard("listener", (signal, listener) => signal.addEventListener("abort", listener));
  heard("onabort", (signal, listener) => { signal.onabort = listener; });
  // A removal counts, whatever the signal in its options says.
  heard("removed with options", (signal, listener) => {
    signal.addEventListener("abort", listener);
    signal.removeEventListener("abort", listener, {signal: AbortSignal.abort()});
    dropped.push(new WeakRef(signal));
  });
  heard("removed", (signal, listener) => {
    signal.addEventListener("abort", listener);
    signal.removeEventListener("abort", listener);
    dropped.push(new WeakRef(signal));
  });
  for (let turn = 0; turn < 3; turn++) {
    await sleep(1);
    gc();
  }
  assert.deepEqual(dropped.map(ref => ref.deref()).filter(Boolean), []);
  assert.equal(getEventListeners(source.signal, "abort").length, 1);
  // A source that no combined signal follows any more is not listened to.
  const alone = new AbortController();
  AbortSignal.any([alone.signal]);
  for (let turn = 0; turn < 3; turn++) {
    await sleep(1);
    gc();
  }
  assert.equal(getEventListeners(alone.signal, "abort").length, 0);
  source.abort("late");
  assert.deepEqual(calls, ["listener", "onabort"]);
  assert.equal(getEventListeners(source.signal, "abort").length, 0);
});

test("collects what nothing else refers to like Node.js", async () => {
  setFlagsFromString("--expose-gc");
  const gc = runInNewContext("gc");
  const collected = async refs => {
    for (let turn = 0; turn < 8; turn++) {
      await sleep(1);
      gc();
    }
    return refs.map(ref => ref.deref() === undefined);
  };
  // Each case returns weak references and what stays referred to.
  const cases = {
    "a listened signal that is dropped with its source": any => {
      const [source, listener] = [new AbortController().signal, () => {}];
      const signal = any([source]);
      signal.addEventListener("abort", listener);
      return {refs: [signal, source, listener].map(one => new WeakRef(one))};
    },
    "a listener whose own signal has aborted": any => {
      const [source, listener] = [new AbortController(), () => {}];
      const signal = any([source.signal]);
      signal.addEventListener("abort", listener, {signal: AbortSignal.abort()});
      return {kept: source, refs: [signal, listener].map(one => new WeakRef(one))};
    },
    "a once listener of a signal that has fired": any => {
      const [source, listener] = [new AbortController(), () => {}];
      const signal = any([source.signal]);
      signal.addEventListener("abort", listener, {once: true});
      source.abort();
      return {kept: signal, refs: [new WeakRef(listener)]};
    },
  };
  for (const [name, make] of Object.entries(cases)) {
    for (const any of [AbortSignal.any, native.any.bind(AbortSignal)]) {
      const {kept, refs} = make(any);
      assert.deepEqual(await collected(refs), refs.map(() => true), name);
      assert.ok(kept !== null);
    }
  }
});

test("keeps no source of a signal that has aborted, like Node.js", async () => {
  setFlagsFromString("--expose-gc");
  const gc = runInNewContext("gc");
  for (const any of [AbortSignal.any, native.any.bind(AbortSignal)]) {
    for (const heard of [false, true]) {
      const {signal, refs} = (() => {
        const [a, b] = [new AbortController(), new AbortController()];
        const signal = any([a.signal, b.signal]);
        if (heard) signal.addEventListener("abort", () => {});
        a.abort("done");
        assert.ok(signal.aborted); // Node.js forgets an abort that nobody has read before the sources go.
        return {signal, refs: [a.signal, b.signal].map(source => new WeakRef(source))};
      })();
      for (let turn = 0; turn < 8; turn++) {
        await sleep(1);
        gc();
      }
      assert.deepEqual([signal.aborted, signal.reason, ...refs.map(ref => ref.deref())], [true, "done", undefined, undefined], `${heard}`);
    }
  }
});

test("gives a controller without a reason the reason of Node.js", () => {
  const controller = new AbortController();
  const signal = AbortSignal.any([controller.signal]);
  controller.abort();
  controller.abort("late");
  assert.equal(signal.reason, controller.signal.reason);
  assert.deepEqual([signal.reason.name, signal.reason.message, signal.reason.code], [AbortSignal.abort().reason.name, "This operation was aborted", 20]);
  assert.throws(() => AbortController.prototype.abort.call({}), TypeError);
});

test("combines only signals", () => {
  for (const value of [undefined, 3, "ab", {length: 0}, null, [AbortSignal.abort(), 1]]) {
    same(() => AbortSignal.any(value), () => native.any.call(AbortSignal, value));
  }
  assert.throws(() => AbortSignal.any([{aborted: true, reason: 1}]), TypeError); // Node.js 22 accepts it.
  assert.equal(AbortSignal.any(new Set([AbortSignal.abort("set")])).reason, "set");
});

test("keeps the properties of a combined signal as Node.js has them", () => {
  for (const any of [AbortSignal.any, native.any.bind(AbortSignal)]) {
    const signal = any([new AbortController().signal]);
    assert.throws(() => { signal.aborted = true; }, TypeError);
    assert.throws(() => { signal.reason = "set"; }, TypeError);
    assert.deepEqual([signal.aborted, signal.reason], [false, undefined]);
    assert.equal(signal.throwIfAborted, any([]).throwIfAborted);
    assert.throws(() => signal.throwIfAborted.call(AbortSignal.abort("other")), error => error === "other");
    signal.throwIfAborted = () => "set";
    assert.equal(signal.throwIfAborted(), "set");
  }
});

test("reads the items of a sequence like Node.js", () => {
  // The error and the number of reads of an iterator that gives these items and then throws.
  const read = (any, items) => {
    let [reads, closed] = [0, 0];
    const next = () => {
      if (reads === items.length) throw new Error(`read ${++reads}`);
      return {value: items[reads++], done: false};
    };
    const result = outcome(() => any({[Symbol.iterator]: () => ({next, return: () => ({done: true, value: closed++})})}));
    return [result, reads, closed];
  };
  const live = new AbortController().signal;
  // Some versions of Node.js read the whole sequence before they look at an item.
  for (const items of [[1], [live, 1], [AbortSignal.abort("a"), null]]) {
    assert.deepEqual(read(AbortSignal.any, items), [{name: "TypeError", code: "ERR_INVALID_ARG_TYPE"}, items.length, 0], String(items.length));
  }
  for (const items of [[AbortSignal.abort("a")], []]) {
    assert.deepEqual(read(AbortSignal.any, items), read(native.any.bind(AbortSignal), items), String(items.length));
  }
  for (const iterator of [1, null, undefined, {}, {next: () => null}]) {
    const items = {[Symbol.iterator]: () => iterator};
    same(() => AbortSignal.any(items), () => native.any.call(AbortSignal, items));
  }
  // Some versions of Node.js read on after a step that is no object, so this has no comparison.
  assert.throws(() => AbortSignal.any({[Symbol.iterator]: () => ({next: () => 1})}), {name: "TypeError", code: "ERR_INVALID_ARG_TYPE"});
  // What is read of a sequence whose item is another signal at each read, and the reason it follows.
  const once = any => {
    const [a, b] = [new AbortController(), new AbortController()];
    const log = [];
    let steps = 0;
    const step = {
      get done() { log.push("done"); return steps++ > 0; },
      get value() { log.push("value"); return (log.filter(entry => entry === "value").length === 1 ? a : b).signal; },
    };
    const iterator = {get next() { log.push("next"); return function () { log.push(this === iterator); return step; }; }};
    const signal = any({[Symbol.iterator]: () => iterator});
    a.abort("first");
    b.abort("second");
    return [log, signal.reason];
  };
  // The standard reads `next` once. Some versions of Node.js read it at each step.
  const [log, reason] = once(AbortSignal.any);
  const [nativeLog, nativeReason] = once(native.any.bind(AbortSignal));
  assert.deepEqual(log, ["next", true, "done", "value", true, "done"]);
  assert.deepEqual([log.filter(entry => entry !== "next"), reason], [nativeLog.filter(entry => entry !== "next"), nativeReason]);
  for (const value of ["", 7, true, {[Symbol.iterator]: 1}]) {
    same(() => AbortSignal.any(value), () => native.any.call(AbortSignal, value), String(value));
  }
});

test("calls the functions of a sequence and a signal like Node.js, whatever their call property is", () => {
  const iterate = reason => [AbortSignal.abort(reason)][Symbol.iterator]();
  const mislead = (run, wrong) => Object.assign(run, {call: wrong, apply: wrong});
  const sequences = [
    {[Symbol.iterator]: mislead(() => iterate("first"), () => iterate("wrong"))},
    {[Symbol.iterator]: () => {
      const items = iterate("first");
      return {next: mislead(() => items.next(), () => ({done: true}))};
    }},
  ];
  for (const items of sequences) {
    for (const any of [AbortSignal.any, native.any.bind(AbortSignal)]) assert.equal(any(items).reason, "first");
  }
  const {addEventListener} = EventTarget.prototype;
  for (const any of [AbortSignal.any, native.any.bind(AbortSignal)]) {
    const controller = new AbortController();
    let heard = 0;
    try {
      AbortSignal.prototype.addEventListener = mislead(function (...values) { Reflect.apply(addEventListener, this, values); }, () => {});
      const signal = any([controller.signal]);
      signal.addEventListener("abort", () => heard++);
    } finally {
      delete AbortSignal.prototype.addEventListener;
    }
    controller.abort();
    assert.equal(heard, 1);
  }
});

test("follows a signal whose listeners stop the event", () => {
  for (const any of [AbortSignal.any, native.any.bind(AbortSignal)]) {
    const [source, other] = [new AbortController(), new AbortController()];
    source.signal.addEventListener("abort", event => event.stopImmediatePropagation());
    const signal = any([source.signal, other.signal, source.signal]);
    source.abort("reason");
    assert.deepEqual([signal.aborted, signal.reason], [true, "reason"]);
    assert.equal(getEventListeners(other.signal, "abort").length, 0); // A long-lived signal keeps nothing.
  }
});

test("refuses an address that is no text", () => {
  for (const name of ["parse", "canParse"]) {
    for (const values of [[], [Symbol()], ["/a", Symbol()], ["https://example.com/", Symbol()]]) {
      assert.throws(() => URL[name](...values), TypeError, `${name} ${values.length}`);
      assert.throws(() => native[name](...values), TypeError);
    }
    for (const values of [[undefined], [null, null], ["/a", null], [{toString: () => "https://example.com/x"}], ["https://example.org", undefined, Symbol()],
      ["/a", "https://example.org", {toString: () => assert.fail("reads an extra argument")}], ["/a", undefined, "https://example.org"]]) {
      const [actual, expected] = [URL, native].map(urls => urls[name](...values));
      assert.equal(typeof actual, typeof expected);
      assert.equal(actual?.href ?? actual, expected?.href ?? expected, `${name} ${String(values[0])}`);
    }
  }
});

test("parses URLs without throwing", () => {
  for (const [url, base] of [["https://example.com/a"], ["/a"], ["/a", "https://example.com"], ["http://["], ["a", "b"]]) {
    assert.equal(URL.canParse(url, base), native.canParse(url, base));
  }
  assert.equal(URL.parse("/a", "https://example.com").href, "https://example.com/a");
  assert.equal(URL.parse("/a"), null);
});

test("gives the clients of the runtime a table of headers", () => {
  const last = () => sent.at(-1);
  for (const scheme of ["http", "https"]) {
    const client = require(`node:${scheme}`);
    for (const name of ["request", "get"]) {
      const options = {method: "PUT", headers: [["authorization", "a,b"], ["x-one", "1"], ["x-one", "2"], ["x-one", "3"]]};
      const done = () => {};
      assert.equal(client[name]("https://host.example/", options, done), sent.length); // The client's own answer.
      assert.deepEqual(last().slice(0, 4), [scheme, name, client, "https://host.example/"]);
      assert.deepEqual({...last()[4].headers}, {authorization: "a,b", "x-one": ["1", "2", "3"]});
      assert.equal(last()[4].method, "PUT");
      assert.equal(last()[5], done);
      assert.equal(options.headers.length, 4); // The caller's own list.
      client[name]({host: "host.example", headers: ["x-one", "1", "x-two", "2"]});
      assert.deepEqual({...last()[3].headers}, {"x-one": "1", "x-two": "2"});
      client[name]({host: "host.example", headers: []});
      assert.deepEqual({...last()[3].headers}, {});
      const table = {host: "host.example", headers: {"x-one": ["1", "2"]}};
      client[name](table);
      assert.equal(last()[3], table);
      client[name]("https://host.example/", done);
      assert.deepEqual(last().slice(3), ["https://host.example/", done]);
    }
  }
});
