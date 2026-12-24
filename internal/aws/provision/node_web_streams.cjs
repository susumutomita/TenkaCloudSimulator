// Gives functions the ReadableStream of Node.js in a Lambda runtime of the AWS
// Emulator that has none (docs/aws-service-routing.md). It follows the Streams
// Standard for default readers. Parts that are missing are refused by name.
"use strict";

if (globalThis.ReadableStream !== undefined) return;

const {Readable} = require("node:stream");

const set = (owner, name, value) => Object.defineProperty(owner, name, {value, writable: true, configurable: true});
const coded = (code, message, Kind = TypeError) => Object.assign(new Kind(message), {code});
const unsupported = what => new TypeError(`The AWS Emulator's Lambda runtime does not support ${what}`);
const invalidState = message => coded("ERR_INVALID_STATE", `Invalid state: ${message}`);
const nothing = () => {};
// Somebody may wait for such a promise, but nobody has to.
const deferred = () => {
  const result = Promise.withResolvers();
  result.promise.catch(nothing);
  return result;
};
const attempt = async run => run();

const method = (source, name) => {
  const given = source[name];
  if (given === undefined) return nothing;
  if (typeof given !== "function") throw coded("ERR_INVALID_ARG_TYPE", `The "source.${name}" property must be of type function`);
  return (...input) => Reflect.apply(given, source, input);
};

// What a stream does. The public classes hold one of these and check their input.
class Flow {
  queue = [];
  size = 0;
  state = "open"; // Then "closed" or "failed".
  closing = false; // The source has closed, but the queue still has chunks.
  disturbed = false; // Somebody has read or cancelled.
  hold; // Of the reader: the reads that wait, and its promise `closed`.
  started = false;
  pulling = false;
  again = false;

  constructor(source, limit, measure, bytes) {
    Object.assign(this, {limit, measure, bytes, pull: method(source, "pull"), stop: method(source, "cancel")});
    this.controller = Object.create(ReadableStreamDefaultController.prototype);
    flows.set(this.controller, this);
    const ready = method(source, "start")(this.controller);
    Promise.resolve(ready).then(() => {
      this.started = true;
      this.ask();
    }, error => this.fail(error));
  }

  get room() {
    return this.state === "open" ? this.limit - this.size : this.state === "closed" ? 0 : null;
  }

  // Asks the source for a chunk if somebody waits or the queue has room.
  ask() {
    if (!this.started || this.closing || this.state !== "open" || !(this.hold?.reads.length > 0 || this.room > 0)) return;
    if (this.pulling) {
      this.again = true;
      return;
    }
    this.pulling = true;
    attempt(() => this.pull(this.controller)).then(() => {
      this.pulling = false;
      if (!this.again) return;
      this.again = false;
      this.ask();
    }, error => this.fail(error));
  }

  check() {
    if (this.closing || this.state !== "open") throw invalidState("Controller is already closed");
  }

  enqueue(chunk) {
    if (this.bytes) {
      if (!ArrayBuffer.isView(chunk)) throw coded("ERR_INVALID_ARG_TYPE", 'The "chunk" argument must be an instance of Buffer, TypedArray, or DataView');
      if (chunk.byteLength === 0) throw invalidState("chunk ArrayBuffer is zero-length or detached");
    }
    this.check();
    if (this.bytes) chunk = new Uint8Array(chunk.buffer, chunk.byteOffset, chunk.byteLength).slice();
    if (this.hold?.reads.length > 0) {
      this.hold.reads.shift().resolve({value: chunk, done: false});
    } else {
      try {
        const {measure} = this;
        const size = Number(measure(chunk));
        if (!(size >= 0 && size < Infinity)) throw coded("ERR_INVALID_ARG_VALUE", "The size of a chunk is invalid", RangeError);
        this.queue.push({chunk, size});
        this.size += size;
      } catch (error) {
        this.fail(error);
        throw error;
      }
    }
    this.ask();
  }

  close() {
    this.check();
    this.closing = true;
    if (this.queue.length === 0) this.finish();
  }

  finish() {
    this.state = "closed";
    this.settle();
  }

  fail(error) {
    if (this.state !== "open") return;
    Object.assign(this, {state: "failed", error});
    this.settle();
  }

  // Tells the reader about the end. Nobody can read the chunks or ask the source
  // any more, so a stream that somebody still has keeps neither.
  settle() {
    if (this.state === "open") return;
    this.queue = [];
    this.pull = this.stop = this.measure = undefined;
    if (!this.hold) return;
    const {reads, closed} = this.hold;
    for (const read of reads.splice(0)) this.state === "closed" ? read.resolve({value: undefined, done: true}) : read.reject(this.error);
    this.state === "closed" ? closed.resolve() : closed.reject(this.error);
  }

  async read() {
    this.disturbed = true;
    if (this.state === "failed") throw this.error;
    if (this.state === "closed") return {value: undefined, done: true};
    if (this.queue.length === 0) {
      const read = deferred();
      this.hold.reads.push(read);
      this.ask();
      return read.promise;
    }
    const {chunk, size} = this.queue.shift();
    this.size -= size;
    if (this.closing && this.queue.length === 0) this.finish();
    else this.ask();
    return {value: chunk, done: false};
  }

  async cancel(reason) {
    this.disturbed = true;
    if (this.state === "failed") throw this.error;
    if (this.state === "closed") return;
    const {stop} = this;
    this.finish();
    await stop(reason);
  }
}

const flows = new WeakMap(); // Of streams and controllers.
const flowOf = (object, Class) => {
  if (!(object instanceof Class && flows.has(object))) throw coded("ERR_INVALID_THIS", `Value of "this" must be of type ${Class.name}`);
  return flows.get(object);
};

class ReadableStreamDefaultController {
  constructor() { throw coded("ERR_ILLEGAL_CONSTRUCTOR", "Illegal constructor"); }
  get desiredSize() { return flowOf(this, ReadableStreamDefaultController).room; }
  // A source of bytes may ask for the buffer of a "byob" reader. There is none.
  get byobRequest() { return flowOf(this, ReadableStreamDefaultController).bytes ? null : undefined; }
  enqueue(chunk) { flowOf(this, ReadableStreamDefaultController).enqueue(chunk); }
  close() { flowOf(this, ReadableStreamDefaultController).close(); }
  error(reason) { flowOf(this, ReadableStreamDefaultController).fail(reason); }
}

class ReadableStreamDefaultReader {
  #flow;
  #hold = {reads: [], closed: deferred()};

  constructor(stream) {
    if (!flows.has(stream) || !(stream instanceof ReadableStream)) throw coded("ERR_INVALID_ARG_TYPE", 'The "stream" argument must be an instance of ReadableStream');
    this.#flow = flows.get(stream);
    if (this.#flow.hold) throw invalidState("ReadableStream is locked");
    this.#flow.hold = this.#hold;
    this.#flow.settle();
  }

  #attached() {
    if (this.#flow.hold !== this.#hold) throw invalidState("The reader is not attached to a stream");
    return this.#flow;
  }

  get closed() { return this.#hold.closed.promise; }
  async read() { return this.#attached().read(); }
  async cancel(reason) { return this.#attached().cancel(reason); }

  releaseLock() {
    if (this.#flow.hold !== this.#hold) return;
    this.#flow.hold = undefined;
    const error = invalidState("Releasing reader");
    for (const read of this.#hold.reads.splice(0)) read.reject(error);
    this.#hold.closed.reject(error);
    this.#hold.closed = deferred();
    this.#hold.closed.reject(error);
  }
}

// The iterator of `for await`. Its steps run one after the other.
const iterate = (reader, preventCancel) => {
  let last = Promise.resolve();
  let ended = false;
  const step = run => last = last.then(run, run);
  const end = () => {
    ended = true;
    reader.releaseLock();
  };
  return {
    next: () => step(async () => {
      if (ended) return {value: undefined, done: true};
      try {
        const result = await reader.read();
        if (result.done) end();
        return result;
      } catch (error) {
        end();
        throw error;
      }
    }),
    return: value => step(async () => {
      if (!ended) {
        const cancelled = preventCancel ? undefined : reader.cancel(value);
        end();
        await cancelled;
      }
      return {value, done: true};
    }),
    [Symbol.asyncIterator]() { return this; },
  };
};

const branch = (stream, bytes) => {
  const reader = stream.getReader();
  const controllers = [];
  const reasons = new Map();
  const cancelled = deferred();
  let reading = false;
  let last;
  const each = run => controllers.forEach((controller, at) => { if (!reasons.has(at)) run(controller, at); });
  const pull = () => {
    if (reading) return; // The chunk is for both.
    reading = true;
    last = reader.read().then(({value, done}) => {
      reading = false;
      if (done) {
        each(controller => controller.close());
        cancelled.resolve();
        return;
      }
      each(controller => controller.enqueue(value));
    }, nothing);
  };
  reader.closed.catch(async error => {
    await last; // The chunk before the failure comes first.
    each(controller => controller.error(error));
    cancelled.resolve();
  });
  return [0, 1].map(at => new ReadableStream({
    ...(bytes && {type: "bytes"}),
    start(controller) { controllers[at] = controller; },
    pull,
    cancel(reason) {
      reasons.set(at, reason);
      if (reasons.size === 2) cancelled.resolve(reader.cancel([reasons.get(0), reasons.get(1)]));
      return cancelled.promise;
    },
  }));
};

class ReadableStream {
  constructor(source = {}, strategy = {}) {
    if (source === null || !["object", "function"].includes(typeof source)) throw coded("ERR_INVALID_ARG_TYPE", 'The "source" argument must be of type object');
    const bytes = source.type !== undefined;
    if (bytes && `${source.type}` !== "bytes") throw coded("ERR_INVALID_ARG_VALUE", `The property 'source.type' is invalid. Received ${source.type}`);
    if (source.autoAllocateChunkSize !== undefined) throw unsupported("autoAllocateChunkSize of a ReadableStream");
    const {highWaterMark = bytes ? 0 : 1, size} = strategy ?? {};
    if (size !== undefined && typeof size !== "function") throw coded("ERR_INVALID_ARG_TYPE", 'The "strategy.size" property must be of type function');
    if (!(highWaterMark >= 0) || bytes && size) throw coded("ERR_INVALID_ARG_VALUE", "The strategy of the stream is invalid", RangeError);
    flows.set(this, new Flow(source, Number(highWaterMark), bytes ? chunk => chunk.byteLength : size ?? (() => 1), bytes));
  }

  static from(iterable) {
    const start = iterable[Symbol.asyncIterator] ?? iterable[Symbol.iterator];
    if (typeof start !== "function") throw coded("ERR_ARG_NOT_ITERABLE", "The argument must be iterable");
    const iterator = Reflect.apply(start, iterable, []);
    return new ReadableStream({
      async pull(controller) {
        const {value, done} = await iterator.next();
        if (done) controller.close();
        else controller.enqueue(await value);
      },
      async cancel(reason) { await iterator.return?.(reason); },
    }, {highWaterMark: 0});
  }

  get locked() { return flowOf(this, ReadableStream).hold !== undefined; }
  // Node.js has the same symbols. The stream module and tenka-fetch.cjs ask for them.
  get [Symbol.for("nodejs.stream.disturbed")]() { return flowOf(this, ReadableStream).disturbed; }
  get [Symbol.for("nodejs.stream.errored")]() { return flowOf(this, ReadableStream).state === "failed"; }
  get [Symbol.for("nodejs.stream.readable")]() { return flowOf(this, ReadableStream).state === "open"; }

  getReader(options) {
    const mode = options?.mode;
    if (mode === undefined) return new ReadableStreamDefaultReader(this);
    if (`${mode}` === "byob") throw unsupported('a "byob" reader of a ReadableStream');
    throw coded("ERR_INVALID_ARG_VALUE", `The property 'options.mode' is invalid. Received ${mode}`);
  }

  async cancel(reason) {
    if (this.locked) throw invalidState("ReadableStream is locked");
    return flows.get(this).cancel(reason);
  }

  tee() { return branch(this, flowOf(this, ReadableStream).bytes); }
  values(options) { return iterate(this.getReader(), options?.preventCancel); }
  pipeThrough() { throw unsupported("ReadableStream.pipeThrough"); }
  async pipeTo() { throw unsupported("ReadableStream.pipeTo"); }
}
set(ReadableStream.prototype, Symbol.asyncIterator, ReadableStream.prototype.values);

class CountQueuingStrategy {
  constructor({highWaterMark}) { this.highWaterMark = Number(highWaterMark); }
  size() { return 1; }
}
class ByteLengthQueuingStrategy {
  constructor({highWaterMark}) { this.highWaterMark = Number(highWaterMark); }
  size(chunk) { return chunk.byteLength; }
}

for (const Class of [ReadableStream, ReadableStreamDefaultReader, ReadableStreamDefaultController, CountQueuingStrategy, ByteLengthQueuingStrategy]) {
  for (const name of Object.getOwnPropertyNames(Class.prototype)) if (name !== "constructor") Object.defineProperty(Class.prototype, name, {enumerable: true});
  Object.defineProperty(Class.prototype, Symbol.toStringTag, {value: Class.name, configurable: true});
  set(globalThis, Class.name, Class);
}

set(Blob.prototype, "stream", function () {
  return new ReadableStream({
    type: "bytes",
    pull: async controller => {
      const bytes = await this.bytes();
      if (bytes.length > 0) controller.enqueue(bytes);
      controller.close();
    },
  });
});

set(Readable, "toWeb", readable => {
  if (typeof readable?._readableState !== "object" && !(readable instanceof Readable)) throw coded("ERR_INVALID_ARG_TYPE", 'The "streamReadable" argument must be an stream.Readable');
  // A source that is over has no more events. Node.js gives a cancelled stream.
  if (readable.readable === false || readable.destroyed || readable.readableEnded) {
    const over = new ReadableStream();
    over.cancel();
    return over;
  }
  let ended = false;
  let push;
  return new ReadableStream({
    start(controller) {
      push = chunk => {
        controller.enqueue(Buffer.isBuffer(chunk) ? new Uint8Array(chunk) : chunk);
        if (controller.desiredSize <= 0) readable.pause();
      };
      readable.on("data", push);
      readable.on("end", () => {
        ended = true;
        controller.close();
      });
      readable.on("error", error => controller.error(error));
      readable.on("close", () => {
        if (!ended) controller.error(Object.assign(coded("ABORT_ERR", "The operation was aborted", Error), {name: "AbortError"}));
      });
    },
    pull() { readable.resume(); },
    cancel(reason) {
      readable.off("data", push); // The emulator's Readable gives data after destroy.
      readable.destroy(reason);
    },
  });
});

set(Readable, "fromWeb", (stream, options = {}) => {
  if (options === null || typeof options !== "object" || Array.isArray(options)) throw coded("ERR_INVALID_ARG_TYPE", 'The "options" argument must be of type object');
  const {highWaterMark, encoding, objectMode = false, signal} = options;
  if (encoding !== undefined && !Buffer.isEncoding(encoding)) throw coded("ERR_INVALID_ARG_VALUE", `The property 'options.encoding' is invalid. Received ${encoding}`);
  if (typeof objectMode !== "boolean") throw coded("ERR_INVALID_ARG_TYPE", 'The "options.objectMode" property must be of type boolean');
  const reader = stream.getReader();
  let reading = false;
  const readable = new Readable({
    highWaterMark, encoding, objectMode, signal,
    read() {
      if (reading) return;
      reading = true;
      step();
    },
  });
  // The emulator's Readable asks once and takes everything. The pauses let
  // other work run.
  const step = () => reader.read().then(({value, done}) => {
    if (readable.destroyed) return; // Or the emulator closes it twice.
    const chunk = ArrayBuffer.isView(value) && !objectMode ? Buffer.from(value.buffer, value.byteOffset, value.byteLength) : value;
    if (readable.push(done ? null : chunk)) setImmediate(step);
    else reading = false;
  }).catch(error => readable.destroy(error));
  readable.on("close", () => { reader.cancel(readable.errored).catch(nothing); });
  return readable;
});
