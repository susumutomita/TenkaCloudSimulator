// Observations of the stream and events modules. node-stream.test.mjs makes them
// with the repaired modules and compares them with node-stream-results.json,
// which Node.js 24.19.0 wrote with this file:
//
//   node test/lambda/node-stream-cases.cjs > test/lambda/node-stream-results.json
//
// A function of the emulator can make them too. `load` is its require.
"use strict";

const cases = load => {
  const stream = load("node:stream"), promises = load("node:stream/promises"), consumers = load("node:stream/consumers"), events = load("node:events");
  const {Readable, Writable, Transform, PassThrough, Duplex} = stream;
  const none = () => {};
  const wait = (time = 5) => new Promise(resolve => setTimeout(resolve, time));
  const source = (...values) => Readable.from(values);
  const bytes = (...values) => {
    const one = new Readable({read() {}});
    for (const value of values) one.push(value);
    one.push(null);
    return one;
  };
  // Gives one chunk for each call of read.
  const steps = (values, options) => {
    let at = 0;
    return new Readable({...options, read() { this.push(at < values.length ? values[at++] : null); }});
  };
  const sink = (list, options) => new Writable({...options, write(chunk, encoding, done) { list.push(String(chunk)); done(); }});
  const slow = (list, options) => new Writable({...options, write(chunk, encoding, done) { setTimeout(() => { list.push(String(chunk)); done(); }, 1); }});
  const upper = () => new Transform({transform(chunk, encoding, done) { done(null, String(chunk).toUpperCase()); }});
  const text = async one => { let all = ""; for await (const chunk of one) all += chunk; return all; };
  const show = error => error ? `${error.name} ${error.code ?? error.message}` : error;
  const failure = async promise => { try { return ["value", await promise]; } catch (error) { return show(error); } };
  const piped = (...stages) => new Promise((resolve, reject) => stream.pipeline(...stages, (error, value) => error ? reject(error) : resolve(value)));
  // Runs `ask` against a server that answers with `answer`.
  const served = async (answer, ask) => {
    const http = load("node:http"), server = http.createServer(answer);
    await new Promise((resolve, reject) => server.on("error", reject).listen(0, "127.0.0.1", resolve));
    try {
      return await new Promise((resolve, reject) => ask({http, options: {host: "127.0.0.1", port: server.address().port}, resolve, reject}));
    } finally {
      server.close();
    }
  };
  const keys = (request, response) => { response.setHeader("content-type", "application/json"); response.end('{"keys":["あ"]}'); };
  // Records the events of a stream under a prefix.
  const follow = (list, one, prefix = "", names = ["end", "prefinish", "finish", "drain", "error", "close", "pipe", "unpipe"]) => {
    for (const name of names) one.on(name, value => list.push(prefix + name + (name === "error" ? ` ${value.message}` : "")));
    return one;
  };
  const fails = message => new RangeError(message);

  return {
    // ---- the module as a class
    "a class that inherits from the module": async () => {
      const {inherits} = load("node:util"), list = [];
      const made = ["call", "apply", "none"].map(way => {
        function Old() {
          if (way === "call") stream.call(this);
          if (way === "apply") stream.apply(this, []);
          this.readable = true;
        }
        inherits(Old, stream);
        return new Old();
      });
      for (const one of made) {
        one.pipe(sink(list, {objectMode: true}));
        one.emit("data", "a");
        one.emit("end");
      }
      await wait();
      return [list, made.map(one => [one instanceof stream, one instanceof events.EventEmitter, one.readable])];
    },
    "a pipe of older code": async () => {
      const old = more => Object.assign(new stream.Stream(), {readable: true}, more), log = [];
      const pausing = old({pause() { log.push("pause"); }, resume() { log.push("resume"); }}), full = follow(log, slow(log, {highWaterMark: 1}));
      log.push(pausing.pipe(full) === full);
      for (const value of ["a", "b"]) pausing.emit("data", value);
      await wait(20);
      for (const name of ["end", "close", "end"]) pausing.emit(name);
      await wait();
      log.push(["data", "end", "close", "error"].map(name => pausing.listenerCount(name)), ["drain", "error", "close"].map(name => full.listenerCount(name)));
      const ways = {
        "stays open": [{end: false}, (one, to) => { one.emit("data", "c"); one.emit("end"); one.emit("data", "lost"); to.write("d"); }],
        "closes early": [undefined, one => { one.emit("data", "e"); one.emit("close"); one.emit("end"); }],
        "closed sink": [undefined, (one, to) => to.destroy()],
        "ended sink": [undefined, (one, to) => { to.end(); one.emit("data", "f"); }],
        "no pause": [undefined, one => { for (const value of ["g", "h"]) one.emit("data", value); }, {highWaterMark: 1}],
        "error": [undefined, one => one.emit("error", fails("source"))],
        "error with a listener": [undefined, one => { one.on("error", error => log.push(`heard ${error.message}`)); one.emit("error", fails("source")); one.emit("data", "lost"); }],
      };
      for (const [name, [options, act, more]] of Object.entries(ways)) {
        log.push(name);
        const one = old(), to = follow(log, sink(log, more));
        one.pipe(to, options);
        try { act(one, to); } catch (error) { log.push(show(error)); }
        await wait();
        log.push([one.listenerCount("data"), one.listenerCount("error"), to.destroyed, to.writableEnded]);
      }
      return log;
    },
    "a pipe between streams of older code": async () => {
      const log = [], fields = {pause: () => log.push("pause"), resume: () => log.push("resume"), end: () => log.push("end"), destroy: () => log.push("destroy"), write(value) { log.push(value); return value !== "full"; }};
      const old = (names, more) => Object.assign(new stream.Stream(), {readable: true, writable: true, write: fields.write}, Object.fromEntries(names.map(name => [name, fields[name]])), more);
      const all = Object.keys(fields), few = ["end"];
      for (const [from, to, more, act] of [
        [all, all, {}, one => one.emit("data", "full")],
        [few, few, {}, one => one.emit("data", "full")],
        [all, all, {readable: false}, () => {}],
        [all, all, {}, one => { one.once("end", () => one.emit("end")); one.emit("end"); one.emit("close"); }],
        [all, all, {}, one => { one.prependListener("close", () => { if (one.readable) { one.readable = false; one.emit("end"); } }); one.emit("close"); }],
        [few, few, {}, one => one.emit("close")],
        [all, all, {}, (one, sink) => { sink.writable = false; one.emit("data", "lost"); }],
        [all, all, {}, (one, sink) => sink.emit("error", fails("sink"))],
        [all, all, {}, (one, sink) => { sink.on("error", error => log.push(`heard ${error.message} ${sink.listenerCount("error")}`)); sink.emit("error", fails("sink")); }],
        [all, all, {}, (one, sink) => { sink.on("error", () => log.push(sink.listenerCount("error"))); one.pipe(sink); sink.emit("error", fails("sink")); }],
      ]) {
        const one = old(from, more), sink = old(to);
        one.pipe(sink);
        try {
          act(one, sink);
          sink.emit("drain");
        } catch (error) {
          log.push(show(error));
        }
        log.push([one, sink].map(part => ["data", "drain", "close", "error"].map(name => part.listenerCount(name))));
      }
      return log;
    },
    "a class that extends Stream": async () => {
      class Own extends stream.Stream {}
      const one = new Own();
      return [one instanceof Own, one instanceof stream, source("a") instanceof Own, sink([]) instanceof Own, typeof one.pipe, one instanceof events.EventEmitter];
    },
    "instances of the module": async () => [source("a"), sink([]), new Duplex({read() {}, write() {}}), upper(), new PassThrough(), new events.EventEmitter(), {}, null, undefined, 1, stream, Readable]
      .map(value => [value instanceof stream, value instanceof stream.Stream]),
    // ---- wrong and unusual arguments
    "wrong arguments": async () => {
      const list = [], signal = new AbortController().signal, emitter = new events.EventEmitter();
      const calls = {
        constructor: [() => new Readable({signal: {}}), () => new Writable({signal: null})],
        addAbortSignal: [1, {}].map(value => () => stream.addAbortSignal(value, source("a"))).concat(() => stream.addAbortSignal(signal, {}), () => stream.addAbortSignal(signal, null)),
        finished: [() => stream.finished(source("a")), () => stream.finished(source("a"), {}, 1), () => stream.finished(source("a"), [], () => {}), () => stream.finished(source("a"), 1, () => {}), () => stream.finished(source("a"), {signal: 1}, () => {}), () => stream.finished({}, () => {}), () => stream.finished(null, () => {})],
        pipeline: [() => stream.pipeline(source("a"), sink([])), () => stream.pipeline(() => {}), () => stream.pipeline(source("a"), () => {}), () => stream.pipeline({}, sink([]), () => {}), () => stream.pipeline(source("a"), {}, () => {}), () => stream.pipeline(() => 1, sink([]), () => {})],
        compose: [() => stream.compose(), () => stream.compose(sink([]), sink([])), () => stream.compose(source("a"), source("b")), () => source("a").compose(source("b")), () => source("a").compose(upper(), 1)],
        from: [1, null, {}].flatMap(value => [() => Readable.from(value), () => Duplex.from(value)]),
        on: [1, null, []].map(value => () => events.on(emitter, "x", value)).concat([{signal: 1}, {highWaterMark: 0}, {highWaterMark: 1.5}, {lowWaterMark: 0}, {lowWaterMark: 0.5}].map(value => () => events.on(emitter, "x", value)), () => events.on({}, "x")),
        once: [1, null, [], {signal: 1}].map(value => () => events.once(emitter, "x", value)).concat(() => events.once({}, "x")),
        encoding: [() => sink([]).setDefaultEncoding("x"), () => sink([]).write("a", "x"), () => sink([]).write(1), () => sink([]).write(null), () => bytes("a").setEncoding("x")],
        mark: [() => new Readable({highWaterMark: -1}), () => new Duplex({readableHighWaterMark: 1.5}), () => stream.setDefaultHighWaterMark(false, -1), () => stream.setDefaultHighWaterMark(false, 1.5), () => bytes("a").read(2 ** 31)],
        iterator: [1, null].map(value => () => source("a").iterator(value)),
      };
      for (const [name, checks] of Object.entries(calls)) {
        for (const check of checks) {
          let result;
          try {
            result = check();
            if (typeof result?.then === "function") result = await result;
            result = typeof result;
          } catch (error) {
            result = `${error.name} ${error.code}`;
          }
          list.push([name, result]);
        }
      }
      return list;
    },
    "unusual marks and encodings": async () => {
      const both = new Duplex({highWaterMark: 5, readableHighWaterMark: 6, writableHighWaterMark: 7}), sides = new Duplex({readableHighWaterMark: 6, writableObjectMode: true});
      const seen = [], hex = new Readable({defaultEncoding: "hex", read() {}}), coded = new Readable({read() {}}).setEncoding("hex");
      hex.push("6162");
      coded.push(Buffer.from("a"), "utf8");
      coded.push("b", "latin1");
      coded.unshift("c", "utf8");
      const one = new Writable({defaultEncoding: "latin1", decodeStrings: false, write(chunk, encoding, done) { seen.push([chunk, encoding]); done(); }});
      one.write("a");
      one.setDefaultEncoding("HEX").write("61");
      stream.setDefaultHighWaterMark(true, 0);
      const none = new Readable({objectMode: true}).readableHighWaterMark;
      stream.setDefaultHighWaterMark(true, 16);
      return [both.readableHighWaterMark, both.writableHighWaterMark, sides.readableHighWaterMark, sides.writableHighWaterMark, sides.readableObjectMode, String(hex.read()), coded.read(), seen, none];
    },
    "characters in other encodings": async () => {
      const list = [];
      for (const [encoding, bytes] of [["utf16le", Buffer.from("a😀b", "utf16le")], ["base64", Buffer.from("abcdefgh")], ["latin1", Buffer.from("é", "latin1")], ["utf8", Buffer.from("aé日😀")]]) {
        for (const size of [1, 2, 3, 5]) {
          const one = new Readable({read() {}}).setEncoding(encoding), parts = [];
          one.on("data", part => parts.push(part));
          for (let at = 0; at < bytes.length; at += size) one.push(bytes.subarray(at, at + size));
          one.push(null);
          await wait();
          // The decoder of Node.js can split a pair of surrogates.
          list.push(encoding === "utf16le" ? parts.join("") : parts);
        }
      }
      return list;
    },
    "callbacks of destroy": async () => {
      const list = [], one = sink([]), tell = name => (...values) => list.push([name, values.length, show(values[0])]);
      one.on("error", () => {});
      one.destroy(fails("x"), tell("first"));
      one.destroy(null, tell("second"));
      const other = new PassThrough();
      other.destroy(null, tell("third"));
      await wait();
      return list;
    },
    "the fields that code sets": async () => {
      const list = [];
      for (const field of ["readable", "writable", "destroyed"]) {
        const one = new PassThrough();
        one[field] = false;
        list.push([one.readable, one.writable, one.destroyed]);
        one[field] = true;
        list.push([one.readable, one.writable, one.destroyed]);
      }
      const one = bytes("a");
      one.readableFlowing = false;
      one.on("data", () => list.push("data"));
      await wait();
      const bare = Object.create(Readable.prototype);
      return [list, one.readableFlowing, one.isPaused(), one.resume().isPaused(), one.pause().isPaused(), typeof bare.destroyed];
    },
    "listeners that are removed": async () => {
      const list = [];
      for (const names of [["readable"], ["data"], []]) {
        const one = new Readable({read() {}});
        one.on("readable", () => {});
        if (names.length > 0) one.on("data", chunk => list.push(String(chunk)));
        one.removeAllListeners(...names);
        await wait();
        one.push("a");
        await wait();
        list.push([one.readableFlowing, one.readableLength, one.listenerCount("data")]);
      }
      return list;
    },

    // ---- streams of other kinds
    "what the predicates tell of a value": async () => {
      const ended = source(), late = bytes("a"), finishing = sink([]), broken = sink([]), half = new Duplex({readable: false, write(chunk, encoding, done) { done(); }}), read = new Duplex({writable: false, read() {}});
      ended.resume();
      finishing.end();
      broken.on("error", () => {}).destroy(fails("b"));
      const old = Object.assign(new events.EventEmitter(), {readable: true, writable: true, pipe() {}, write() {}, end() {}});
      const values = {
        nothing: undefined, null: null, text: "a", object: {}, flags: {readable: true, writable: true}, writes: {write() {}, on() {}, writable: true}, reads: {pipe() {}, on() {}, readable: true}, deaf: {pipe() {}, write() {}, readable: true, writable: true},
        emitter: new events.EventEmitter(), old, half, read, late, waiting: bytes("a"), full: slow([]), broken, finishing, through: new PassThrough(), ended,
      };
      late.read();
      values.full.write("a");
      const tell = () => Object.entries(values).map(([name, value]) => [name, ...["isReadable", "isWritable", "isErrored", "isDisturbed", "isDestroyed"].map(ask => stream[ask]?.(value))]);
      const now = tell();
      await wait(10);
      return [now, tell()];
    },
    "a Duplex is a Writable": async () => {
      class Own extends Writable {}
      const one = new Duplex();
      return [one instanceof Writable, one instanceof Readable, one instanceof Own, one instanceof Transform, new Own() instanceof Writable, new Readable() instanceof Writable, {} instanceof Writable, null instanceof Writable];
    },
    "a pipeline into a sink of another kind": async () => {
      const result = [];
      for (const kind of ["finish", "close", "error", "early"]) {
        const list = [], old = new events.EventEmitter();
        Object.assign(old, {
          writable: true, write(chunk) { list.push(String(chunk)); if (kind === "error") setTimeout(() => old.emit("error", fails("old")), 1); if (kind === "early") setTimeout(() => old.emit("close"), 1); return kind !== "finish" || (setTimeout(() => old.emit("drain"), 1), false); },
          end() { list.push("end"); old.writable = false; if (kind === "finish" || kind === "close") setTimeout(() => old.emit(kind), 1); }, destroy(error) { list.push(`destroy ${show(error)}`); },
        });
        result.push([kind, list, await failure(piped(kind === "early" || kind === "error" ? new Readable({read() { if (!this.given) this.push("a"); this.given = true; }}) : source("a", "b"), old))]);
        await wait();
      }
      return result;
    },
    "a request of another kind": async () => {
      const result = [];
      for (const kind of ["complete", "abort", "late", "asked"]) {
        const list = [], request = new events.EventEmitter(), inner = new events.EventEmitter();
        Object.assign(request, {writable: true, setHeader() {}, abort() { list.push("abort"); request.emit("abort"); }, write(chunk) { list.push(String(chunk)); return true; }, end() { list.push("end"); }});
        if (kind !== "late") request.req = inner;
        stream.finished(request, {readable: false}, error => list.push(show(error)));
        if (kind === "late") {
          request.req = inner;
          request.emit("request");
          inner.emit("finish");
        } else if (kind === "abort") stream.pipeline(new Readable({read() { this.destroy(fails("source")); }}), request, error => list.push(["over", show(error)]));
        else if (kind === "asked") inner.emit("finish");
        else request.emit("complete");
        await wait();
        result.push([kind, list]);
      }
      return result;
    },
    "wrap holds an old stream back": async () => {
      const list = [], old = Object.assign(new events.EventEmitter(), {pause() { list.push("pause"); }, resume() { list.push("resume"); }, name() { return this === old; }, read: 1, count: 2});
      const one = new Readable({highWaterMark: 2}).wrap(old);
      old.emit("data", "a");
      list.push("one");
      old.emit("data", "bcd");
      old.emit("data", "e");
      list.push(String(one.read()), one.name(), typeof one.read, one.count);
      await wait();
      old.emit("end");
      one.on("data", chunk => list.push(String(chunk))).on("end", () => list.push("ended"));
      await wait();
      return list;
    },
    "wrap passes errors and the end": async () => {
      const list = [];
      for (const [name, value] of [["error", fails("old")], ["close"], ["destroy"]]) {
        const old = new events.EventEmitter(), one = follow(list, new Readable().wrap(old), `${name} `);
        old.emit(name, value);
        await wait();
        list.push(one.destroyed);
      }
      const old = Object.assign(new events.EventEmitter(), {destroy(error) { list.push(["old", show(error)]); }, objectMode: false}), one = Readable.wrap(old);
      one.on("error", () => {}).destroy(fails("w"));
      await wait();
      return [list, one.readableObjectMode, one.closed, Readable.wrap(new events.EventEmitter()).readableObjectMode];
    },

    // ---- the order of events
    "unshift to a listener that waits": async () => {
      const one = new Readable({read() {}}), list = [];
      one.on("data", chunk => list.push(String(chunk)));
      await wait();
      one.unshift("a");
      list.push("unshift", one.readableLength);
      return list;
    },
    "data that is read while a stream closes": async () => {
      const list = [];
      for (const error of [undefined, fails("d")]) {
        const one = new Readable({read() {}, destroy(cause, done) { setTimeout(done, 2, cause); }});
        one.push("ab");
        one.pause().on("data", chunk => list.push(String(chunk))).on("error", none => list.push(none.message));
        one.destroy(error);
        list.push(String(one.read(1)));
        await wait(10);
        list.push(String(one.read(1)));
      }
      return list;
    },
    "data beside a readable listener that has just left": async () => {
      const one = new Readable({read() {}}), leave = () => {};
      one.on("readable", leave);
      await wait();
      one.removeListener("readable", leave).on("data", () => {});
      const {readableFlowing} = one;
      await wait();
      return [readableFlowing, one.readableFlowing];
    },
    "the write callbacks of two streams": async () => {
      const list = [], one = sink([]), other = sink([]), same = () => list.push("same");
      one.write("a", () => list.push("a"));
      other.write("x", () => list.push("x"));
      one.write("b", () => list.push("b"));
      other.write("y", () => list.push("y"));
      one.write("c", same);
      other.write("z", () => list.push("z"));
      one.write("d", same);
      one.write("e");
      one.end(value => list.push(value));
      list.push(one.writableNeedDrain, one.writableLength);
      await wait();
      one.end(value => list.push(value.code));
      await wait();
      return list;
    },
    "prefinish of a transform with its own final": async () => {
      const list = [], one = new Transform({transform(chunk, encoding, done) { done(null, chunk); }, final(done) { list.push("final"); done(); }, flush(done) { list.push("flush"); done(null, "f"); }});
      follow(list, one).on("data", chunk => list.push(String(chunk)));
      one.end("a");
      await wait();
      return list;
    },
    "writableAborted": async () => {
      const list = [];
      for (const one of [sink([]), sink([], {autoDestroy: false}), new PassThrough({autoDestroy: false})]) {
        one.on("error", () => {});
        list.push(one.writableAborted);
        one.end();
        one.write("late");
        list.push(one.writableAborted);
        await wait();
        list.push(one.writableAborted);
      }
      const closed = sink([]);
      closed.destroy();
      return [...list, closed.writableAborted];
    },
    "the encoding of objects": async () => {
      const list = [], one = new Writable({objectMode: true, write(chunk, encoding, done) { list.push([chunk, encoding]); done(); }});
      one.write("a");
      one.write("b", () => {});
      one.write("c", "hex");
      one.end("d", () => {});
      await wait();
      return list;
    },

    // ---- pipeline
    "pipeline calls back once with the first error": async () => {
      const calls = [];
      stream.pipeline(source("a", "b"), async function* (input) { for await (const chunk of input) { yield chunk; throw fails("middle"); } }, new Writable({write(chunk, encoding, done) { done(fails("sink")); }}), error => calls.push(show(error)));
      await wait(20);
      return calls;
    },
    "pipeline tells each stream about an error": async () => {
      const list = [], one = follow(list, steps(["a", "b"]), "source "), last = follow(list, sink([]), "sink ");
      const middle = follow(list, new Transform({transform(chunk, encoding, done) { done(fails("m")); }}), "middle ");
      list.push(await failure(piped(one, middle, last)));
      await wait();
      return [list.filter(entry => !/pipe/.test(entry)), one.destroyed, middle.destroyed, last.destroyed];
    },
    "pipeline to a function that stops early": async () => {
      const one = steps(["a", "b", "c"]);
      const value = await piped(one, async input => { for await (const chunk of input) return `first ${chunk}`; });
      await wait();
      return [value, one.destroyed, show(one.errored)];
    },
    "pipeline to a function that reads nothing": async () => {
      const one = steps(["a", "b"]);
      const value = await piped(one, async () => 7);
      await wait();
      return [value, one.destroyed];
    },
    "pipeline to a function without a value": async () => piped(source("a"), async input => { for await (const chunk of input) void chunk; }),
    "pipeline to a function that fails later": async () => {
      const one = steps(["a", "b"]);
      return [await failure(piped(one, async input => { for await (const chunk of input) if (String(chunk) === "b") throw fails("late"); })), one.destroyed];
    },
    "pipeline to a function gets the error of the source": async () => {
      const seen = [];
      const result = await failure(piped(new Readable({read() { this.push("a"); this.destroy(fails("source")); }}), async input => { try { for await (const chunk of input) seen.push(String(chunk)); } catch (error) { seen.push(show(error)); throw error; } }));
      return [result, seen];
    },
    "pipeline returns a stream with the value of a function": async () => {
      let done;
      const over = new Promise(resolve => { done = resolve; });
      const result = stream.pipeline(source("a", "b"), async input => `${await text(input)}!`, (...values) => done(values.length));
      const values = await result.toArray();
      return [values, await over];
    },
    "pipeline of many bytes in small steps": async () => {
      const chunk = Buffer.alloc(50_000, 7), seen = {bytes: 0, most: 0};
      const last = new Writable({highWaterMark: 100_000, write(part, encoding, done) { seen.bytes += part.length; seen.most = Math.max(seen.most, last.writableLength); setImmediate(done); }});
      await piped(steps(Array(60).fill(chunk)), new PassThrough(), last);
      return [seen.bytes, seen.most <= 200_000];
    },
    "pipeline of many bytes to a function": async () => piped(steps(Array(40).fill(Buffer.alloc(70_000, 1))), new PassThrough(), async input => { let size = 0; for await (const part of input) size += part.length; return size; }),
    "pipeline of many objects": async () => piped(Readable.from(Array.from({length: 3000}, (_, at) => at)), async function* (input) { for await (const value of input) yield value * 2; }, async input => { let sum = 0; for await (const value of input) sum += value; return sum; }),
    "pipeline waits for a slow sink": async () => {
      const list = [];
      await piped(source("a", "b", "c"), slow(list));
      return list;
    },
    "pipeline from an empty source": async () => {
      const list = [];
      return [await piped(source(), sink(list)) ?? "done", list, await piped(steps([]), text), await piped([], async input => { for await (const chunk of input) return chunk; return "none"; })];
    },
    "pipeline from an ended source": async () => {
      const one = source("a");
      await one.toArray();
      await wait();
      return [one.destroyed, await failure(piped(one, sink([])))];
    },
    "pipeline from a source that ended without closing": async () => {
      const one = new Readable({autoDestroy: false, read() { this.push(null); }}), list = [];
      one.resume();
      await events.once(one, "end");
      return [await failure(piped(one, sink(list))), list];
    },
    "pipeline from a destroyed source": async () => {
      const one = steps(["a"]);
      one.destroy();
      return failure(piped(one, sink([])));
    },
    "pipeline from a failed source": async () => {
      const one = steps(["a"]);
      one.on("error", () => {});
      one.destroy(fails("before"));
      await wait();
      return failure(piped(one, sink([])));
    },
    "pipeline to a destroyed sink": async () => {
      const last = sink([]);
      last.destroy();
      return failure(piped(steps(["a"]), last));
    },
    "pipeline to an ended sink": async () => {
      const last = sink([]);
      last.end();
      await wait();
      return failure(piped(steps(["a"]), last));
    },
    "pipeline reports an error of final": async () => failure(piped(source("a"), new Writable({write(chunk, encoding, done) { done(); }, final(done) { done(fails("final")); }}))),
    "pipeline waits for final": async () => {
      const list = [];
      await piped(source("a"), new Writable({write(chunk, encoding, done) { done(); }, final(done) { setTimeout(() => { list.push("final"); done(); }, 5); }}));
      return list;
    },
    "pipeline reports an error of write": async () => failure(piped(source("a", "b"), new Writable({write(chunk, encoding, done) { setTimeout(done, 1, fails("write")); }}))),
    "pipeline reports an error of flush": async () => failure(piped(source("a"), new Transform({transform(chunk, encoding, done) { done(); }, flush(done) { done(fails("flush")); }}), sink([]))),
    "pipeline calls the destroy hooks": async () => {
      const list = [];
      const hook = name => ({destroy(error, done) { list.push(`${name} ${show(error)}`); done(error); }});
      list.push(await failure(piped(new Readable({read() {}, ...hook("source")}), new Writable({write(chunk, encoding, done) { done(); }, construct(done) { done(fails("open")); }, ...hook("sink")}))));
      await wait();
      return list;
    },
    "pipeline closes its streams after success": async () => {
      const list = [], one = steps(["a"]), last = sink([]);
      follow(list, one, "source ", ["end", "close"]);
      follow(list, last, "sink ", ["finish", "close"]);
      await piped(one, last);
      await wait();
      return list.sort();
    },
    "pipeline to a stream that is read later": async () => {
      const last = new PassThrough();
      let calls = 0;
      stream.pipeline(source("a", "b"), last, () => calls++);
      await wait();
      return [calls, await text(last), (await wait(), calls), last.destroyed];
    },
    "pipeline with a generator at the end": async () => {
      const calls = [];
      const result = stream.pipeline(source("a", "b"), async function* (input) { for await (const chunk of input) yield `${chunk}1`; }, (...values) => calls.push(values.map(show)));
      const list = await result.toArray();
      await wait();
      return [list, calls];
    },
    "pipeline from a sync generator": async () => piped(function* () { yield "a"; yield "b"; }, text),
    "pipeline from a string": async () => { const list = []; await piped("abc", sink(list)); return list; },
    "pipeline from a promise": async () => piped(Promise.resolve("later"), text),
    "pipeline from an async generator object": async () => piped((async function* () { yield 1; yield 2; })(), async input => { const list = []; for await (const value of input) list.push(value); return list; }),
    "pipeline closes the generator of a source": async () => {
      const list = [];
      await failure(piped((async function* () { try { yield "a"; yield "b"; } finally { list.push("closed"); } })(), async input => { for await (const chunk of input) throw fails(chunk); }));
      await wait();
      return list;
    },
    "pipeline refuses wrong arguments": async () => {
      const list = [];
      for (const input of [[], [source("a")], [source("a"), sink([])], [source("a"), () => {}], [() => 1, sink([]), () => {}], [source("a"), () => 1, sink([]), () => {}], [source("a"), function* () {}, sink([]), () => {}], [source("a"), () => {}, () => {}], [source("a"), () => { throw fails("sync"); }, () => {}], [[], () => {}], [[source("a")], () => {}], [3, sink([]), () => {}], [source("a"), {}, () => {}]]) {
        try {
          stream.pipeline(...input);
          list.push("accepted");
        } catch (error) {
          list.push(show(error));
        }
      }
      return list;
    },
    "pipeline of an array with functions": async () => {
      const list = [];
      await piped([source("a", "b"), async function* (input) { for await (const chunk of input) yield `${chunk}?`; }, upper(), sink(list)]);
      return [list, await promises.pipeline([source("x"), text])];
    },
    "nested pipelines": async () => {
      const inner = [];
      const value = await piped(source("a", "b"), async function* (input) { yield* stream.pipeline(input, upper(), () => {}); }, async input => {
        await promises.pipeline(input, async function* (part) { for await (const chunk of part) yield `<${chunk}>`; }, sink(inner));
        return "outer";
      });
      return [value, inner];
    },
    "nested pipeline that fails": async () => failure(piped(source("a"), async input => promises.pipeline(input, async () => { throw fails("inner"); }))),
    "promisified pipeline": async () => {
      const {promisify} = load("node:util");
      return [await promisify(stream.pipeline)(source("a"), text), await failure(promisify(stream.pipeline)(source("a"), async () => { throw fails("p"); }))];
    },
    "pipeline with an aborted signal": async () => {
      const one = steps(["a"]), last = sink([]), controller = new AbortController();
      controller.abort(fails("why"));
      const error = await promises.pipeline(one, last, {signal: controller.signal}).catch(value => value);
      await wait();
      return [show(error), show(error.cause), one.destroyed, last.destroyed];
    },
    "pipeline that is aborted while a function reads": async () => {
      const controller = new AbortController(), seen = [];
      setTimeout(() => controller.abort(), 5);
      const result = await failure(promises.pipeline(new Readable({read() {}}), async (input, {signal}) => {
        signal.addEventListener("abort", () => seen.push("inner"));
        for await (const chunk of input) void chunk;
      }, {signal: controller.signal}));
      return [result, seen];
    },
    "pipeline removes nothing from a signal that it does not need": async () => {
      const controller = new AbortController();
      const value = await promises.pipeline(source("a"), text, {signal: controller.signal});
      controller.abort();
      await wait();
      return value;
    },
    "pipeline refuses a wrong signal": async () => [await failure(promises.pipeline(source("a"), sink([]), {signal: 1})), await failure(promises.pipeline(source("a"), sink([]), {signal: {}}))],
    "pipeline gives functions a signal": async () => {
      const signals = [];
      await piped(({signal}) => { signals.push(signal); return ["a"]; }, async function* (input, {signal}) { signals.push(signal); yield* input; }, async (input, {signal}) => { signals.push(signal, signal.aborted); await text(input); });
      await wait();
      return signals.map(signal => signal.aborted ?? signal);
    },
    "pipeline that leaves the sink open": async () => {
      const list = [], last = sink(list);
      await promises.pipeline(source("a"), last, {end: false});
      await promises.pipeline(source("b"), last, {end: false});
      last.end("c");
      await promises.finished(last);
      return list;
    },
    "pipeline that leaves the sink open after an error": async () => {
      const last = sink([]);
      return [await failure(promises.pipeline(new Readable({read() { this.destroy(fails("x")); }}), last, {end: false})), last.destroyed];
    },
    "pipeline in object mode": async () => {
      const list = [];
      await piped(source({a: 1}, {a: 2}), new Transform({objectMode: true, transform(value, encoding, done) { done(null, {b: value.a}); }}), new Writable({objectMode: true, write(value, encoding, done) { list.push(value); done(); }}));
      return list;
    },
    "pipeline writes objects to a sink of bytes": async () => failure(piped(source({a: 1}), sink([]))),
    "pipeline through a duplex": async () => {
      const list = [], one = new Duplex({read() {}, write(chunk, encoding, done) { this.push(`[${chunk}]`); done(); }, final(done) { this.push(null); done(); }});
      await piped(source("a", "b"), one, sink(list));
      return list.join("");
    },
    "pipeline gives chunks one by one": async () => {
      const list = [];
      await piped(bytes("a", "b", "c"), sink(list));
      return [list, await piped(bytes("a", "b", "c"), async input => { const parts = []; for await (const part of input) parts.push(String(part)); return parts; })];
    },
    "pipeline ends with premature close": async () => {
      const last = slow([]), one = new Readable({read() {}});
      setTimeout(() => last.destroy(), 5);
      return [await failure(piped(one, last)), one.destroyed];
    },

    "a pipeline whose source closes before its end": async () => {
      const result = [];
      for (const full of [true, false]) {
        const list = [], one = new Readable({read() {}}), target = slow(list, {highWaterMark: 1});
        one.push("a");
        one.push("b");
        if (full) one.push(null);
        const over = failure(promises.pipeline(one, target));
        do await wait(); while (list.length < 2);
        one.destroy();
        result.push([await over, list]);
      }
      const late = new Readable({read() {}}), list = [];
      late.push("a");
      late.push(null);
      const over = failure(promises.pipeline(late, slow(list)));
      late.on("data", () => late.destroy());
      return [...result, await Promise.race([over, wait(30)]), list];
    },

    // ---- finished
    "finished for streams that are over": async () => {
      const list = [], last = sink([]), one = source("a"), broken = new PassThrough(), closed = new PassThrough();
      last.end();
      one.resume();
      broken.on("error", () => {});
      broken.destroy(fails("broken"));
      closed.destroy();
      await wait();
      for (const over of [last, one, broken, closed]) list.push(await failure(promises.finished(over)));
      return list;
    },
    "finished waits for both sides": async () => {
      const one = new PassThrough(), list = [];
      stream.finished(one, () => list.push("both"));
      stream.finished(one, {readable: false}, () => list.push("write"));
      stream.finished(one, {writable: false}, () => list.push("read"));
      one.end("a");
      await wait();
      list.push("-");
      one.resume();
      await wait();
      return list;
    },
    "finished stops after its cleanup": async () => {
      const last = sink([]), list = [];
      const names = () => ["end", "finish", "close", "error"].map(name => last.listenerCount(name));
      const before = names();
      stream.finished(last, () => list.push("called"))();
      const after = names();
      last.end();
      await wait();
      return [list, before, after];
    },
    "finished with a signal": async () => {
      const controller = new AbortController(), last = sink([]);
      setTimeout(() => controller.abort(), 2);
      const first = await failure(promises.finished(last, {signal: controller.signal}));
      return [first, await failure(promises.finished(last, {signal: controller.signal})), last.destroyed];
    },
    "finished calls back once": async () => {
      const one = new Readable({read() {}}), list = [];
      stream.finished(one, function (error) { list.push(show(error), this === one); });
      one.on("error", () => {});
      one.destroy(fails("once"));
      await wait();
      one.emit("close");
      one.emit("end");
      return list;
    },
    "finished reports a writable that closes early": async () => {
      const last = slow([]);
      last.write("a");
      setTimeout(() => last.destroy(), 0);
      return failure(promises.finished(last));
    },
    "finished refuses wrong arguments": async () => {
      const list = [];
      for (const input of [[{}, () => {}], [sink([])], [sink([]), 1, () => {}], [null, () => {}], [sink([]), {signal: 1}, () => {}]]) {
        try {
          stream.finished(...input);
          list.push("accepted");
        } catch (error) {
          list.push(show(error));
        }
      }
      return list;
    },
    "finished promise removes its listeners": async () => {
      const last = sink([]), before = last.listenerCount("close");
      last.end();
      await promises.finished(last, {cleanup: true});
      return [before, last.listenerCount("close"), await failure((async () => promises.finished(last, {cleanup: 1}))())];
    },

    // ---- Reading
    "events of a readable": async () => {
      const list = [], one = follow(list, steps(["a", "b"]));
      one.on("data", chunk => list.push(`data ${chunk}`));
      one.on("resume", () => list.push("resume"));
      await wait();
      return list;
    },
    "events of a readable in paused mode": async () => {
      const list = [], one = steps(["a", "b"]);
      one.on("readable", () => { let chunk; while ((chunk = one.read()) !== null) list.push(String(chunk)); });
      follow(list, one, "", ["end", "close"]);
      await wait();
      return list;
    },
    "data are buffers": async () => {
      const list = [];
      for (const value of ["a", Buffer.from("b"), new Uint8Array([99])]) {
        const one = bytes(value);
        one.on("data", chunk => list.push([Buffer.isBuffer(chunk), String(chunk)]));
        await events.once(one, "end");
      }
      return list;
    },
    "push tells whether to go on": async () => {
      const one = new Readable({highWaterMark: 3, read() {}});
      const list = [one.push("ab"), one.push(""), one.push("c"), one.push("d"), one.readableLength, one.push(null)];
      return [...list, String(one.read()), one.readableLength];
    },
    "push converts encodings": async () => {
      const one = new Readable({read() {}});
      one.push("616263", "hex");
      one.push("ZGVm", "base64");
      one.push(null);
      return text(one);
    },
    "push refuses wrong values": async () => {
      const list = [];
      for (const value of [1, {}, true]) list.push(await failure(text(new Readable({read() { this.push(value); }}))));
      const over = bytes("a");
      over.on("error", error => list.push(show(error)));
      over.push("b");
      await wait();
      return list;
    },
    "read takes parts": async () => {
      const one = bytes("abc", "def", "gh");
      await events.once(one, "readable");
      return [one.read(2), one.read(3), one.read(0), one.read(10), one.read()].map(chunk => chunk && String(chunk));
    },
    "read waits for enough bytes": async () => {
      const one = new Readable({read() {}}), list = [];
      one.push("ab");
      list.push(one.read(3));
      one.push("c");
      list.push(String(one.read(3)));
      return list;
    },
    "unshift puts a chunk back": async () => {
      const one = bytes("bc");
      await events.once(one, "readable");
      const first = one.read();
      one.unshift(first);
      one.unshift("a");
      return [String(one.read(1)), await text(one)];
    },
    "characters that are split across chunks": async () => {
      const result = {};
      for (const [encoding, value] of [["utf8", "aé日😀z"], ["utf-8", "日本"], ["utf16le", "a😀b"], ["ucs2", "é"], ["base64", "hello wo"], ["base64url", "??>>~"], ["hex", "ab"], ["latin1", "é"], ["ascii", "ab"]]) {
        const all = Buffer.from(value, encoding === "utf16le" || encoding === "ucs2" ? "utf16le" : "utf8");
        const one = new Readable({read() {}}).setEncoding(encoding);
        for (const byte of all) one.push(Buffer.from([byte]));
        one.push(null);
        result[encoding] = [await text(one), one.readableEncoding];
      }
      return result;
    },
    "text that is no character": async () => {
      const list = [];
      for (const parts of [[[0xe3, 0x81]], [[0xe3], [0x61]], [[0xff, 0xf0], [0x9f, 0x98]], [[0x81], [0x82]]]) {
        const one = new Readable({read() {}}).setEncoding("utf8");
        for (const part of parts) one.push(Buffer.from(part));
        one.push(null);
        list.push(await text(one));
      }
      return list;
    },
    "setEncoding after data": async () => {
      const one = new Readable({read() {}});
      one.push(Buffer.from([0xe3]));
      one.push(Buffer.from([0x81]));
      const list = [one.setEncoding("utf8") === one, one.readableLength];
      one.push(Buffer.from([0x82]));
      one.push("い");
      one.push(null);
      return [...list, await text(one)];
    },
    "setEncoding with text": async () => { const one = source("a", Buffer.from("é").subarray(0, 1), Buffer.from("é").subarray(1), "b").setEncoding("utf8"); return one.toArray(); },
    "setEncoding refuses an unknown encoding": async () => failure((async () => bytes("a").setEncoding("nope"))()),
    "encoding option": async () => { const list = []; for await (const chunk of new Readable({encoding: "hex", read() { this.push("ab"); this.push(null); }})) list.push(chunk); return list; },
    "pause and resume": async () => {
      const one = new Readable({read() {}}), list = [];
      list.push(one.readableFlowing, one.isPaused());
      one.on("data", chunk => list.push(String(chunk)));
      list.push(one.readableFlowing, one.isPaused());
      one.push("a");
      await wait();
      one.pause();
      one.push("b");
      await wait();
      list.push("paused", one.readableFlowing, one.isPaused(), one.readableLength);
      one.resume();
      await wait();
      return [...list, one.isPaused()];
    },
    "addListener starts the flow": async () => { const list = []; bytes("a").addListener("data", chunk => list.push(String(chunk))); await wait(); return list; },
    "removing listeners": async () => {
      const one = new Readable({read() {}}), list = [], listener = () => {};
      one.on("readable", listener);
      list.push(one.readableFlowing);
      one.off("readable", listener);
      await wait();
      list.push(one.readableFlowing);
      one.on("data", listener);
      list.push(one.readableFlowing);
      one.removeListener("data", listener);
      one.on("readable", listener);
      one.removeAllListeners("readable");
      await wait();
      list.push(one.readableFlowing);
      return list;
    },
    "destroy of a readable": async () => {
      const list = [], one = new Readable({read() {}, destroy(error, done) { list.push(`hook ${show(error)}`); setTimeout(done, 1, error); }});
      follow(list, one, "", ["end", "error", "close"]);
      one.push("a");
      list.push(one.destroy(fails("d")) === one, one.destroyed, one.closed);
      one.destroy(fails("again"));
      await wait();
      return [...list, one.closed, show(one.errored), one.push("b"), one.read(), one.readable, one.readableAborted];
    },
    "destroy hook that changes the error": async () => {
      const list = [];
      for (const hook of [(error, done) => done(), (error, done) => done(fails("other")), () => { throw fails("thrown"); }]) {
        const one = follow(list, new Readable({read() {}, destroy: hook}), "", ["error", "close"]);
        one.destroy(fails("first"));
        await wait();
      }
      return list;
    },
    "construct runs before read": async () => {
      const list = [];
      const one = new Readable({construct(done) { list.push("open"); setTimeout(() => { list.push("opened"); done(); }, 2); }, read() { list.push("read"); this.push(null); }});
      await one.toArray();
      return list;
    },
    "construct runs before write": async () => {
      const list = [];
      class Sink extends Writable {
        _construct(done) { list.push("open"); setTimeout(done, 2); }
        _write(chunk, encoding, done) { list.push(String(chunk)); done(); }
        _final(done) { list.push("final"); done(); }
      }
      const one = new Sink();
      one.write("a");
      one.end("b");
      await promises.finished(one);
      return list;
    },
    "construct that fails": async () => [await failure(new Readable({read() {}, construct(done) { done(fails("c")); }}).toArray()), await failure(promises.finished(new Duplex({read() {}, write() {}, construct() { throw fails("t"); }})))],
    "a readable without autoDestroy or emitClose": async () => {
      const result = [];
      for (const options of [{autoDestroy: false}, {emitClose: false}]) {
        const list = [], one = follow(list, steps(["a"], options), "", ["end", "error", "close"]);
        one.resume();
        await wait();
        result.push([list, one.destroyed, one.closed]);
      }
      return result;
    },
    "a class that reads": async () => {
      class Numbers extends Readable {
        constructor() { super({objectMode: true, highWaterMark: 2}); this.at = 0; }
        _read() { this.push(this.at < 5 ? this.at++ : null); }
      }
      return [await new Numbers().toArray(), new Numbers().readableHighWaterMark, new Numbers().readableObjectMode];
    },
    "read that fails": async () => failure(text(new Readable({read() { throw fails("read"); }}))),
    "read that pushes later": async () => { let at = 0; return text(new Readable({read() { setTimeout(() => this.push(at++ < 3 ? `${at}` : null), 1); }})); },
    "signal option": async () => {
      const controller = new AbortController(), one = new Readable({read() {}, signal: controller.signal});
      await wait();
      controller.abort();
      return failure(text(one));
    },
    "iterator keeps the stream": async () => {
      const one = steps(["a", "b", "c"], {objectMode: true}), list = [];
      for await (const chunk of one.iterator({destroyOnReturn: false})) { list.push(chunk); break; }
      list.push(one.destroyed);
      for await (const chunk of one) list.push(chunk);
      return [...list, one.destroyed, await failure((async () => one.iterator(1))())];
    },
    "iterate a duplex that is still open": async () => { const one = new Duplex({read() { this.push(null); }, write(chunk, encoding, done) { done(); }}); const value = await text(one); return [value, one.destroyed, one.writable]; },
    "iterate a stream twice": async () => { const one = source("a"); return [await text(one), await failure(text(one))]; },
    "iterate a destroyed stream": async () => { const one = source("a"); one.destroy(); return failure(text(one)); },
    "iterate a stream that is destroyed": async () => { const one = new Readable({read() {}}); setTimeout(() => one.destroy(), 2); return failure(text(one)); },
    "wrap an old stream": async () => {
      const old = new events.EventEmitter(), list = [];
      Object.assign(old, {pause() { list.push("pause"); }, resume() { list.push("resume"); }, extra: () => "extra"});
      const one = new Readable({highWaterMark: 1}).wrap(old);
      setTimeout(() => { old.emit("data", Buffer.from("a")); old.emit("data", Buffer.from("b")); old.emit("end"); }, 1);
      return [await text(one), list.includes("pause"), one.extra()];
    },

    // ---- pipe
    "pipe to several sinks and back": async () => {
      const one = new Readable({read() {}}), first = [], second = [], third = [], sinks = [sink(first), sink(second), sink(third)];
      for (const each of sinks) one.pipe(each);
      one.push("a");
      await wait();
      one.unpipe(sinks[1]).unpipe(sink([]));
      one.push("b");
      await wait();
      one.unpipe();
      one.push("c");
      await wait();
      one.unpipe();
      const counts = sinks.map(each => ["unpipe", "close", "finish", "error", "drain"].map(name => each.listenerCount(name)));
      return [first, second, third, one.readableFlowing, one.readableLength, counts, one.listenerCount("data"), one.listenerCount("end")];
    },
    "pipe to a sink that is full or ends": async () => {
      const list = [], full = follow(list, slow(list, {highWaterMark: 1}), "sink "), one = new Readable({read() {}});
      full.write("z");
      one.push("a");
      one.on("pause", () => list.push("pause")).on("resume", () => list.push("resume"));
      one.pipe(full);
      await wait(20);
      full.end();
      await wait(20);
      one.push("b");
      const ended = source();
      ended.resume();
      await wait();
      const late = follow(list, sink(list), "late ");
      ended.pipe(late);
      await wait();
      return [list, one.readableLength, one.listenerCount("data")];
    },
    "pipe leaves a sink with an error": async () => {
      const list = [], one = new Readable({read() {}}), target = sink(list);
      target.on("error", error => list.push([show(error), one.listenerCount("data")]));
      one.pipe(target);
      target.emit("error", fails("own"));
      await wait();
      return [list, target.destroyed, target.listenerCount("error"), one.readableFlowing];
    },
    "pipe to two sinks": async () => {
      const first = [], second = [], one = steps(["a", "b", "c"]);
      const last = slow(second, {highWaterMark: 1});
      one.pipe(sink(first));
      one.pipe(last);
      await promises.finished(last);
      return [first, second];
    },
    "pipe events in order": async () => {
      const list = [], last = follow(list, slow([], {highWaterMark: 1}));
      list.push(steps(["a", "b"]).pipe(last) === last);
      await promises.finished(last);
      await wait();
      return list;
    },
    "pipe leaves a sink open": async () => { const last = sink([]); steps(["a"]).pipe(last, {end: false}); await wait(); return [last.writableEnded, last.listenerCount("unpipe")]; },
    "pipe stops at a failing sink": async () => {
      const list = [], one = steps(["a", "b"]), last = follow(list, new Writable({write(chunk, encoding, done) { done(fails("w")); }}));
      one.pipe(last);
      await wait();
      return [list, one.destroyed, one.readableFlowing];
    },
    "unpipe": async () => {
      const list = [], one = new Readable({read() {}}), first = sink(list), second = sink(list);
      one.pipe(first);
      one.pipe(second);
      one.push("a");
      await wait();
      one.unpipe(first);
      one.push("b");
      await wait();
      one.unpipe();
      one.push("c");
      await wait();
      return [list, one.readableLength, one.listenerCount("data"), one.unpipe(first) === one];
    },

    // ---- Writing
    "events of a writable": async () => {
      const list = [], last = follow(list, slow(list, {highWaterMark: 2}));
      list.push(last.write("a", () => list.push("cb a")), last.write("bc", () => list.push("cb bc")), last.writableNeedDrain, last.writableLength);
      last.on("drain", () => last.end("d", () => list.push("cb end")));
      await promises.finished(last);
      await wait();
      return list;
    },
    "a writable takes one chunk at a time": async () => {
      let active = 0, most = 0;
      const last = new Writable({write(chunk, encoding, done) { most = Math.max(most, ++active); setTimeout(() => { active--; done(); }, 1); }});
      for (const chunk of "abcd") last.write(chunk);
      last.end();
      await promises.finished(last);
      return most;
    },
    "finish comes after end returns": async () => {
      const list = [], last = follow(list, sink([]));
      last.end(() => list.push("cb"));
      list.push("returned", last.writableEnded, last.writableFinished, last.writable);
      await wait();
      return [...list, last.writableFinished, last.destroyed];
    },
    "final runs once after the last write": async () => {
      const list = [];
      const last = new Writable({write(chunk, encoding, done) { setTimeout(() => { list.push(String(chunk)); done(); }, 1); }, final(done) { list.push("final"); setTimeout(done, 1); }});
      follow(list, last, "", ["prefinish", "finish", "close"]);
      last.write("a");
      last.end("b");
      await wait(20);
      return list;
    },
    "final that fails": async () => {
      const list = [];
      for (const final of [done => done(fails("f")), done => setTimeout(done, 1, fails("later")), () => { throw fails("thrown"); }]) {
        const last = follow(list, new Writable({write(chunk, encoding, done) { done(); }, final}), "", ["finish", "error", "close"]);
        last.end(error => list.push(`cb ${show(error)}`));
        await wait();
      }
      return list;
    },
    "writev gets the chunks that waited": async () => {
      const list = [], last = new Writable({
        write(chunk, encoding, done) { list.push(String(chunk)); setTimeout(done, 1); },
        writev(chunks, done) { list.push(chunks.map(({chunk, encoding}) => [String(chunk), encoding])); done(); },
      });
      for (const chunk of "abc") last.write(chunk, () => list.push(`cb ${chunk}`));
      last.end();
      await promises.finished(last);
      return list;
    },
    "cork and uncork": async () => {
      const list = [], last = new Writable({writev(chunks, done) { list.push(chunks.length); done(); }});
      last.cork();
      last.cork();
      last.write("a");
      last.write("b");
      last.uncork();
      list.push(last.writableCorked, last.writableLength);
      last.uncork();
      last.write("c");
      last.cork();
      last.write("d");
      last.end();
      await promises.finished(last);
      return list;
    },
    "write after end": async () => {
      const list = [], last = follow(list, sink([]), "", ["error", "finish", "close"]);
      last.end();
      list.push(last.write("a", error => list.push(`cb ${show(error)}`)));
      await wait();
      last.end(error => list.push(`end ${show(error)}`));
      await wait();
      return list;
    },
    "end twice": async () => {
      const list = [], last = sink([]);
      last.end(() => list.push("one"));
      last.end(() => list.push("two"));
      await wait();
      last.end(error => list.push(show(error)));
      await wait();
      return list;
    },
    "write refuses wrong values": async () => {
      const list = [];
      for (const input of [[null], [1], [{}], [undefined], ["a", "nope"]]) {
        try {
          list.push(sink([]).write(...input));
        } catch (error) {
          list.push(show(error));
        }
      }
      return list;
    },
    "write converts text": async () => {
      const list = [], note = options => new Writable({...options, write(chunk, encoding, done) { list.push([Buffer.isBuffer(chunk), String(chunk), encoding]); done(); }});
      const last = note();
      last.write("a");
      last.write("6263", "hex");
      last.setDefaultEncoding("base64");
      last.write("ZA==");
      last.write(new Uint8Array([101]));
      note({decodeStrings: false}).write("f", "latin1");
      note({objectMode: true}).write("g");
      note({defaultEncoding: "hex"}).write("68");
      return list;
    },
    "destroy of a writable": async () => {
      const list = [], last = follow(list, slow(list), "", ["finish", "error", "close"]);
      last.write("a", error => list.push(`cb a ${show(error)}`));
      last.write("b", error => list.push(`cb b ${show(error)}`));
      last.end(error => list.push(`cb end ${show(error)}`));
      last.destroy(fails("d"));
      await wait(10);
      return [...list, last.writable, last.writableAborted, last.write("c")];
    },
    "write to a destroyed stream": async () => { const last = sink([]), list = []; last.destroy(); last.write("a", error => list.push(show(error))); await wait(); return list; },
    "write that fails": async () => {
      const list = [], last = follow(list, new Writable({write(chunk, encoding, done) { done(fails(String(chunk))); }}), "", ["finish", "error", "close"]);
      last.write("a", error => list.push(`cb ${show(error)}`));
      last.write("b", error => list.push(`cb ${show(error)}`));
      await wait();
      return [...list, show(last.errored)];
    },
    "a writable that calls back twice": async () => failure(promises.finished((() => { const last = new Writable({write(chunk, encoding, done) { done(); done(); }}); last.write("a"); return last; })())),
    "a writable without write": async () => failure(promises.finished((() => { const last = new Writable(); try { last.write("a"); } catch (error) { last.destroy(error); } return last; })())),
    "writable marks": async () => [sink([]).writableHighWaterMark, sink([], {objectMode: true}).writableHighWaterMark, sink([], {highWaterMark: 0}).write("a"), stream.getDefaultHighWaterMark(true), stream.getDefaultHighWaterMark(false)],
    "a wrong mark": async () => [await failure((async () => new Readable({highWaterMark: -1}))()), await failure((async () => new Writable({highWaterMark: "x"}))())],
    "setDefaultHighWaterMark": async () => {
      const before = stream.getDefaultHighWaterMark(true);
      stream.setDefaultHighWaterMark(true, 3);
      const list = [new Readable({objectMode: true}).readableHighWaterMark];
      stream.setDefaultHighWaterMark(true, before);
      return [...list, stream.getDefaultHighWaterMark(true)];
    },

    // ---- Transform and Duplex
    "transform that pushes more and flushes": async () => {
      const one = new Transform({transform(chunk, encoding, done) { this.push(chunk); this.push(chunk); setTimeout(done, 1); }, flush(done) { this.push("!"); done(null, "end"); }});
      one.write("a");
      one.end("b");
      return text(one);
    },
    "a transform holds the writer back": async () => {
      const one = new PassThrough({highWaterMark: 2}), list = [];
      for (const chunk of ["ab", "cd", "ef"]) list.push(one.write(chunk));
      await wait();
      list.push(one.readableLength, one.writableLength);
      one.end();
      return [...list, await text(one)];
    },
    "a transform with final and flush": async () => {
      const list = [];
      const one = new Transform({transform(chunk, encoding, done) { done(null, chunk); }, final(done) { list.push("final"); done(); }, flush(done) { list.push("flush"); done(null, "f"); }});
      one.end("a");
      return [await text(one), list];
    },
    "a transform class": async () => {
      class Count extends Transform {
        constructor() { super(); this.size = 0; }
        _transform(chunk, encoding, done) { this.size += chunk.length; done(); }
        _flush(done) { this.push(String(this.size)); done(); }
      }
      return piped(source("abc", "de"), new Count(), text);
    },
    "events of a transform": async () => { const list = [], one = follow(list, new PassThrough(), "", ["prefinish", "finish", "end", "close"]); one.end("a"); one.resume(); await wait(); return list; },
    "a duplex has two sides": async () => {
      const list = [], one = new Duplex({readableObjectMode: true, writableHighWaterMark: 5, readableHighWaterMark: 6, read() { this.push({a: 1}); this.push(null); }, write(chunk, encoding, done) { list.push(String(chunk)); done(); }});
      follow(list, one, "", ["end", "finish", "close"]);
      list.push(one.readableObjectMode, one.writableObjectMode, one.readableHighWaterMark, one.writableHighWaterMark);
      one.on("data", value => list.push(value));
      await wait();
      list.push("read", one.destroyed);
      one.end("x");
      await wait();
      return [...list, one.destroyed];
    },
    "a duplex that ends with its reader": async () => { const one = new Duplex({allowHalfOpen: false, read() { this.push(null); }, write(chunk, encoding, done) { done(); }}); one.resume(); await wait(); return [one.writableFinished, one.destroyed]; },
    "a duplex with one side": async () => {
      const reads = new Duplex({writable: false, read() { this.push(null); }}), writes = new Duplex({readable: false, write(chunk, encoding, done) { done(); }});
      const list = [reads.writable, reads.readable, writes.writable, writes.readable];
      reads.resume();
      writes.end();
      await wait();
      return [...list, reads.destroyed, writes.destroyed];
    },
    "classes of a stream": async () => {
      const one = new PassThrough();
      return [one instanceof Readable, one instanceof Writable, one instanceof Duplex, sink([]) instanceof Readable, sink([]) instanceof Writable, source() instanceof Writable, one instanceof events.EventEmitter];
    },

    // ---- Readable.from and the helpers
    "from different values": async () => [
      await source().toArray(), await Readable.from(new Set([1, 2])).toArray(), await Readable.from([Promise.resolve(1), 2]).toArray(), await Readable.from("").toArray(), (await Readable.from(Buffer.from("ab")).toArray()).length,
      await failure((async () => Readable.from(1))()), await failure((async () => Readable.from(null))()), await failure(Readable.from([1, null]).toArray()), await failure(Readable.from([Promise.reject(fails("r"))]).toArray()), await Readable.from(["a", "b"], {objectMode: false}).setEncoding("utf8").toArray(),
    ],
    "from marks": async () => [source().readableObjectMode, source().readableHighWaterMark, Readable.from("a").readableObjectMode, Readable.from([], {highWaterMark: 5}).readableHighWaterMark],
    "from closes its iterator": async () => {
      const list = [];
      const values = () => ({[Symbol.asyncIterator]() { return this; }, async next() { return {value: 1, done: false}; }, async return() { list.push("return"); return {}; }, async throw(error) { list.push(`throw ${error.message}`); return {done: true}; }});
      for await (const value of Readable.from(values())) if (value) break;
      const one = Readable.from(values());
      one.on("error", () => {});
      one.destroy(fails("e"));
      await wait();
      return list;
    },
    "map keeps the order": async () => {
      let active = 0, most = 0;
      const one = Readable.from([5, 1, 3, 2]).map(async value => { most = Math.max(most, ++active); await wait(value * 4); active--; return value; }, {concurrency: 2});
      return [await one.toArray(), most];
    },
    "map gives results before the source goes on": async () => {
      let go;
      const one = Readable.from((async function* () { yield 1; await new Promise(resolve => { go = resolve; }); yield 2; })()).map(value => value, {concurrency: 4});
      const list = [];
      for await (const value of one) { list.push(value); go?.(); }
      return list;
    },
    "map and filter that fail": async () => {
      const one = source(1, 2, 3);
      return [await failure(one.map(value => { if (value === 2) throw fails("map"); return value; }).toArray()), one.destroyed, await failure(source(1).filter(async () => { throw fails("filter"); }).toArray())];
    },
    "helpers that give streams": async () => [
      await source(1, 2, 3, 4).filter(value => value % 2).toArray(), await source(1, 2).flatMap(async value => [value, value]).toArray(), await source(1, 2, 3).drop(1).toArray(), await source(1, 2, 3).take(2).toArray(), await source(1, 2).take(0).toArray(), await source(1, 2).drop(5).toArray(),
      await source(1, 2, 3).map(value => value + 1).filter(value => value > 2).take(1).toArray(), source(1).map(value => value) instanceof Readable,
    ],
    "helpers that give values": async () => [
      await source(1, 2).some(value => value > 1), await source(1, 2).some(value => value > 2), await source(1, 2).every(value => value > 0), await source(1, 2).every(async value => value > 1), await source(1, 2).find(value => value > 1), await source(1).find(value => value > 1) ?? "none",
      await source(1, 2, 3).reduce((sum, value) => sum + value), await source().reduce((sum, value) => sum + value, 9), await failure(source().reduce(sum => sum)), await source().every(() => false), await source().some(() => true),
    ],
    "helpers that stop early": async () => { const list = []; for (const name of ["some", "find"]) { const one = steps([1, 2, 3], {objectMode: true}); await one[name](() => true); await wait(); list.push(one.destroyed); } return list; },
    "forEach": async () => { const list = []; const value = await source("a", "b").forEach(async chunk => { await wait(1); list.push(chunk); }); return [list, value ?? "nothing"]; },
    "helpers refuse wrong arguments": async () => {
      const list = [];
      for (const [name, ...input] of [["map"], ["filter", 1], ["flatMap", {}], ["map", value => value, {concurrency: 0}], ["map", value => value, 1], ["drop", -1], ["take", -1], ["take", 1, {signal: 1}], ["toArray", 1], ["forEach"], ["some"], ["every"], ["find", 1], ["reduce"], ["take", "2"], ["drop", "x"]]) {
        const one = source(1, 2, 3);
        list.push([name, await failure((async () => { const value = await one[name](...input); return value instanceof Readable ? value.toArray() : value; })())]);
      }
      return list;
    },
    "helpers with a signal": async () => {
      const list = [];
      for (const [name, ...input] of [["map", value => value], ["filter", () => true], ["take", 5], ["drop", 0], ["flatMap", value => [value]], ["toArray"], ["forEach", () => {}], ["some", () => false], ["every", () => true], ["find", () => false], ["reduce", (sum, value) => sum + value, 0]]) {
        const controller = new AbortController();
        const values = Readable.from((async function* () { yield 1; controller.abort(); yield 2; })());
        list.push([name, await failure((async () => { const value = await values[name](...input, {signal: controller.signal}); return value instanceof Readable ? value.toArray() : value; })())]);
      }
      return list;
    },
    "helpers give their function a signal": async () => { const list = []; await source(1).map((value, {signal}) => list.push(signal.aborted)).toArray(); await source(1).forEach((value, {signal}) => list.push(signal.aborted)); await source(1).reduce((sum, value, {signal}) => list.push(signal.aborted), 0); return list; },
    "toArray joins bytes": async () => (await bytes("a", "b").toArray()).map(String),

    "Readable.from that is destroyed": async () => {
      const list = [];
      const iterable = methods => ({[Symbol.asyncIterator]: () => ({next: async () => ({value: "a", done: false}), ...methods})});
      const kinds = {
        plain: iterable({}), returns: iterable({async return() { list.push("return"); return {}; }}), throws: iterable({async throw(error) { list.push(["throw", show(error)]); return {done: true}; }, async return() { list.push("return"); return {}; }}),
        open: iterable({async throw() { list.push("throw"); return {done: false}; }, async return() { list.push("return"); return {}; }}), fails: iterable({async return() { throw fails("return"); }}),
      };
      for (const [kind, values] of Object.entries(kinds)) {
        for (const error of [undefined, fails("d")]) {
          const one = follow(list, Readable.from(values), `${kind} `);
          one.read();
          await wait();
          one.destroy(error);
          await wait();
        }
      }
      const own = follow(list, Readable.from(["a"], {destroy(error, done) { done(fails("own")); }}));
      own.destroy();
      await wait();
      return list;
    },

    "a failed pipeline aborts the request of a stage": async () => {
      // An answer of an HTTP client can name its request in `req`.
      const list = [];
      for (const own of [false, true]) {
        const request = {setHeader() {}, abort() { list.push("abort"); last.destroy(); }}, last = follow(list, sink([]), "", ["error", "close"]);
        if (own) Object.assign(last, request);
        else last.req = request;
        list.push(await failure(piped(new Readable({read() { this.destroy(fails("c")); }}), last)));
        await wait();
        list.push(last.destroyed);
      }
      return list;
    },

    // ---- compose, Duplex.from and addAbortSignal
    "compose with functions": async () => {
      const one = stream.compose(async function* (input) { for await (const chunk of input) yield String(chunk).toUpperCase(); }, async function* (input) { for await (const chunk of input) yield `${chunk}.`; });
      one.write("a");
      one.end("b");
      return (await one.toArray()).map(String);
    },
    "compose passes an error on": async () => {
      const one = stream.compose(upper(), new Transform({transform(chunk, encoding, done) { done(fails("c")); }}));
      one.end("a");
      return failure(text(one));
    },
    "compose of a source and of a sink": async () => {
      const list = [], reads = stream.compose(source("a", "b"), upper()), writes = stream.compose(upper(), sink(list));
      const marks = [reads.writable, reads.readable, writes.writable, writes.readable];
      const value = await text(reads);
      writes.end("x");
      await promises.finished(writes);
      return [marks, value, list];
    },
    "compose refuses wrong stages": async () => [await failure((async () => stream.compose())()), await failure((async () => stream.compose(sink([]), upper()))()), await failure((async () => stream.compose(upper(), source("a")))())],
    "compose in a pipeline": async () => piped(source("a", "b"), stream.compose(upper(), new PassThrough()), text),
    "readable.compose": async () => [await source("a", "b").compose(async function* (input) { for await (const chunk of input) yield `${chunk}2`; }).toArray(), String(await text(source("a").compose(upper()))), await failure((async () => source("a").compose(source("b")))())],
    "readable.compose with a signal": async () => { const controller = new AbortController(); setTimeout(() => controller.abort(), 2); return failure(text(new Readable({read() {}}).compose(upper(), {signal: controller.signal}))); },
    "compose that is destroyed": async () => { const inner = upper(), one = stream.compose(inner, upper()), list = follow([], one, "", ["error", "close"]); list.destroy(); const result = await failure(promises.finished(one)); await wait(); return [result, inner.destroyed]; },
    "Duplex.from parts of other kinds": async () => {
      const list = [];
      const one = Duplex.from({readable: ["a", "b"], writable: async input => { for await (const chunk of input) list.push(String(chunk)); }});
      one.end("c");
      list.push(await one.toArray());
      const reader = Duplex.from({readable: source("d")}), writer = Duplex.from({writable: sink(list)});
      writer.end("e");
      await wait();
      return [list, await reader.toArray(), reader.writable, writer.readable, await failure((async () => Duplex.from({readable: 1}))())];
    },
    "Duplex.from passes an error between its parts": async () => {
      const list = [];
      for (const broken of ["readable", "writable"]) {
        const parts = {readable: follow(list, new Readable({read() {}}), "readable "), writable: follow(list, sink([]), "writable ")}, one = follow(list, Duplex.from(parts), "one ");
        parts[broken].destroy(fails(broken));
        await wait();
        list.push([one.destroyed, parts.readable.destroyed, parts.writable.destroyed]);
      }
      return list;
    },
    "Duplex.from tells a function that it was destroyed": async () => {
      const list = [], one = Duplex.from(async function* (input, {signal}) {
        signal.addEventListener("abort", () => list.push(["abort", show(signal.reason)]));
        try {
          for await (const chunk of input) yield chunk;
        } finally {
          list.push("left");
        }
      });
      one.on("error", error => list.push(show(error))).on("data", () => {});
      one.write("a");
      await wait();
      one.destroy(fails("gone"));
      await wait();
      return list;
    },
    "Duplex.from values": async () => {
      const seen = [], result = [];
      const tell = one => [one.readable, one.writable];
      const iterable = Duplex.from(["a", "b"]), promise = Duplex.from(Promise.resolve("p"));
      result.push(tell(iterable), await iterable.toArray(), tell(promise), await promise.toArray());
      const writes = Duplex.from(async input => { for await (const chunk of input) seen.push(String(chunk)); });
      result.push(tell(writes));
      writes.write("x");
      writes.end("y");
      await promises.finished(writes);
      const joined = Duplex.from({readable: source("r"), writable: sink(seen)});
      result.push(tell(joined));
      joined.end("w");
      result.push(await text(joined), seen);
      const same = new PassThrough();
      return [...result, Duplex.from(same) === same, tell(Duplex.from(source("a"))), tell(Duplex.from(sink([])))];
    },
    "Duplex.from text and bytes": async () => {
      const seen = [];
      const tell = one => [one instanceof Duplex, one.readable, one.writable, one.writableEnded, one.readableHighWaterMark];
      for (const value of ["ab", "", Buffer.from("ab")]) {
        const one = Duplex.from(value);
        seen.push(tell(one), (await one.toArray()).map(chunk => [Buffer.isBuffer(chunk), String(chunk)]), one.destroyed);
      }
      const ended = Duplex.from("ab"), written = Duplex.from(Buffer.from("ab")), list = [];
      follow(list, ended).resume().end();
      follow(list, written).resume().write("c");
      const eaten = [], both = follow(list, Duplex.from(input => { text(input).then(all => eaten.push(all)); return "answer"; }), "both ");
      both.end("asked");
      const answer = await text(both);
      await wait();
      return [...seen, list, answer, eaten];
    },
    "Duplex.from of older streams": async () => {
      // They have no `read`. Some close in the same step as their last chunk.
      const old = events => {
        const one = new stream.Stream();
        one.readable = true;
        setTimeout(() => { for (const [name, ...values] of events) one.emit(name, ...values); }, 1);
        return one;
      };
      const chunks = [["data", "a"], ["data", Buffer.from("b")]], seen = [];
      const ends = [[["end"]], [["end"], ["close"]], [["close"]], [["error", fails("o")]]];
      for (const end of ends) {
        seen.push(await failure(text(Duplex.from({readable: old([...chunks, ...end])}))));
        seen.push(await failure(text(new Readable().wrap(old([...chunks, ...end])))));
      }
      return seen;
    },
    "a source that closes with its last chunk": async () => {
      const closing = end => { let at = 0; return new Readable({read() {
        this.push(at++ ? "b" : "a");
        if (at === 2) end(this);
      }}); };
      const seen = [];
      // A source that is destroyed after its end was pushed and before it was
      // read is not here: in Node.js a slow reader loses its last chunk, and
      // another stream waits for it forever.
      for (const end of [one => one.push(null), one => one.destroy(), one => { one.push(null); setTimeout(() => one.destroy(), 1); }]) {
        const list = [];
        seen.push(await failure(text(closing(end))), await failure(text(Duplex.from({readable: closing(end)}))), await failure(text(stream.compose(closing(end), upper()))), await failure(piped(closing(end), upper(), sink(list))), list);
      }
      return seen;
    },
    "Duplex.from that fails": async () => {
      const one = Duplex.from(async function* (input) { for await (const chunk of input) throw fails(String(chunk)); });
      one.end("bad");
      const sinkOnly = Duplex.from(async () => { throw fails("sink"); });
      sinkOnly.on("error", () => {});
      sinkOnly.end("x");
      return [await failure(text(one)), await failure(promises.finished(sinkOnly)), await failure(Duplex.from(Promise.reject(fails("p"))).toArray()), await failure((async () => Duplex.from(1))()), await failure((async () => Duplex.from({}))()), await failure((async () => Duplex.from(() => 1))())];
    },
    "Duplex.from of a function that stops early": async () => {
      const one = Duplex.from(async function* (input) { for await (const chunk of input) { yield `${chunk}`; return; } });
      one.write("a");
      return one.toArray();
    },
    "addAbortSignal": async () => {
      const early = new AbortController(), late = new AbortController(), over = source("a");
      early.abort();
      const first = await failure(text(stream.addAbortSignal(early.signal, new Readable({read() {}}))));
      const done = await text(stream.addAbortSignal(late.signal, over));
      await wait();
      late.abort();
      await wait();
      return [first, done, show(over.errored), await failure((async () => stream.addAbortSignal({}, over))()), await failure((async () => stream.addAbortSignal(late.signal, {}))())];
    },
    "states of streams": async () => {
      const list = [], tell = one => [stream.isReadable(one), stream.isWritable?.(one), stream.isErrored(one), stream.isDisturbed(one)];
      const one = source("a", "b"), last = sink([]), broken = new PassThrough();
      list.push(tell(one), tell(last), tell(new PassThrough()));
      one.on("data", () => {});
      broken.on("error", () => {});
      broken.destroy(fails("x"));
      last.end();
      await wait();
      return [...list, tell(one), tell(last), tell(broken), tell({}), tell(null)];
    },

    "a stream at the end of its block": async () => {
      const done = one => { one.end?.("a"); one.resume?.(); return wait(); };
      const stopped = one => { one.destroy(); return wait(); };
      const failed = one => { one.destroy(fails("f")); return wait(); };
      const broken = {destroy(error, callback) { callback(fails("d")); }}, kept = {autoDestroy: false};
      const list = [];
      for (const [make, ...ways] of [
        [() => steps(["a"]), none, done, stopped, failed], [() => steps(["a"], kept), done], [() => steps(["a"], broken), none],
        [() => sink([]), none, one => { one.end("a"); }, done, stopped, failed], [() => sink([], kept), done], [() => sink([], broken), none],
        [() => new PassThrough(), none, done, one => { one.end("a"); }, stopped], [upper, one => { one.write("a"); }],
      ]) {
        for (const way of ways) {
          const seen = [], one = follow(seen, make(), "", ["end", "finish", "error", "close"]);
          const waits = way(one);
          if (waits) await waits; // The others stop before the next tick.
          list.push([await failure(one[Symbol.asyncDispose]()), one.destroyed, ...seen]);
        }
      }
      return list;
    },
    // ---- stream/consumers
    "consumers": async () => {
      const split = () => steps([Buffer.from([0xef, 0xbb, 0xbf, 0xe3]), Buffer.from([0x81, 0x82])]);
      return [
        await consumers.text(split()), (await consumers.buffer(split())).toString("hex"), (await consumers.arrayBuffer(split())).byteLength, await consumers.text(source()), await consumers.json(source('{"a"', ":[1]}")), (await consumers.json(source("{")).catch(error => error)).name,
        await consumers.text((async function* () { yield "é"; yield Buffer.from("a"); })()), await failure(consumers.text(source({}))), String(await consumers.buffer(source("é", "a"))), await failure(consumers.text(new Readable({read() { this.destroy(fails("c")); }}))),
        (await consumers.blob(source("abc"))).size, consumers.bytes ? [...await consumers.bytes(source("ab"))] : [97, 98],
      ];
    },

    "consumers of other chunks": async () => {
      const {buffer} = Uint8Array.from([0xe3, 0x81, 0x82, 0x62]);
      const values = () => source(buffer, new Uint16Array(buffer.slice(2)), new DataView(buffer, 3), "é");
      return [await consumers.text(values()), (await consumers.buffer(values())).toString("hex"), (await consumers.arrayBuffer(values())).byteLength, (await consumers.blob(values())).size, await consumers.text(source(new Uint8Array(buffer, 0, 1), buffer.slice(1)))];
    },

    // ---- Streams of other modules
    "a client that fetches keys": async () => served(keys, ({http, options, resolve, reject}) => {
      // Reads a response like libraries that verify JSON Web Tokens.
      const request = http.request(options, response => {
        const type = response.headers["content-type"];
        stream.pipeline([response, async body => {
          if (response.statusCode !== 200 || type !== "application/json") throw fails("response");
          const parts = [];
          for await (const part of body) parts.push(part);
          return JSON.parse(new TextDecoder("utf8", {fatal: true, ignoreBOM: true}).decode(Buffer.concat(parts)));
        }], (error, value) => error ? reject(error) : resolve(value));
      });
      request.on("error", reject);
      request.end();
    }),
    "a response that a function refuses": async () => served(keys, ({http, options, resolve}) => {
      http.get(options, response => stream.pipeline(response, async () => { throw fails("refused"); }, error => resolve([show(error), response.destroyed])));
    }),
    "a response with an encoding": async () => served(keys, ({http, options, resolve, reject}) => {
      http.get(options, response => { response.setEncoding("base64"); text(response).then(value => resolve([value, response.complete]), reject); });
    }),
    "a response through other streams": async () => served(keys, ({http, options, resolve, reject}) => {
      const list = [];
      http.get(options, response => promises.pipeline(response, upper(), sink(list)).then(() => resolve(list), reject));
    }),
    "a response for the consumers": async () => served(keys, ({http, options, resolve, reject}) => http.get(options, response => consumers.json(response).then(resolve, reject))),
    "a pipeline to a request and to an answer": async () => served((request, response) => stream.pipeline(request, upper(), response, () => {}), ({http, options, resolve, reject}) => {
      const request = http.request({...options, method: "POST"}, response => text(response).then(resolve, reject));
      stream.pipeline(source("a", "b"), request, error => error && reject(error));
    }),
    "pack and unpack": async () => {
      const zlib = load("node:zlib"), list = [];
      await promises.pipeline(source(Buffer.from("zip"), Buffer.from("ped")), zlib.createGzip(), zlib.createGunzip(), sink(list));
      return [list.join(""), await piped(source(zlib.gzipSync("one")), zlib.createGunzip(), text), String(Buffer.concat(await source(Buffer.from("two")).compose(zlib.createGzip()).compose(zlib.createGunzip()).toArray()))];
    },
    "unpack something else": async () => { const {createGunzip} = load("node:zlib"); return (await piped(source(Buffer.from("no zip data")), createGunzip(), text).catch(error => error)) instanceof Error; },
    "lines of a stream": async () => { const list = []; for await (const line of load("node:readline").createInterface({input: source("a\nb", "c\nd")})) list.push(line); return list; },

    // ---- events
    "events.once": async () => {
      const one = new events.EventEmitter(), list = [];
      setTimeout(() => { one.emit("a", 1, 2); one.emit("error", fails("e")); }, 1);
      const [value, error] = await Promise.all([events.once(one, "a"), failure(events.once(one, "b"))]);
      const own = events.once(one, "error");
      one.emit("error", fails("own"));
      list.push(value, error, show((await own)[0]), one.listenerCount("a"), one.listenerCount("error"));
      return list;
    },
    "events.once with a signal": async () => {
      const one = new events.EventEmitter(), controller = new AbortController(), {signal} = controller;
      setTimeout(() => controller.abort(), 1);
      return [await failure(events.once(one, "a", {signal})), one.listenerCount("a"), one.listenerCount("error"), await failure(events.once(one, "a", {signal})), await failure(events.once(one, "a", {signal: 1})), await failure(events.once({}, "a"))];
    },
    "events.once with a signal that aborted before the event": async () => {
      const one = new events.EventEmitter(), first = failure(events.once(one, "a", {signal: AbortSignal.abort()}));
      one.emit("a", 1);
      return [await first, one.listenerCount("a")];
    },
    "addAbortSignal with a signal that aborted before": () => {
      const one = new Readable({read() {}}).on("error", none);
      return [stream.addAbortSignal(AbortSignal.abort(), one) === one, one.destroyed, show(one.errored)];
    },
    "chunks and encodings that a sink refuses": () => [undefined, false].flatMap(decodeStrings => {
      const list = [], tried = (...input) => { try { return sink(list, {decodeStrings}).write(...input); } catch (error) { return show(error); } };
      return [...[5, [1], new ArrayBuffer(2), {}, undefined].map(chunk => tried(chunk)), ...["a", Buffer.from("a")].flatMap(chunk => ["bogus", "buffer", "latin1"].map(encoding => tried(chunk, encoding))), list];
    }),
    "a final that calls back twice": async () => {
      const seen = [];
      for (const [autoDestroy, again] of [[true], [false], [true, fails("again")], [false, fails("again")]]) {
        const list = [], one = follow(list, new Writable({autoDestroy, write(chunk, encoding, done) { done(); }, final(done) { done(); done(again); }}));
        one.end("a", error => list.push(`end ${show(error)}`));
        await wait();
        seen.push([list, one.destroyed, show(one.errored)]);
      }
      return seen;
    },
    "the error of a pipeline that closes or aborts before a stage fails": async () => {
      const seen = [];
      for (const way of ["close", "abort", "fail"]) {
        const controller = new AbortController(), {signal} = controller;
        const one = new Readable({read() {}, destroy(error, done) { done(fails("source")); }}), two = new Writable({write() {}});
        const result = failure(promises.pipeline(one, two, {signal}).catch(error => `${error.name} ${error.message}`));
        await wait();
        if (way === "close") two.destroy();
        else if (way === "abort") controller.abort();
        else two.destroy(fails("sink"));
        seen.push(await result);
      }
      return seen;
    },
    "a pipeline whose source closes before the sink took its last chunk": async () => {
      const list = [], one = bytes("a", "b", "c"), result = failure(promises.pipeline(one, slow(list, {highWaterMark: 1})));
      one.once("data", () => one.emit("close"));
      return [await result, list];
    },
    "events.once of an event target": async () => { const one = new EventTarget(); setTimeout(() => one.dispatchEvent(new Event("x")), 1); const [event] = await events.once(one, "x"); return event.type; },
    "events.on keeps every event": async () => {
      const one = new events.EventEmitter(), list = [], values = events.on(one, "x");
      one.emit("x", 1, "a");
      one.emit("x", 2);
      setTimeout(() => one.emit("x", 3), 1);
      for await (const value of values) { list.push(value); if (list.length === 3) break; }
      return [list, one.listenerCount("x"), one.listenerCount("error"), await values.next()];
    },
    "events.on with an error": async () => {
      const one = new events.EventEmitter(), list = [], values = events.on(one, "x");
      one.emit("x", 1);
      one.emit("error", fails("on"));
      try { for await (const value of values) list.push(value); } catch (error) { list.push(show(error)); }
      return [list, one.listenerCount("x")];
    },
    "events.on with a signal": async () => {
      const one = new events.EventEmitter(), controller = new AbortController(), {signal} = controller, list = [];
      setTimeout(() => controller.abort(), 1);
      try { for await (const value of events.on(one, "x", {signal})) list.push(value); } catch (error) { list.push(show(error)); }
      return [list, one.listenerCount("x"), await failure((async () => events.on(one, "x", {signal}))())];
    },
    "events.on with a closing event": async () => { const one = new events.EventEmitter(), list = []; setTimeout(() => { one.emit("x", 1); one.emit("end"); one.emit("x", 2); }, 1); for await (const [value] of events.on(one, "x", {close: ["end"]})) list.push(value); return list; },
    "events.on holds its source back": async () => {
      const one = new events.EventEmitter(), list = [];
      Object.assign(one, {pause() { list.push("pause"); }, resume() { list.push("resume"); }});
      const values = events.on(one, "x", {highWaterMark: 2, lowWaterMark: 1});
      for (const value of [1, 2, 3]) one.emit("x", value);
      for (let at = 0; at < 3; at++) list.push((await values.next()).value);
      await values.return();
      return [list, await failure((async () => events.on(one, "x", {highWaterMark: 0}))())];
    },
    "events.on holds its source back again": async () => {
      const one = new events.EventEmitter(), list = [];
      Object.assign(one, {pause() { list.push("pause"); }, resume() { list.push("resume"); }});
      const values = events.on(one, "x", {highWaterMark: 1});
      for (const round of [1, 2]) {
        for (const value of ["a", "b", "c"]) {
          one.emit("x", value + round);
          list.push(value);
        }
        for (let at = 0; at < 3; at++) list.push((await values.next()).value[0]);
      }
      await values.return();
      return list;
    },
    "events.on and events.once of errors": async () => {
      const one = new events.EventEmitter(), values = events.on(one, "x"), errors = events.on(one, "error"), first = events.once(one, "error");
      one.emit("error", fails("e"));
      const list = [await failure(values.next()), await values.next(), (await errors.next()).value.map(show), (await first).map(show)];
      await errors.return();
      const target = new EventTarget(), heard = events.once(target, "y");
      target.dispatchEvent(new Event("y"));
      return [...list, (await heard).map(event => event.type), one.listenerCount("error")];
    },
    "events.on that is stopped": async () => {
      const one = new events.EventEmitter(), values = events.on(one, "x"), next = values.next();
      await values.return();
      const other = events.on(one, "x"), waiting = failure(other.next());
      other.throw(fails("t"));
      return [await next, await values.next(), one.listenerCount("x"), await waiting, await failure((async () => other.throw("t"))())];
    },
  };
};

// JSON has no undefined.
const plain = value => JSON.parse(JSON.stringify([value], (key, part) => part === undefined ? "undefined" : part))[0];
module.exports = {cases, plain};

if (require.main === module) {
  (async () => {
    const lines = [];
    for (const [name, observe] of Object.entries(cases(require))) lines.push(`${JSON.stringify(name)}: ${JSON.stringify(plain(await observe()))}`);
    process.stdout.write(`{\n${lines.join(",\n")}\n}\n`);
  })();
}
