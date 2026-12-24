// Compares the repaired stream and events modules with those of Node.js 24. The
// modules to repair are a double of the emulator's (node-stream-runtime.cjs).
import assert from "node:assert/strict";
import {readFileSync} from "node:fs";
import {createRequire} from "node:module";
import test from "node:test";

const require = createRequire(import.meta.url);
const path = "../../internal/aws/provision/node_stream.cjs";
const source = readFileSync(new URL(path, import.meta.url), "utf8");
const {cases, plain} = require("./node-stream-cases.cjs");
const expected = require("./node-stream-results.json");
const {drawn, hash} = require("./node-stream-drawn.cjs");
const hashes = require("./node-stream-drawn.json");
const native = ["node:stream", "node:stream/promises", "node:stream/consumers", "node:events"].map(name => require(name));

// Loads the file as a new runtime does. Its nextTick is a microtask.
function load({change = () => {}, stdout = {write() {}}, failed, tick} = {}) {
  delete require.cache[require.resolve("./node-stream-runtime.cjs")];
  const {stream: own, events} = require("./node-stream-runtime.cjs");
  const stream = change(own, events) ?? own;
  const before = snapshot([stream, stream.promises, events]);
  const nextTick = tick ?? ((action, ...values) => {
    const step = Promise.resolve().then(() => action(...values));
    if (failed) step.catch(failed);
  });
  const modules = {"node:stream": stream, "node:stream/promises": stream.promises, "node:events": events};
  const find = name => name in modules ? modules[name] : require(name);
  const module = {exports: {}};
  const process = {nextTick, stdout, stderr: {write() {}}};
  new Function("require", "module", "process", source)(find, module, process);
  modules["node:stream/consumers"] = module.exports.consumers;
  return {find, stream, events, process, before};
}

// Lists every property of the values, and of the classes and prototypes in them.
function snapshot(roots) {
  const seen = new Map();
  const visit = value => {
    if (value === null || !["object", "function"].includes(typeof value) || seen.has(value) || [Object.prototype, Function.prototype].includes(value)) return;
    seen.set(value, Object.getOwnPropertyDescriptors(value));
    for (const key of Reflect.ownKeys(value)) visit(Object.getOwnPropertyDescriptor(value, key).value);
    visit(Object.getPrototypeOf(value));
  };
  roots.forEach(visit);
  return seen;
}

test("the questions about a web stream get the answers of Node.js", async () => {
  const {stream} = load(), streams = [];
  for (const end of [() => {}, one => one.cancel(), one => one.getReader().read()]) {
    const one = new ReadableStream({start(controller) { controller.enqueue("a"); }});
    await end(one);
    streams.push(one);
  }
  streams.push(new ReadableStream({start(controller) { controller.error(new Error("x")); }}));
  for (const name of ["isReadable", "isErrored", "isDisturbed"]) {
    const answers = streams.map(one => native[0][name](one));
    assert.ok(answers.includes(true) && answers.includes(false));
    assert.deepEqual(streams.map(one => stream[name](one)), answers, name);
  }
});

test("changes nothing in Node.js", () => {
  const before = snapshot(native);
  require(path);
  const after = snapshot(native);
  assert.ok(before.size > 100);
  assert.deepEqual([...after.keys()], [...before.keys()]);
  for (const [value, properties] of after) {
    assert.deepEqual(Reflect.ownKeys(properties), Reflect.ownKeys(before.get(value)));
    for (const key of Reflect.ownKeys(properties)) {
      for (const [name, part] of Object.entries(properties[key])) assert.ok(Object.is(part, before.get(value)[key][name]), `${String(key)} ${name}`);
    }
  }
});

const observations = cases(load().find);
test("has a result for each case", () => assert.deepEqual(Object.keys(observations), Object.keys(expected)));
for (const [name, observe] of Object.entries(observations)) {
  test(`${name}: like Node.js`, {timeout: 10_000}, async () => assert.deepEqual(plain(await observe()), expected[name]));
}

// The order of ticks and promises matters here, so nextTick is the one of Node.js.
let caught;
const {stream: drawnStream} = load({tick: (action, ...values) => process.nextTick(() => {
  try {
    action(...values);
  } catch (error) {
    caught(error);
  }
})});
for (const [kind, wanted] of Object.entries(hashes)) {
  test(`drawn ${kind}: like Node.js`, {timeout: 60_000}, async () => {
    for (const [seed, value] of wanted.entries()) {
      const log = await drawn(drawnStream, kind, seed, listener => { caught = listener; });
      assert.equal(hash(log), value, `node test/lambda/node-stream-drawn.cjs ${kind} ${seed} shows what Node.js does instead of:\n${log.join("\n")}`);
    }
  });
}

test("changes no classes that it does not know", () => {
  const unchanged = ({stream, events, before}) => {
    const after = snapshot([stream, stream.promises, events]);
    return [...before].every(([value, properties]) => value === events || Reflect.ownKeys(properties).every(key => Object.is(properties[key].value, after.get(value)[key]?.value)));
  };
  assert.equal(unchanged(load()), false);
  // Writers of this runtime already wait.
  assert.ok(unchanged(load({change({Writable}) { Writable.prototype.write = () => false; }})));
  // The constructors of these keep their options elsewhere.
  for (const name of ["Readable", "Writable"]) {
    const hide = {set() {}, get() {}, configurable: true};
    assert.ok(unchanged(load({change(stream) { Object.defineProperty(stream[name].prototype, "_options", hide); }})), name);
  }
});

test("keeps events.once and events.on of the runtime", () => {
  const own = {once() {}, on() {}};
  const {events} = load({change(stream, one) { Object.assign(one, own); }});
  assert.deepEqual([events.once, events.on], [own.once, own.on]);
});

test("gives the consumers that the layer exports", () => {
  // The names in node.go. A Node.js before 24 has no `bytes`.
  assert.deepEqual(Object.keys(load().find("node:stream/consumers")).sort(), ["arrayBuffer", "blob", "buffer", "bytes", "json", "text"]);
});

test("refuses web streams and blobs by name", async () => {
  const {stream} = load(), {Readable, PassThrough, Duplex} = stream;
  const web = [new ReadableStream(), new WritableStream(), new TransformStream()];
  const refused = name => new RegExp(`does not support web streams in stream\\.${name}$`);
  for (const one of web) {
    assert.throws(() => stream.finished(one, () => {}), refused("finished"));
    assert.throws(() => Duplex.from(one), refused("Duplex\\.from"));
    for (const parts of [[new PassThrough(), one], [one, new PassThrough()]]) assert.throws(() => stream.compose(...parts), refused("compose"));
    assert.throws(() => stream.addAbortSignal(new AbortController().signal, one), refused("addAbortSignal"));
    assert.throws(() => stream.pipeline(Readable.from(["a"]), one, () => {}), refused("pipeline"));
    await assert.rejects(stream.promises.pipeline(Readable.from(["a"]), one), refused("pipeline"));
  }
  for (const one of web.slice(1)) assert.throws(() => stream.pipeline(one, new PassThrough(), () => {}), refused("pipeline"));
  assert.throws(() => Duplex.from({writable: new WritableStream()}), refused("Duplex\\.from"));
  assert.throws(() => Duplex.from(new Blob(["a"])), /does not support a Blob in stream\.Duplex\.from$/);
  const {readable, writable} = new TransformStream();
  writable.getWriter().write("web").catch(() => {});
  assert.equal(await stream.promises.pipeline(readable, async values => { for await (const value of values) return value; }), "web");
});

test("ends the invocation with an error that nobody listens for", async () => {
  const failures = [];
  const {stream} = load({failed: error => failures.push(error.message)});
  const closed = [];
  new stream.Readable({read() {}}).on("close", () => closed.push("close")).destroy(new Error("lost"));
  const heard = new stream.Readable({read() {}});
  heard.on("error", () => {});
  heard.destroy(new Error("heard"));
  await new Promise(resolve => setTimeout(resolve, 5));
  assert.deepEqual([failures, closed], [["lost"], []]);
});

test("decodes a response of the runtime once", async () => {
  // The runtime itself encodes the body of a response that has an `_encoding`.
  const {stream} = load();
  const deliver = (one, bytes) => {
    one.push(one._encoding ? bytes.toString(one._encoding) : bytes);
    one.push(null);
  };
  for (const encoding of ["utf8", "hex", "base64"]) {
    const response = new stream.Readable({});
    response.setEncoding(encoding);
    deliver(response, Buffer.from("日本"));
    assert.deepEqual(await response.toArray(), [Buffer.from("日本").toString(encoding)]);
  }
});

test("writes to the response stream of the runtime", async () => {
  // It loses bytes that come with the encoding "buffer".
  const {stream} = load(), seen = [];
  const write = (chunk, encoding, done) => { seen.push([String(chunk), encoding]); setTimeout(done, 1); };
  const response = Object.assign(new stream.Writable({write}), {setContentType() {}});
  response.write("a");
  response.write(Buffer.from("b"));
  await stream.promises.pipeline(stream.Readable.from(["c"]), response);
  await stream.promises.pipeline(stream.Readable.from(["d"]), new stream.Writable({write}));
  assert.deepEqual(seen, [["a", undefined], ["b", undefined], ["c", undefined], ["d", "buffer"]]);
});

test("a pipe of older code leaves the output open", () => {
  const log = [], stdout = Object.assign(new (require("node:events"))(), {writable: true, write: chunk => log.push(chunk), end: () => log.push("end"), destroy: () => log.push("destroy")});
  const {stream} = load({stdout});
  for (const name of ["end", "close"]) {
    const one = new stream.Stream();
    assert.equal(one.pipe(stdout), stdout);
    one.emit("data", name);
    one.emit(name);
  }
  assert.deepEqual(log, ["end", "close"]);
});

test("does not make a class of a stream module that is a function", () => {
  const {stream} = load({change: own => Object.assign(function Own() {}, own)});
  assert.deepEqual([stream.Stream === stream.Readable, Object.hasOwn(stream, "call"), Object.hasOwn(stream, "apply"), Object.hasOwn(stream, Symbol.hasInstance)], [true, false, false, false]);
});

test("writes to the output of the process and leaves it open", async () => {
  // The runtime's process.stdout has no method besides write.
  const seen = [], stdout = {write(chunk) { seen.push(String(chunk)); }};
  const {stream} = load({stdout}), {Readable} = stream;
  await stream.promises.pipeline(Readable.from(["a"]), stdout);
  await new Promise((resolve, reject) => {
    assert.equal(stream.pipeline(Readable.from(["b"]), stdout, error => error ? reject(error) : resolve()), stdout);
  });
  const one = new Readable({read() {}});
  assert.equal(one.pipe(stdout), stdout);
  one.push("c");
  await new Promise(resolve => setTimeout(resolve, 5));
  one.unpipe(stdout);
  one.push("d");
  one.push(null);
  await new Promise(resolve => setTimeout(resolve, 5));
  assert.deepEqual([seen, one.readableLength], [["a", "b", "c"], 1]);
});

test("leaves an output that is a stream open", async () => {
  for (const name of ["stdout", "stderr"]) {
    const runtime = load(), {Readable, Writable, promises} = runtime.stream, seen = [];
    const output = runtime.process[name] = new Writable({write(chunk, encoding, done) { seen.push(String(chunk)); done(); }});
    Readable.from(["a"]).pipe(output);
    await promises.pipeline(Readable.from(["b"]), output);
    await new Promise(resolve => setTimeout(resolve, 5));
    assert.deepEqual([seen, output.writableEnded, output.destroyed], [["a", "b"], false, false]);
  }
});

test("tells an error of a sink that nobody listens to", async () => {
  const failures = [], {stream} = load({failed: error => failures.push(error.message)});
  for (const autoDestroy of [true, false]) {
    const sink = new stream.Writable({autoDestroy, write(chunk, encoding, done) { done(new Error(`sink ${autoDestroy}`)); }});
    stream.Readable.from(["a"]).pipe(sink);
    await new Promise(resolve => setTimeout(resolve, 5));
  }
  // Code can also emit such an error itself.
  const sink = new stream.Writable({write() {}});
  new stream.Readable({read() {}}).pipe(sink);
  sink.emit("error", new Error("own"));
  await new Promise(resolve => setTimeout(resolve, 5));
  assert.deepEqual([failures, sink.destroyed], [["sink true", "sink false", "own"], true]);
});
