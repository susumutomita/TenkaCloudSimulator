// A small double of the stream and events modules in the Lambda runtime of the
// AWS Emulator, with the gaps that a comparison with Node.js found there. Only
// the constructors and the fields they set matter to node_stream.cjs.
"use strict";

class Emitter {
  static defaultMaxListeners = 10;
  constructor() { Emitter.start(this); }
  static start(one) { one._events = Object.create(null); }
  _of(name) { return (this._events ??= Object.create(null))[name] ??= []; }
  on(name, listener) { this._of(name).push(listener); return this; }
  prependListener(name, listener) { this._of(name).unshift(listener); return this; }
  once(name, listener) {
    const wrapper = (...values) => { this.removeListener(name, wrapper); listener.apply(this, values); };
    wrapper.listener = listener;
    return this.on(name, wrapper);
  }
  removeListener(name, listener) {
    const at = this._of(name).findIndex(one => one === listener || one.listener === listener);
    if (at >= 0) this._of(name).splice(at, 1);
    return this;
  }
  removeAllListeners(name) {
    if (name === undefined) Emitter.start(this);
    else this._events[name] = [];
    return this;
  }
  listenerCount(name) { return this._of(name).length; }
  // An error that nobody listens for is lost.
  emit(name, ...values) {
    const listeners = [...this._of(name)];
    for (const listener of listeners) listener.apply(this, values);
    return listeners.length > 0;
  }
}
Object.assign(Emitter.prototype, {addListener: Emitter.prototype.on, off: Emitter.prototype.removeListener});
Emitter.EventEmitter = Emitter;

// Functions, because the runtime calls them on its own objects.
function Readable(options) {
  Emitter.start(this);
  this.readable = true;
  this.readableEnded = false;
  this.destroyed = false;
  this._queue = [];
  this._options = options ??= {};
  if (options.read) this._read = options.read;
}
Object.setPrototypeOf(Readable.prototype, Emitter.prototype);
Object.assign(Readable.prototype, {
  _read() {},
  // The runtime reads once and gives chunks as they were pushed.
  push(chunk) {
    if (chunk === null) this._ended = true;
    else this._queue.push(chunk);
    this._drain();
    return chunk !== null;
  },
  _drain() {
    while (this._flowing && this._queue.length > 0) this.emit("data", this._queue.shift());
    if (!this._flowing || !this._ended || this.readableEnded) return;
    this.readableEnded = true;
    this.emit("end");
    this.emit("close");
  },
  on(name, listener) {
    Emitter.prototype.on.call(this, name, listener);
    return name === "data" ? this.resume() : this;
  },
  resume() {
    if (!this._flowing) Promise.resolve().then(() => { this._read(); this._drain(); });
    this._flowing = true;
    return this;
  },
  pipe(sink) { return this.on("data", chunk => sink.write(chunk)).on("end", () => sink.end()), sink; },
  setEncoding(encoding) { this._encoding = encoding; return this; },
  destroy(error) { this.destroyed = true; if (error) this.emit("error", error); this.emit("close"); return this; },
});
Readable.from = values => { const one = new Readable(); one._read = () => { for (const value of values) one.push(value); one.push(null); }; return one; };

function Writable(options) {
  Emitter.start(this);
  this.writable = true;
  this.writableEnded = false;
  this.writableFinished = false;
  this.destroyed = false;
  this._options = options ??= {};
  if (options.write) this._write = options.write;
  if (options.final) this._final = options.final;
}
Object.setPrototypeOf(Writable.prototype, Emitter.prototype);
const writing = {
  _write(chunk, encoding, done) { done(); },
  write(chunk, encoding, done) { this._write(chunk, encoding, error => { if (error) this.emit("error", error); done?.(error); }); return true; },
  // The runtime does not wait for the writes before.
  end() {
    this.writableEnded = true;
    const finish = () => { this.writableFinished = true; this.emit("finish"); this.emit("close"); };
    if (this._final) this._final(finish);
    else finish();
    return this;
  },
  cork() {},
  uncork() {},
};
Object.assign(Writable.prototype, writing, {destroy: Readable.prototype.destroy});

function Duplex(options) {
  Readable.call(this, options);
  Writable.call(this, options);
}
Object.setPrototypeOf(Duplex.prototype, Readable.prototype);
Object.assign(Duplex.prototype, writing);

function Transform(options) {
  Duplex.call(this, options);
  if (options?.transform) this._transform = options.transform;
  if (options?.flush) this._flush = options.flush;
}
const transforming = {
  _transform(chunk, encoding, done) { done(null, chunk); },
  _write(chunk, encoding, done) { this._transform(chunk, encoding, (error, value) => { if (value !== undefined) this.push(value); done(error); }); },
  _final(done) { this.push(null); done(); },
};
Object.setPrototypeOf(Transform.prototype, Duplex.prototype);
Object.assign(Transform.prototype, writing, transforming);

function PassThrough(options) { Transform.call(this, options); }
Object.setPrototypeOf(PassThrough.prototype, Transform.prototype);
Object.assign(PassThrough.prototype, writing, transforming);

for (const Class of [Readable, Writable, Duplex, Transform, PassThrough]) Object.defineProperty(Class.prototype, "constructor", {value: Class, writable: true, configurable: true});

const finished = one => new Promise((resolve, reject) => one.on("error", reject).on("end", resolve).on("finish", resolve).on("close", resolve));
const pipeline = (...stages) => finished(stages.reduce((one, stage) => one.pipe(stage)));
module.exports = {
  events: Emitter,
  stream: {Readable, Writable, Duplex, Transform, PassThrough, Stream: Readable, pipeline, finished, promises: {pipeline, finished}},
};
