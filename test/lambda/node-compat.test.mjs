// Removes the APIs that the emulator lacks, loads the compatibility file and
// compares its versions with the originals of this Node.js.
import assert from "node:assert/strict";
import {createRequire} from "node:module";
import {setTimeout as sleep} from "node:timers/promises";
import test from "node:test";

const require = createRequire(import.meta.url);
const path = "../../internal/aws/provision/node_compat.cjs";
const crypto = require("node:crypto");
const native = {sign: crypto.sign, createSign: crypto.createSign, any: AbortSignal.any, timeout: AbortSignal.timeout, canParse: URL.canParse, encodeInto: TextEncoder.prototype.encodeInto};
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
  for (const source of [undefined, 1, null]) assert.throws(() => encoder.encodeInto(source, new Uint8Array(4)), TypeError);
  for (const destination of [[], new Uint16Array(4), new ArrayBuffer(4), undefined]) assert.throws(() => encoder.encodeInto("x", destination), TypeError);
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
});

test("aborts after a timeout", async () => {
  const signal = AbortSignal.timeout(20);
  assert.equal(signal.aborted, false);
  await sleep(60);
  assert.equal(signal.reason.name, "TimeoutError");
  assert.equal(signal.reason.message, native.timeout(0) && "The operation was aborted due to timeout");
  for (const value of [-1, 1.5, "5", 2 ** 32]) assert.throws(() => AbortSignal.timeout(value), RangeError);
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
