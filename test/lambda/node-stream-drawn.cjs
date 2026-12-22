// Draws streams, pipelines and joined streams from a seed, uses them, and
// returns a log of all that happens. node-stream.test.mjs compares the logs of
// the repaired modules with those of Node.js 24.19.0, whose hashes are in
// node-stream-drawn.json:
//
//   node test/lambda/node-stream-drawn.cjs > test/lambda/node-stream-drawn.json
//   node test/lambda/node-stream-drawn.cjs readable 12   # shows one log
"use strict";

const {createHash} = require("node:crypto");

// The mulberry32 generator.
const drawing = seed => {
  let state = seed;
  const number = () => {
    state = state + 0x6D2B79F5 | 0;
    let mixed = Math.imul(state ^ state >>> 15, 1 | state);
    mixed = mixed + Math.imul(mixed ^ mixed >>> 7, 61 | mixed) ^ mixed;
    return ((mixed ^ mixed >>> 14) >>> 0) / 4294967296;
  };
  const chance = share => number() < share;
  const pick = (...values) => values[Math.floor(number() * values.length)];
  return {chance, pick, times: (count, make) => Array.from({length: count}, make)};
};
const turn = () => new Promise(resolve => setImmediate(resolve));
const code = error => error ? error.code ?? error.message : String(error);
const show = value => {
  if (Buffer.isBuffer(value)) return `<${value.toString("latin1")}>`;
  return typeof value === "string" ? `"${value}"` : typeof value === "object" ? JSON.stringify(value) : String(value);
};
const fields = [
  "readable", "writable", "destroyed", "closed", "readableEnded", "writableEnded", "writableFinished", "readableLength", "writableLength", "readableFlowing",
  "writableNeedDrain", "writableCorked", "readableDidRead", "readableAborted", "writableAborted", "readableEncoding",
];
const state = one => `${fields.map(name => ({true: "T", false: "F", undefined: "-"})[one[name]] ?? String(one[name])).join("")} ${code(one.errored)}`;

// Logs an error that `action` throws.
const careful = (log, action) => {
  try {
    action();
  } catch (error) {
    log.push(`threw ${code(error)}`);
  }
};
// Answers the callbacks of a stream now, in a later tick or turn, or with an error.
const answers = ({pick, times}, log, errors) => {
  const plan = times(9, () => pick("now", "now", "turn", "turn", "tick", "error"));
  let at = 0;
  return done => {
    const kind = plan[at++ % plan.length];
    const error = kind === "error" && at % errors === 0 ? new Error("answer") : undefined;
    const answer = () => careful(log, () => done(error));
    if (kind === "turn") setImmediate(answer);
    else if (kind === "tick") Promise.resolve().then(answer);
    else answer();
  };
};
// A read that gives all its values at some time.
const giving = ({pick, times}, log, errors) => {
  const plan = times(8, () => pick("one", "two", "turn", "turn", "empty", "three", "error"));
  let at = 0;
  return function () {
    log.push("read");
    const kind = plan[at++], text = String.fromCharCode(96 + at);
    if (kind === undefined) this.push(null);
    else if (kind === "turn") setImmediate(() => careful(log, () => this.push(text)));
    else if (kind === "empty") this.push("");
    else if (kind === "error" && at % errors === 0) this.destroy(new Error("read"));
    else for (let count = {two: 2, three: 3}[kind] ?? 1; count > 0; count--) this.push(text.repeat(count));
  };
};

const kinds = {
  readable: (stream, draw, log) => alone("readable", stream, draw, log),
  writable: (stream, draw, log) => alone("writable", stream, draw, log),
  transform: (stream, draw, log) => alone("transform", stream, draw, log),
  duplex: (stream, draw, log) => alone("duplex", stream, draw, log),

  async pipeline(stream, draw, log) {
    const {chance, pick} = draw, streams = [];
    const seen = (name, one) => {
      streams.push([name, one]);
      for (const event of ["end", "finish", "close"]) one.on(event, () => log.push(`${name} ${event}`));
      if (chance(0.3)) one.on("error", error => log.push(`${name} error ${code(error)}`));
      return one;
    };
    const base = () => ({highWaterMark: pick(undefined, 1, 3), autoDestroy: chance(0.9), emitClose: chance(0.95)});
    const words = ["a", "bb", "ccc", "d"];
    async function* generated() {
      for (const word of words) {
        if (word === "ccc" && broken === "source") throw new Error("generated");
        if (chance(0.3)) await turn();
        yield word;
      }
    }
    const broken = pick("source", "middle", "sink", "abort", "early", "", "", "");
    const sources = {
      iterable: () => words,
      generator: () => generated,
      generated: () => generated(),
      from: () => seen("source", stream.Readable.from(words)),
      reading: () => seen("source", new stream.Readable({...base(), read: giving(draw, log, broken === "source" ? 1 : 99)})),
      ended: () => {
        const one = seen("source", new stream.PassThrough(base()));
        one.end("all");
        return one;
      },
    };
    const middles = {
      transform: name => {
        const answer = answers(draw, log, broken === "middle" ? 1 : 99);
        return seen(name, new stream.Transform({...base(), transform(chunk, encoding, done) { answer(error => done(error, chunk)); }}));
      },
      through: name => seen(name, new stream.PassThrough(base())),
      half: name => seen(name, new stream.PassThrough({...base(), allowHalfOpen: false})),
      generator: name => async function* (input) {
        for await (const chunk of input) {
          yield `${chunk}!`;
          if (broken === "middle") throw new Error(name);
          if (broken === "early") return;
        }
      },
    };
    const sinks = {
      writing: () => {
        const answer = answers(draw, log, broken === "sink" ? 1 : 99);
        return seen("sink", new stream.Writable({...base(), write(chunk, encoding, done) { log.push(`write ${show(chunk)}`); answer(done); }, ...chance(0.3) && {final: done => answer(done)}}));
      },
      through: () => seen("sink", new stream.PassThrough(base())),
      function: () => async input => {
        let all = "";
        for await (const chunk of input) {
          all += chunk;
          if (broken === "sink") throw new Error("function");
          if (broken === "early") break;
        }
        return all;
      },
      generator: () => async function* (input) { for await (const chunk of input) yield `${chunk}?`; },
    };
    const stages = [
      sources[pick(...Object.keys(sources))](), ...draw.times(pick(0, 1, 1, 2), (none, at) => middles[pick(...Object.keys(middles))](`middle ${at}`)),
      sinks[pick(...Object.keys(sinks))](),
    ];
    const ended = (error, value) => log.push(`over ${code(error)} ${show(value)}`), controller = new AbortController();
    const abort = broken === "abort" ? pick(0, 1, 3) : undefined;
    if (abort === 0) controller.abort();
    let result;
    if (chance(0.5) || broken === "abort") {
      const options = {...chance(0.3) && {end: false}, ...broken === "abort" && {signal: controller.signal}};
      stream.promises.pipeline(...stages, options).then(value => ended(undefined, value), ended);
    } else {
      result = stream.pipeline(...chance(0.2) ? [stages] : stages, ended);
      if (typeof result?.on === "function" && chance(0.7)) result.on("data", chunk => log.push(`data ${show(chunk)}`));
    }
    for (let at = 0; at < 14; at++) {
      if (at === abort) controller.abort();
      if (at === 2 && broken === "early" && chance(0.5)) pick(...streams, ["none", undefined])[1]?.destroy();
      await turn();
    }
    for (const [name, one] of streams) log.push(`${name} ${state(one)} ${["error", "close", "finish", "end", "data", "drain"].map(event => one.listenerCount(event))}`);
  },

  // finished, compose, Duplex.from and the iterator of a stream
  async joined(stream, draw, log) {
    const {chance, pick} = draw, base = () => ({highWaterMark: pick(undefined, 1, 3), autoDestroy: chance(0.85), emitClose: chance(0.95)});
    const answer = answers(draw, log, pick(1, 99, 99));
    const reading = () => new stream.Readable({...base(), read: giving(draw, log, pick(1, 99, 99))});
    const writing = () => new stream.Writable({...base(), write(chunk, encoding, done) { log.push(`write ${show(chunk)}`); answer(done); }});
    const changing = () => new stream.Transform({...base(), allowHalfOpen: chance(0.8), transform(chunk, encoding, done) { answer(error => done(error, chunk)); }});
    const words = async function* (input) { for await (const chunk of input) yield `${chunk}!`; };
    const one = {
      readable: reading, writable: writing, transform: changing, duplex: () => new stream.Duplex({...base(), allowHalfOpen: chance(0.8), read: giving(draw, log, 99), write(chunk, encoding, done) { answer(done); }}),
      pair: () => stream.Duplex.from({readable: reading(), writable: writing()}), half: () => stream.Duplex.from(chance(0.5) ? {readable: reading()} : {writable: writing()}),
      words: () => stream.Duplex.from(words), eater: () => stream.Duplex.from(async input => { for await (const chunk of input) log.push(`eat ${show(chunk)}`); }),
      composed: () => stream.compose(changing(), chance(0.5) ? words : changing()), source: () => stream.compose(reading(), changing()), sink: () => stream.compose(changing(), writing()),
    }[pick("readable", "writable", "transform", "duplex", "pair", "half", "words", "eater", "composed", "source", "sink")]();
    for (const event of ["end", "finish", "close"]) one.on(event, () => log.push(event));
    if (chance(0.9)) one.on("error", error => log.push(`error ${code(error)}`));
    const watch = name => {
      const controller = new AbortController();
      const options = {...chance(0.3) && {readable: chance(0.5)}, ...chance(0.3) && {writable: chance(0.5)}, ...chance(0.15) && {error: false}, ...chance(0.2) && {signal: controller.signal}};
      const forget = stream.finished(one, options, error => log.push(`${name} ${code(error)}`));
      return pick(() => {}, () => {}, forget, () => controller.abort());
    };
    const actions = [];
    const steps = ["write", "write", "end", "data", "iterate", "destroy", "watch", "stop", "abort", "nothing", "nothing"];
    actions.push(watch("first"));
    for (let at = 0; at < 9; at++) {
      const step = pick(...steps);
      log.push(`> ${step}`);
      if (step === "write" && one.writable) log.push(String(one.write("xyz".slice(at % 3))));
      else if (step === "end" && one.writable) one.end();
      else if (step === "data" && one.readable) one.on("data", chunk => log.push(`data ${show(chunk)}`));
      else if (step === "destroy" && chance(0.3)) one.destroy(chance(0.5) ? new Error("destroy") : undefined);
      else if (step === "watch") actions.push(watch(`later ${at}`));
      else if (step === "stop") actions.pop()?.();
      else if (step === "abort" && chance(0.3)) {
        const controller = new AbortController();
        stream.addAbortSignal(controller.signal, one);
        actions.push(() => controller.abort());
      } else if (step === "iterate" && one.readable) {
        const limit = pick(1, 2, 99), options = chance(0.5) ? {destroyOnReturn: chance(0.5)} : undefined;
        (async () => {
          let count = 0;
          for await (const chunk of one.iterator(options)) {
            log.push(`value ${show(chunk)}`);
            if (++count === limit) break;
          }
          log.push("iterated");
        })().catch(error => log.push(`iterated ${code(error)}`));
      }
      log.push(state(one));
      if (chance(0.6)) await turn();
    }
    for (let at = 0; at < 10; at++) await turn();
    log.push(state(one), String([stream.isReadable(one), stream.isWritable(one), stream.isErrored(one), stream.isDisturbed(one)]));
  },
};

// Calls the methods of one stream.
async function alone(kind, stream, draw, log) {
  const {chance, pick} = draw, reads = kind !== "writable", writes = kind !== "readable";
  const base = {objectMode: chance(0.25), highWaterMark: pick(undefined, 0, 1, 3, 5), autoDestroy: chance(0.85), emitClose: chance(0.95), allowHalfOpen: chance(0.8)};
  const answer = answers(draw, log, 4);
  const hook = (name, share) => chance(share) && {[name]: done => { log.push(name); answer(done); }};
  const destroy = chance(0.3) && {destroy(error, done) { log.push(`destroy ${code(error)}`); answer(() => done(error)); }};
  const reading = {read: giving(draw, log, 4)};
  const writing = {
    write(chunk, encoding, done) { log.push(`write ${show(chunk)} ${encoding}`); answer(done); }, ...hook("final", 0.4),
    ...chance(0.3) && {writev(chunks, done) { log.push(`writev ${chunks.map(({chunk, encoding}) => show(chunk) + encoding)} ${chunks.allBuffers}`); answer(done); }},
  };
  const changing = {
    transform(chunk, encoding, done) { log.push(`transform ${show(chunk)}`); answer(error => done(error, chunk)); }, ...hook("final", 0.2),
    ...chance(0.5) && {flush(done) { log.push("flush"); done(null, "f"); }},
  };
  const [Class, methods] = {readable: [stream.Readable, reading], writable: [stream.Writable, writing], transform: [stream.Transform, changing], duplex: [stream.Duplex, {...reading, ...writing}]}[kind];
  const one = new Class({...base, ...methods, ...destroy, ...hook("construct", 0.15)});
  for (const event of ["end", "finish", "close", "drain", "pause", "resume", "prefinish"]) one.on(event, () => log.push(event));
  if (chance(0.9)) one.on("error", error => log.push(`error ${code(error)}`));
  let heard = 0;
  const data = chunk => log.push(`data ${show(chunk)}`), sinks = [];
  const readable = () => {
    log.push("readable");
    if (++heard % 3 === 0) return;
    for (let chunk; (chunk = one.read()) !== null;) log.push(`got ${show(chunk)}`);
  };
  const done = name => chance(0.4) ? [error => log.push(`${name} ${code(error)}`)] : [];
  const read = {
    read: () => log.push(show(one.read())),
    "read some": () => log.push(show(one.read(pick(0, 1, 2, 4)))),
    "on data": () => one.on("data", data),
    "on readable": () => one.on("readable", readable),
    "off data": () => one.removeListener("data", data),
    "off readable": () => one.removeListener("readable", readable),
    pause: () => one.pause(),
    resume: () => one.resume(),
    push: () => kind !== "transform" && log.push(String(one.push("pp"))),
    unshift: () => log.push(String(one.unshift("u"))),
    encoding: () => chance(0.3) && one.setEncoding("utf8"),
    unpipe: () => one.unpipe(pick(undefined, sinks[0])),
    pipe() {
      const name = `sink ${sinks.length}`, sinkAnswer = answers(draw, log, 9);
      const sink = new stream.Writable({highWaterMark: pick(1, 3, 20), write(chunk, encoding, next) { log.push(`${name} ${show(chunk)}`); sinkAnswer(next); }});
      for (const event of ["finish", "unpipe"]) sink.on(event, () => log.push(`${name} ${event}`));
      sink.on("error", error => log.push(`${name} error ${code(error)}`));
      sinks.push(sink);
      one.pipe(sink, pick(undefined, {end: false}));
    },
  };
  const write = {
    write: () => log.push(String(one.write("xyz".repeat(pick(1, 2)), ...done("written")))),
    "write more": () => log.push(String(one.write("w"))),
    end: () => chance(0.4) && one.end(...done("ended")),
    "end with": () => chance(0.3) && one.end("e", ...done("ended")),
    cork: () => one.cork(),
    uncork: () => one.uncork(),
  };
  const both = {destroy: () => chance(0.25) && one.destroy(chance(0.5) ? new Error("destroy") : undefined), nothing: () => {}};
  const steps = {...reads && read, ...writes && write, ...both};
  for (let at = 0; at < 14; at++) {
    const step = pick(...Object.keys(steps));
    log.push(`> ${step}`);
    careful(log, steps[step]);
    log.push(state(one));
    if (chance(0.5)) await turn();
  }
  for (let at = 0; at < 12; at++) await turn();
  log.push(state(one));
}

// Returns the log of one drawing. `caught` gets a function for the errors that
// would end the process.
async function drawn(stream, kind, seed, caught) {
  const log = [];
  caught(error => log.push(`uncaught ${code(error)}`));
  await kinds[kind](stream, drawing(seed), log);
  caught(() => {});
  return log;
}
const hash = log => createHash("sha256").update(log.join("\n")).digest("base64").slice(0, 8);
module.exports = {drawn, hash, kinds: Object.keys(kinds)};

if (require.main === module) {
  let report = () => {};
  process.on("uncaughtException", error => report(error)).on("unhandledRejection", error => report(error));
  const log = (kind, seed) => drawn(require("node:stream"), kind, seed, listener => { report = listener; });
  const [only, seed] = process.argv.slice(2);
  (async () => {
    if (only) return console.log((await log(only, Number(seed))).join("\n"));
    const lines = [];
    for (const kind of Object.keys(kinds)) {
      const hashes = [];
      for (let at = 0; at < 200; at++) hashes.push(hash(await log(kind, at)));
      lines.push(`"${kind}": [\n${hashes.map((one, at) => `"${one}"${at === 199 ? "" : at % 10 === 9 ? ",\n" : ", "}`).join("")}\n]`);
    }
    console.log(`{\n${lines.join(",\n")}\n}`);
  })();
}
