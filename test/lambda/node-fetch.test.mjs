// Takes the Fetch API and ReadableStream away, loads the files that replace
// them for the emulator, and compares what code sees with this Node.js.
import assert from "node:assert/strict";
import {getEventListeners} from "node:events";
import http from "node:http";
import {createRequire} from "node:module";
import test from "node:test";
import {setFlagsFromString} from "node:v8";
import {runInNewContext} from "node:vm";

const require = createRequire(import.meta.url);
const stream = require("node:stream");
const observe = require("./fetch-cases.cjs");
const layer = ["node_web_streams.cjs", "node_fetch.cjs"].map(name => `../../internal/aws/provision/${name}`);
const load = () => {
  for (const path of layer) {
    delete require.cache[require.resolve(path)];
    require(path);
  }
};

const names = ["ReadableStream", "ReadableStreamDefaultReader", "ReadableStreamDefaultController", "CountQueuingStrategy", "ByteLengthQueuingStrategy", "Response", "Request", "Headers", "FormData", "fetch"];
const present = () => [...names.map(name => globalThis[name]), Blob.prototype.stream, stream.Readable.toWeb, stream.Readable.fromWeb];
const native = present();
load();
const kept = present();
// Other versions of Node.js differ here. These are the results of 24.19.0.
const recorded = {
  "an iterable with empty text as a body": "d",
  "formData of unusual multipart text": [[["a", ""]], [["a\r\nb\"", "File", "\"\r\n.txt", "text/plain", "x"]], [["a", "File", "あ.txt", "text/plain", "x"]], [["a", "File", "c", "text/plain", "x"]], "ERR TypeError", [["a", "\ufeffa"]]],
  "ReadableStream.from waits for the promises of an iterator": [1, 1, 1, "ERR RangeError", "ERR RangeError"],
  "Request copies have the usual referrer": ["about:client", ""],
  "fetch and a signal with a reason after the answer": "ERR RangeError",
  "fetch hides an answer from another origin without CORS": [[true, "OWN"], [false, "OTHER"], [false, "OWN"], [true, "u:p@OWN"], [false, "u:p@OTHER"], [true, "u:p@OWN"], [false, "u:p@OWN"]]
    .map(([shown, host]) => [...shown ? ["basic", "basic", 200, "OK", true] : ["opaque", "opaque", 0, "", false], `http://${host}/next`, true, !shown, shown, false]),
};
const seen = await observe();
const expected = {...seen, ...recorded};

const put = (owner, name, value) => Object.defineProperty(owner, name, {value, writable: true, configurable: true});
for (const name of names.slice(0, 5)) put(globalThis, name, undefined);
put(globalThis, "Response", class {});
for (const [owner, name] of [[Blob.prototype, "stream"], [stream.Readable, "toWeb"], [stream.Readable, "fromWeb"]]) delete owner[name];
load();
const actual = await observe();

test("a runtime with these APIs keeps its own", () => assert.deepEqual(kept, native));
test("a runtime without them gets every one", () => assert.ok(present().every((value, at) => typeof value === "function" && value !== native[at])));
test("the recorded results are results of Node.js", () => {
  if (process.version === "v24.19.0") assert.deepEqual(seen, expected);
});
for (const name of Object.keys(expected)) test(`${name}, as in Node.js`, () => assert.deepEqual(actual[name], expected[name]));

test("what the layer lacks is refused by name", async () => {
  const body = () => new Response("a").body;
  const pack = name => new Promise(resolve => {
    const server = http.createServer((request, response) => response.setHeader("content-encoding", name).end("x"));
    server.listen(0, "127.0.0.1", () => resolve(fetch(`http://127.0.0.1:${server.address().port}`).finally(() => server.close())));
  });
  const address = "https://x.example/";
  for (const [what, run] of Object.entries({
    "ReadableStream.pipeThrough": async () => body().pipeThrough({}),
    "ReadableStream.pipeTo": () => body().pipeTo({}),
    'a "byob" reader of a ReadableStream': async () => body().getReader({mode: "byob"}),
    "autoAllocateChunkSize of a ReadableStream": async () => new ReadableStream({type: "bytes", autoAllocateChunkSize: 8}),
    "a blob: address in fetch": () => fetch(URL.createObjectURL(new Blob(["a"]))),
    "the option integrity of fetch": () => fetch(address, {integrity: "sha256-x"}),
    "the option referrer of fetch": () => fetch(address, {referrer: address}),
    "the content encoding zstd": async () => (await pack("zstd")).text().catch(error => { throw error.cause; }),
  })) await assert.rejects(run, {name: "TypeError", message: `The AWS Emulator's Lambda runtime does not support ${what}`});
});

test("code can replace what the layer adds", () => {
  for (const [owner, name] of [...names.map(name => [globalThis, name]), [Blob.prototype, "stream"], [stream.Readable, "toWeb"], [Response.prototype, "body"], [Response.prototype, "status"], [Response.prototype, "text"]]) {
    const {configurable, writable = true} = Object.getOwnPropertyDescriptor(owner, name);
    assert.deepEqual([name, configurable, writable], [name, true, true]);
  }
  for (const Class of names.slice(0, -1).map(name => globalThis[name])) assert.equal(Object.getOwnPropertyDescriptor(Class.prototype, Symbol.toStringTag).configurable, true);
});

test("a Node.js stream and a web stream wait for their reader and stop with it", async () => {
  const chunk = Buffer.alloc(10_000, "x");
  let made = 0;
  const readable = new stream.Readable({read() { this.push(++made > 100 ? null : chunk); }});
  const idle = new stream.Readable({read() {}});
  const waiting = stream.Readable.toWeb(idle);
  idle.push(chunk);
  await new Promise(resolve => setTimeout(resolve, 20));
  assert.equal(idle.isPaused(), true);
  await waiting.cancel();
  assert.equal(idle.listenerCount("data"), 0);
  const reader = stream.Readable.toWeb(readable).getReader();
  await reader.read();
  await new Promise(resolve => setTimeout(resolve, 20));
  assert.ok(made < 50, `${made} chunks for one read`);
  made = 0;
  const web = new ReadableStream({pull(controller) { ++made > 100 ? controller.close() : controller.enqueue(chunk); }});
  const back = stream.Readable.fromWeb(web);
  back.once("readable", () => {});
  await new Promise(resolve => setTimeout(resolve, 20));
  assert.ok(made > 1 && made < 12, `${made} chunks for no read`);
  let size = 0;
  for await (const part of back) size += part.length;
  assert.equal(size, 1_000_000);
  const stopped = stream.Readable.fromWeb(new ReadableStream({}, {highWaterMark: 0}));
  stopped.once("readable", () => {});
  await new Promise(resolve => setTimeout(resolve, 20));
  const pushed = [];
  stopped.push = part => pushed.push(part);
  stopped.destroy();
  await new Promise(resolve => setTimeout(resolve, 20));
  assert.deepEqual(pushed, []);
});

test("a source of bytes learns that no reader brought a buffer", () => {
  const seen = [];
  for (const type of ["bytes", undefined]) new ReadableStream({type, start(controller) { seen.push(controller.byobRequest); }});
  assert.deepEqual(seen, [null, undefined]);
});

test("fetch leaves no listener on a signal when it has failed or its body is read or cancelled", async () => {
  const signals = [];
  const {any} = AbortSignal;
  AbortSignal.any = sources => {
    signals.push(any.call(AbortSignal, sources));
    return signals.at(-1);
  };
  const server = http.createServer((request, response) => {
    if (request.url === "/broken") return request.destroy();
    if (request.url === "/packed") response.setHeader("content-encoding", "gzip");
    response.end("x");
  });
  await new Promise(resolve => server.listen(0, "127.0.0.1", resolve));
  const count = () => signals.map(signal => getEventListeners(signal, "abort").length);
  try {
    const origin = `http://127.0.0.1:${server.address().port}`;
    const answers = [await fetch(origin), await fetch(origin)];
    await assert.rejects(fetch(`${origin}/broken`), {message: "fetch failed"});
    assert.deepEqual(count(), [1, 1, 0]);
    await answers[0].text();
    await answers[1].body.cancel();
    assert.deepEqual(count(), [0, 0, 0]);
    signals.length = 0;
    await assert.rejects((await fetch(`${origin}/packed`)).text(), {message: "terminated"});
    const send = (body, more) => fetch(origin, {method: "POST", body, duplex: "half", ...more});
    await (await send("a")).text();
    await assert.rejects(send(new ReadableStream({pull(controller) { controller.error(new RangeError("broken")); }})), {message: "fetch failed"});
    await assert.rejects(send(new ReadableStream(), {signal: AbortSignal.timeout(5)}), {name: "TimeoutError"});
    assert.deepEqual(count(), [0, 0, 0, 0]);
  } finally {
    AbortSignal.any = any;
    server.close();
  }
});

test("fetch stops when its signal aborts as an answer ends", async () => {
  const seen = [];
  const server = http.createServer((request, response) => {
    seen.push(request.url);
    response.writeHead(request.url === "/moved" ? 302 : 200, {location: "/next"}).end("x");
  });
  await new Promise(resolve => server.listen(0, "127.0.0.1", resolve));
  const {request} = http;
  try {
    for (const path of ["/moved", "/last"]) {
      const controller = new AbortController();
      // This listener runs after the one of the layer, and before fetch goes on.
      http.request = (...input) => request(...input).on("response", response => response.on("end", () => controller.abort(new RangeError("why"))));
      await assert.rejects(fetch(`http://127.0.0.1:${server.address().port}${path}`, {signal: controller.signal}), {name: "RangeError", message: "why"});
    }
    assert.deepEqual(seen, ["/moved", "/last"]);
  } finally {
    http.request = request;
    server.close();
  }
});

test("a stream that has ended keeps no chunk that nobody has read", async () => {
  setFlagsFromString("--expose-gc");
  const collect = runInNewContext("gc");
  const later = () => new Promise(resolve => setTimeout(resolve, 2));
  const ends = {
    cancel: ({stream}) => stream.cancel(),
    "cancel of a reader": ({stream}) => stream.getReader().cancel(),
    error: ({controller}) => controller.error(new Error("broken")),
    nothing: () => {},
  };
  const seen = {}, ended = [];
  for (const [name, end] of Object.entries(ends)) {
    const one = {};
    one.stream = new ReadableStream({start(controller) {
      one.controller = controller;
      const chunk = new Array(1000).fill(0);
      one.chunk = new WeakRef(chunk);
      controller.enqueue(chunk);
    }});
    ended.push(one);
    await later();
    await end(one);
    for (let round = 0; round < 10 && one.chunk.deref(); round++) {
      await later();
      collect();
    }
    seen[name] = one.chunk.deref() === undefined;
  }
  assert.deepEqual(seen, {cancel: true, "cancel of a reader": true, error: true, nothing: false});
  assert.equal(ended.length, 4); // They are all still there.
});

test("a stream that has ended releases its source, like Node.js", async () => {
  setFlagsFromString("--expose-gc");
  const collect = runInNewContext("gc");
  const later = () => new Promise(resolve => setTimeout(resolve, 2));
  const ends = {
    read: async ({stream}) => { for await (const chunk of stream) assert.equal(chunk, "a"); },
    cancel: ({stream}) => stream.cancel("done"),
    error: ({controller}) => controller.error(new Error("broken")),
    nothing: () => {},
  };
  // A function of its own, so that nothing but the stream can keep the source.
  const make = Stream => {
    const one = {reasons: []}, {reasons} = one, chunks = ["a"];
    const source = {
      start(controller) { one.controller = controller; },
      pull(controller) { chunks.length ? controller.enqueue(chunks.pop()) : controller.close(); },
      cancel(reason) { reasons.push(reason, this === source); },
    };
    const strategy = {highWaterMark: 0, size: () => chunks.length + 1};
    one.stream = new Stream(source, strategy);
    return {one, parts: [new WeakRef(source), new WeakRef(strategy.size)]};
  };
  const observeWith = async Stream => {
    const seen = {}, kept = [];
    for (const [name, end] of Object.entries(ends)) {
      const {one, parts} = make(Stream);
      kept.push(one);
      await later();
      await end(one);
      for (let round = 0; round < 10 && parts.some(part => part.deref()); round++) {
        await later();
        collect();
      }
      seen[name] = [parts.map(part => part.deref() === undefined), one.reasons];
    }
    assert.equal(kept.length, 4); // They are all still there.
    return seen;
  };
  const seen = await observeWith(ReadableStream);
  assert.deepEqual(seen, await observeWith(native[0]));
  assert.deepEqual(seen, {read: [[true, true], []], cancel: [[true, true], ["done", true]], error: [[true, true], []], nothing: [[false, false], []]});
});

test("an answer that has ended keeps no bytes", async () => {
  setFlagsFromString("--expose-gc");
  const collect = runInNewContext("gc"), {concat} = Buffer;
  const later = () => new Promise(resolve => setTimeout(resolve, 2));
  const server = http.createServer((request, response) => response.setHeader("content-encoding", request.url.slice(1)).end("x".repeat(20_000)));
  await new Promise(resolve => server.listen(0, "127.0.0.1", resolve));
  const seen = {}, ended = [];
  let answer;
  Buffer.concat = (...input) => {
    const bytes = concat(...input);
    if (bytes.length === 20_000) answer = new WeakRef(bytes);
    return bytes;
  };
  try {
    for (const [name, end, encoding] of [
      ["cancel", response => response.body.cancel()],
      ["abort", (response, aborter) => aborter.abort()],
      ["no gzip", response => response.text().catch(() => {}), "gzip"],
      ["nothing", () => {}],
    ]) {
      const aborter = new AbortController();
      const response = await fetch(`http://127.0.0.1:${server.address().port}/${encoding ?? "identity"}`, {signal: aborter.signal});
      const bytes = answer;
      ended.push(response, aborter);
      await end(response, aborter);
      for (let round = 0; round < 10 && bytes.deref(); round++) {
        await later();
        collect();
      }
      seen[name] = bytes.deref() === undefined;
    }
  } finally {
    Buffer.concat = concat;
    server.close();
  }
  assert.deepEqual(seen, {cancel: true, abort: true, "no gzip": true, nothing: false});
  assert.equal(ended.length, 8); // They are all still there.
});

// Node.js sends while it reads. If it has a connection, it reads on after the
// abort. The layer connects after the last byte, so it can stop.
test("fetch reads no more of a request body once its signal has aborted", async () => {
  const controller = new AbortController();
  let pulls = 0, cancelled = false;
  const body = new ReadableStream({
    async pull(stream) {
      if (++pulls === 3) controller.abort(new RangeError("why"));
      await new Promise(resolve => setTimeout(resolve, 1));
      if (pulls < 50) stream.enqueue(new Uint8Array(1)); else stream.close();
    },
    cancel() { cancelled = true; },
  }, {highWaterMark: 0});
  await assert.rejects(fetch("http://127.0.0.1:1", {method: "POST", body, duplex: "half", signal: controller.signal}), {name: "RangeError", message: "why"});
  await new Promise(resolve => setTimeout(resolve, 30));
  assert.deepEqual([pulls, cancelled], [3, false]);
  // A source that fails to cancel changes nothing.
  const broken = new ReadableStream({cancel() { cancelled = true; throw new Error("broken"); }});
  await assert.rejects(fetch("http://127.0.0.1:1", {method: "POST", body: broken, duplex: "half", signal: controller.signal}), {name: "RangeError", message: "why"});
  await new Promise(resolve => setTimeout(resolve, 5));
  assert.equal(cancelled, true);
});

test("fetch sends no request after its signal has aborted, and tells the length of an empty body", async () => {
  const seen = [];
  const server = http.createServer((request, response) => response.end("x"));
  await new Promise(resolve => server.listen(0, "127.0.0.1", resolve));
  const {request} = http;
  try {
    for (let steps = 0; steps < 24; steps++) {
      const controller = new AbortController();
      http.request = (...input) => {
        seen.push(controller.signal.aborted);
        return request(...input);
      };
      const body = new ReadableStream({async pull(stream) {
        stream.close();
        for (let step = 0; step < steps; step++) await undefined;
        controller.abort(new RangeError("why"));
      }}, {highWaterMark: 0});
      await assert.rejects(fetch(`http://127.0.0.1:${server.address().port}`, {method: "POST", body, duplex: "half", signal: controller.signal}), {name: "RangeError", message: "why"}, `${steps} steps`);
    }
    // The last of these aborts come after the request.
    assert.ok(seen.length > 0 && seen.length < 24, `${seen.length} requests`);
    assert.ok(!seen.includes(true));
    // The client of the runtime sends only the headers that it gets.
    const lengths = [];
    http.request = (...input) => {
      lengths.push(input[1].headers["content-length"]);
      return request(...input);
    };
    for (const method of ["GET", "POST", "PUT", "PATCH", "DELETE"]) await (await fetch(`http://127.0.0.1:${server.address().port}`, {method})).text();
    assert.deepEqual(lengths, [undefined, "0", "0", "0", undefined]);
    // Node.js waits for ever here.
    await assert.rejects(fetch(`http://127.0.0.1:${server.address().port}`, {method: "POST", body: "abc", headers: {"content-length": "0"}}), ({cause}) => cause.code === "UND_ERR_REQ_CONTENT_LENGTH_MISMATCH");
  } finally {
    http.request = request;
    server.close();
  }
});

test("fetch fails for an answer that breaks off and closes a request that is aborted", async () => {
  const closed = [];
  const server = http.createServer((request, response) => {
    if (request.url === "/late") return request.socket.on("close", () => closed.push("late"));
    response.writeHead(200, {"content-length": 9});
    response.write("abc", () => setTimeout(() => response.destroy(), 5));
  });
  await new Promise(resolve => server.listen(0, "127.0.0.1", resolve));
  const origin = `http://127.0.0.1:${server.address().port}`;
  try {
    await assert.rejects(fetch(origin), {name: "TypeError", message: "fetch failed"});
    await assert.rejects(fetch(`${origin}/late`, {signal: AbortSignal.timeout(20)}), {name: "TimeoutError"});
    await new Promise(resolve => setTimeout(resolve, 20));
    assert.deepEqual(closed, ["late"]);
  } finally {
    server.close();
  }
});

// The emulator's URL splits an address and changes nothing but `href`.
class PlainURL {
  constructor(input) {
    const [, protocol, credentials = "", host, pathname, search = "", hash = ""] = /^([a-z]+:)\/\/(?:([^/@]*)@)?([^/?#]*)([^?#]*)(\?[^#]*)?(#.*)?$/i.exec(input) ?? [];
    if (!protocol) throw new TypeError("Invalid URL");
    Object.assign(this, {protocol: protocol.toLowerCase(), username: credentials, password: "", host, pathname: pathname || "/", search, hash, href: "changed"});
  }
}
test("addresses are right with the emulator's URL", async () => {
  const native = URL;
  const server = http.createServer((request, response) => {
    const to = new native(`http://server${request.url}`).searchParams.get("to");
    if (to === null) return response.setHeader("content-type", "text/plain").end(request.url);
    response.writeHead(302, {location: to}).end();
  });
  await new Promise(resolve => server.listen(0, "127.0.0.1", resolve));
  const host = `127.0.0.1:${server.address().port}`;
  const texts = ["https://x.example", "https://x.example/a/b/..", "https://x.example/a/b/.", "HTTPS://X.Example:443/a b/\u00e9?b=c=d&a=1&b=%20+ \u3042#p", "http://x.example:80/a/./b/../../c/..?", "http://x.example:81/..", "https://x.example/%7Ea?q=\"<>#\u00e9", "https://x.example/a/%2e%2E/b/.%2e/%2e/c/%2E./d?%2e%2e/#%2e", "https://x.example/a/b/%2e%2e", "https://x.example/a/%2E", "https://x.example/%2e%2e%2e/%2ea/a%2e%2e/...", "https://x.example/!\"$&'()*+,-.:;<=>@[]^_`{|}~?!\"$&'()*+,-./:;<=>?@[\\]^_`{|}~#!\"#$&'()*+,-./:;<=>?@[\\]^_`{|}~", "\0 \u001fhttps://x.example/a\u001f \0"];
  const joined = ["next", "http:/abs", "http:next", "/abs?q", "?a=b=c&d", "../../up", `//${host}/other`, `http://${host}/a?b`, "#part", "", "\\abs\\..\\c?d\\e", "%2e%2e/a/.%2E/%2e", "a\\b", "http:\\abs", `/\\${host}/other`, `\\\\${host}\\other`, `http:\\\\${host}\\a?b\\c`];
  globalThis.URL = PlainURL;
  try {
    assert.deepEqual(texts.map(text => new Request(text).url.replace(/\?$/, "")), texts.map(text => new native(text).href.replace(/\?$/, "")));
    assert.throws(() => new Request("http:///path"), {message: "Failed to parse URL from http:///path"});
    const names = ["%65xample.com", "ex%41mple.com:443", "EXAMPLE.com:", "b\u00fccher.example", "B%C3%9Ccher.example:8443", "\u65e5\u672c\u8a9e\u3002jp", "\uff25\uff38.example.", "%EF%BC%A5x.example", "\u0645\u062b\u0627\u0644.\u0625\u062e\u062a\u0628\u0627\u0631", "\ud83d\ude00a\ud83d\ude00b.example", "a\u00adb.example", "www.exa\u200bmple.com", "\ufeffexample.com", "\u2764\ufe0f.example", "example.\u0395\u039b\u039b\u0391\u03a3", "J\u030ca.x", "\u4ed6\u4eec\u4e3a\u4ec0\u4e48\u4e0d\u8bf4\u4e2d\u6587.x", "3\u5e74b\u7d44\u91d1\u516b\u5148\u751f.x", "pro\u010dprost\u011bnemluv\u00ed\u010desky.x", "a_b.example", "[::1]:8080"];
    assert.deepEqual(names.map(name => new Request(`https://${name}/a`).url), names.map(name => new native(`https://${name}/a`).href));
    for (const name of ["ex%2fample.com", "ex%zzample.com", "a%00b", "a%ffb", "%20", "a%3a80", "a%23b", "a%3fb", "a%5cb", "a%5bb", "a%5db", "a%5eb", "a%3eb", "a%25b", "a%7fb", "u%40b", "a<b", "a|b", "\u00ad"]) {
      assert.throws(() => new native(`https://${name}/`), TypeError, name);
      assert.throws(() => new Request(`https://${name}/`), {message: `Failed to parse URL from https://${name}/`});
    }
    const {normalize} = String.prototype;
    delete String.prototype.normalize; // The runtime could be without it.
    try {
      assert.equal(new Request("https://%65xample.com/a").url, "https://example.com/a");
    } finally {
      Object.defineProperty(String.prototype, "normalize", {value: normalize, writable: true, configurable: true});
    }
    const started = performance.now(), gap = " ".repeat(2e5);
    assert.equal(new Request(`https://x.example/a${gap}b`).url, `https://x.example/a${"%20".repeat(gap.length)}b`);
    assert.ok(performance.now() - started < 5000, "a long gap in an address takes too long");
    for (const to of joined) {
      const start = `http://${host}/dir/page?to=${encodeURIComponent(to)}`;
      const response = await fetch(start, {redirect: ["#part", ""].includes(to) ? "manual" : "follow"});
      if (response.status === 200) assert.deepEqual([response.url, await response.text()], [new native(to, start).href, new native(to, start).href.slice(`http://${host}`.length)]);
    }
    const {url} = await fetch(`http://${host}/dir/page?to=${encodeURIComponent(`//{u}:'p'@${host}/dir/page?to=next`)}`, {mode: "same-origin"});
    assert.equal(url, new native(`http://{u}:'p'@${host}/dir/next`).href);
    const same = await fetch(`http://${host}/dir/page?to=${encodeURIComponent(`//%31${host.slice(1)}/dir/own`)}`, {mode: "same-origin"});
    assert.deepEqual([same.url, same.type], [`http://${host}/dir/own`, "basic"]);
    await assert.rejects(fetch(`http://${host}/dir/page?to=${encodeURIComponent("#part")}`), error => error.cause.message === "redirect count exceeded");
  } finally {
    globalThis.URL = native;
    server.close();
  }
});
