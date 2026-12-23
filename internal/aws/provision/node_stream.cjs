// Repairs the stream and events modules of the Lambda runtime of the AWS
// Emulator. Tenka loads this file before a function's own code
// (docs/aws-service-routing.md). The runtime's stream classes stay, so that its
// other modules, such as http and zlib, keep making them, but their methods
// come from here: the runtime reads a source once, reports the end of a sink
// before its last write, and loses the errors of both. No function on top of
// such classes could tell whether a pipeline is complete.
// In a runtime that behaves like Node.js, this file changes nothing.
"use strict";

const events = require("node:events");
const stream = require("node:stream");
const {Readable, Writable, Duplex, Transform, PassThrough} = stream;

const none = () => {};
const later = process.nextTick;
const {asyncIterator, iterator, hasInstance, asyncDispose = Symbol.for("nodejs.asyncDispose")} = Symbol;
const given = value => value !== undefined && value !== null;

const fault = (code, message, Kind = Error) => Object.assign(new Kind(message), {code});
const invalid = (name, kind) => fault("ERR_INVALID_ARG_TYPE", `The "${name}" argument must be ${kind}`, TypeError);
const unsupported = what => new Error(`The AWS Emulator's Lambda runtime does not support ${what}`);
const missing = name => fault("ERR_MISSING_ARGS", `The "${name}" argument must be specified`, TypeError);
const range = (name, kind, value) => fault("ERR_OUT_OF_RANGE", `The value of "${name}" is out of range. It must be ${kind}. Received ${value}`, RangeError);
const wrong = (kind, name) => fault("ERR_INVALID_RETURN_VALUE", `Expected ${kind} to be returned from the "${name}" function`, TypeError);
const absent = name => fault("ERR_METHOD_NOT_IMPLEMENTED", `The ${name} method is not implemented`);
const again = () => fault("ERR_MULTIPLE_CALLBACK", "Callback called multiple times");
const empty = () => fault("ERR_STREAM_NULL_VALUES", "May not write null values to stream", TypeError);
const gone = name => fault("ERR_STREAM_DESTROYED", `Cannot call ${name} after a stream was destroyed`);
const premature = () => fault("ERR_STREAM_PREMATURE_CLOSE", "Premature close");
const closed = () => fault("ERR_STREAM_UNABLE_TO_PIPE", "Cannot pipe to a closed or destroyed stream");
const aborted = signal => Object.assign(new Error("The operation was aborted", signal && {cause: signal.reason}), {name: "AbortError", code: "ABORT_ERR"});
const both = (inner, outer) => {
  if (!inner || !outer || inner === outer) return inner || outer;
  if (Array.isArray(outer.errors)) return outer.errors.push(inner), outer;
  return Object.assign(new AggregateError([outer, inner], outer.message), {code: outer.code});
};

const callable = (value, name) => {
  if (typeof value !== "function") throw invalid(name, "of type function");
};
const watched = (signal, name) => {
  if (signal !== undefined && (signal === null || typeof signal !== "object" || !("aborted" in signal))) throw invalid(name, "an instance of AbortSignal");
};
const record = (value, name) => {
  if (value === null || typeof value !== "object" || Array.isArray(value)) throw invalid(name, "of type object");
};
// Calls `listener` once when the signal aborts, also if it is aborted already.
const onAbort = (signal, listener) => {
  if (signal.aborted) Promise.resolve().then(listener);
  else signal.addEventListener("abort", listener, {once: true});
  return () => signal.removeEventListener("abort", listener);
};
const once = action => {
  let done = false;
  return function (...values) {
    if (done) return;
    done = true;
    action.apply(this, values);
  };
};

// ---- The state of a stream. Packages read these fields of Node.js too.

const sides = one => [one._readableState, one._writableState].filter(Boolean);
const marks = {bytes: 64 << 10, objects: 16};
const standard = objectMode => objectMode ? marks.objects : marks.bytes;

function side(options, prefix, duplex) {
  const objectMode = Boolean(options.objectMode || duplex && options[`${prefix}ObjectMode`]);
  const name = given(options.highWaterMark) || !duplex ? "highWaterMark" : `${prefix}HighWaterMark`;
  const mark = options[name] ?? standard(objectMode);
  if (!Number.isInteger(mark) || mark < 0) throw fault("ERR_INVALID_ARG_VALUE", `The property 'options.${name}' is invalid. Received ${mark}`, TypeError);
  return {
    objectMode, highWaterMark: mark, length: 0, ended: false, sync: true, constructed: true, waiting: [],
    destroyed: false, errored: null, errorEmitted: false, closed: false, closeEmitted: false,
    emitClose: options.emitClose !== false, autoDestroy: options.autoDestroy !== false,
    defaultEncoding: options.defaultEncoding ?? "utf8",
  };
}

// The constructors of the runtime keep their options in `_options`. A Duplex
// sets it twice, and the second time all its fields have their first values.
function start(one, options) {
  const readable = Readable.prototype.isPrototypeOf(one), duplex = Duplex.prototype.isPrototypeOf(one);
  if (readable) {
    one._readableState = {
      ...side(options, "readable", duplex), options, buffer: [], first: 0, pipes: [], flowing: null, paused: false,
      endEmitted: false, reading: false, needReadable: false, emittedReadable: false, readableListening: false,
      resumeScheduled: false, readingMore: false, dataEmitted: false, slow: new Set(), decoder: null, encoding: null,
    };
    if (options.encoding) reading.setEncoding.call(one, options.encoding);
    if (Transform.prototype.isPrototypeOf(one)) one._readableState.sync = false;
  }
  if (duplex || !readable) {
    one._writableState = {
      ...side(options, "writable", duplex), options, decodeStrings: options.decodeStrings !== false, buffered: [],
      corked: 0, writing: false, clearing: false, ending: false, finished: false, prefinished: false, finalCalled: false,
      needDrain: false, pendingcb: 0, onwrite: error => written(one, error), callback: null, writelen: 0, ticked: null, onfinish: [],
    };
  }
  if (duplex) {
    if (options.readable === false) Object.assign(one._readableState, {readable: false, ended: true, endEmitted: true});
    if (options.writable === false) Object.assign(one._writableState, {writable: false, ending: true, ended: true, finished: true});
    one.allowHalfOpen = options.allowHalfOpen !== false;
  }
  for (const name of ["writev", "destroy", "construct"]) if (typeof options[name] === "function") one[`_${name}`] = options[name];
  if (typeof one._construct === "function") construct(one);
  if (options.signal) {
    const [state] = sides(one);
    watched(options.signal, "signal");
    later(() => sides(one)[0] === state && addAbortSignal(options.signal, one));
  }
}

function construct(one) {
  const states = sides(one);
  for (const state of states) state.constructed = false;
  const done = once(error => {
    for (const state of states) state.constructed = true;
    const [{waiting, destroyed}] = states;
    for (const action of waiting.splice(0)) action(error);
    if (destroyed) return;
    if (error) return fail(one, error, true);
    if (one._readableState?.needReadable) readMore(one);
    if (one._writableState) {
      flush(one);
      finishMaybe(one);
    }
  });
  later(() => {
    if (sides(one)[0] !== states[0]) return; // The constructor of a Duplex went on.
    try {
      one._construct(error => later(done, error));
    } catch (error) {
      later(done, error);
    }
  });
}

// ---- Errors and the end of a stream

const errored = (one, error) => {
  if (error) for (const state of sides(one)) state.errored ??= error;
};

function destroy(error, callback) {
  const states = sides(this);
  if (states.some(state => state.destroyed)) {
    if (typeof callback === "function") callback();
    return this;
  }
  errored(this, error);
  for (const state of states) state.destroyed = true;
  const sink = this._writableState;
  if (sink?.buffered.length || sink?.onfinish.length) later(release, this);
  const close = cause => {
    const done = once(result => {
      errored(this, result);
      for (const state of states) state.closed = true;
      if (typeof callback === "function") callback(result);
      later(() => {
        if (result) raise(this, result);
        for (const state of states) state.closeEmitted = true;
        if (states.some(state => state.emitClose)) this.emit("close");
      });
    });
    try {
      this._destroy(cause || null, done);
    } catch (failure) {
      done(failure);
    }
  };
  if (states[0].constructed) close(error);
  else states[0].waiting.push(failure => close(both(failure, error)));
  return this;
}

// The runtime's emit loses an error that nobody listens for.
function raise(one, error) {
  const states = sides(one);
  if (states.some(state => state.errorEmitted)) return;
  for (const state of states) state.errorEmitted = true;
  if (one.listenerCount("error") === 0) throw error;
  one.emit("error", error);
}

function fail(one, error, sync) {
  const states = sides(one);
  if (states.some(state => state.destroyed)) return;
  if (states.some(state => state.autoDestroy)) return void one.destroy(error);
  errored(one, error);
  if (sync) later(raise, one, error);
  else raise(one, error);
}

// ---- Reading

// Keeps the bytes at the end of a chunk that belong to a character of the next.
function decoding(encoding) {
  if (!Buffer.isEncoding(encoding)) throw fault("ERR_UNKNOWN_ENCODING", `Unknown encoding: ${encoding}`, TypeError);
  const name = {"utf-8": "utf8", ucs2: "utf16le", "ucs-2": "utf16le", "utf-16le": "utf16le", binary: "latin1"}[`${encoding}`.toLowerCase()] ?? `${encoding}`.toLowerCase();
  const open = bytes => {
    if (name === "base64" || name === "base64url") return bytes.length % 3;
    if (name === "utf16le") {
      const odd = bytes.length % 2, last = bytes.length - odd - 1;
      return last > 0 && (bytes[last] & 0xfc) === 0xd8 ? odd + 2 : odd;
    }
    if (name !== "utf8") return 0;
    for (let back = 1; back <= Math.min(3, bytes.length); back++) {
      const byte = bytes[bytes.length - back];
      if ((byte & 0xc0) === 0x80) continue;
      const size = byte >= 0xf0 && byte < 0xf8 ? 4 : byte >= 0xe0 && byte < 0xf0 ? 3 : byte >= 0xc0 && byte < 0xe0 ? 2 : 1;
      return size > back ? back : 0;
    }
    return 0;
  };
  let kept = Buffer.alloc(0);
  return {
    name,
    write(chunk) {
      if (typeof chunk === "string") return chunk;
      const bytes = kept.length ? Buffer.concat([kept, chunk]) : chunk;
      const end = bytes.length - open(bytes);
      kept = Buffer.from(bytes.subarray(end));
      return bytes.subarray(0, end).toString(name);
    },
    end() {
      const rest = kept.toString(name);
      kept = Buffer.alloc(0);
      return rest;
    },
  };
}

const bytesOf = view => Buffer.isBuffer(view) ? view : Buffer.from(view.buffer, view.byteOffset, view.byteLength);
const size = (state, chunk) => state.objectMode ? 1 : chunk.length;

const queue = {
  add(state, chunk, front) {
    if (front) {
      state.buffer.splice(0, state.first, chunk);
      state.first = 0;
    } else state.buffer.push(chunk);
    state.length += size(state, chunk);
  },
  shift(state) {
    const chunk = state.buffer[state.first];
    state.buffer[state.first++] = undefined;
    if (state.first === state.buffer.length || state.first > 1024) {
      state.buffer.splice(0, state.first);
      state.first = 0;
    }
    return chunk;
  },
  // Takes `count` bytes or characters, or one object, as one chunk.
  take(state, count) {
    if (state.objectMode) return this.shift(state);
    const parts = [];
    for (let rest = count; rest > 0;) {
      const head = state.buffer[state.first];
      if (head.length <= rest) parts.push(this.shift(state));
      else {
        parts.push(head.slice(0, rest));
        state.buffer[state.first] = head.slice(rest);
      }
      rest -= parts.at(-1).length;
    }
    if (parts.length === 1) return parts[0];
    return state.decoder ? parts.join("") : Buffer.concat(parts);
  },
};

function push(one, chunk, encoding, front) {
  const state = one._readableState;
  if (chunk === null) {
    state.reading = false;
    ended(one);
    return false;
  }
  if (!state.objectMode) {
    if (typeof chunk === "string") {
      encoding ||= state.defaultEncoding;
      if (state.encoding !== encoding) {
        chunk = Buffer.from(chunk, encoding);
        if (front && state.encoding) chunk = chunk.toString(state.encoding);
        else encoding = "";
      }
    } else if (ArrayBuffer.isView(chunk)) {
      chunk = bytesOf(chunk);
      encoding = "";
    } else if (chunk !== undefined) {
      fail(one, invalid("chunk", "of type string or an instance of Buffer, TypedArray, or DataView"));
      return false;
    }
  }
  const more = () => !state.ended && (state.length < state.highWaterMark || state.length === 0);
  if (!state.objectMode && !(chunk?.length > 0)) {
    if (!front) {
      state.reading = false;
      readMore(one);
    }
    return more();
  }
  if (front) {
    if (state.endEmitted) fail(one, fault("ERR_STREAM_UNSHIFT_AFTER_END_EVENT", "stream.unshift() after end event"));
    else if (state.destroyed || state.errored) return false;
    else arrive(one, chunk, true);
    return more();
  }
  if (state.ended) {
    fail(one, fault("ERR_STREAM_PUSH_AFTER_EOF", "stream.push() after EOF"));
    return false;
  }
  if (state.destroyed || state.errored) return false;
  state.reading = false;
  if (state.decoder && !encoding) {
    chunk = state.decoder.write(chunk);
    if (!state.objectMode && chunk.length === 0) {
      readMore(one);
      return more();
    }
  }
  arrive(one, chunk);
  return more();
}

// Gives the chunk to a listener that waits for it, or keeps it.
function arrive(one, chunk, front) {
  const state = one._readableState;
  if (state.flowing && state.length === 0 && !state.sync && one.listenerCount("data") > 0) {
    state.slow.clear();
    state.dataEmitted = true;
    one.emit("data", chunk);
  } else {
    queue.add(state, chunk, front);
    if (state.needReadable) announce(one);
  }
  readMore(one);
}

function ended(one) {
  const state = one._readableState;
  if (state.ended) return;
  const rest = state.decoder?.end();
  if (rest) queue.add(state, rest);
  state.ended = true;
  if (state.sync) return announce(one);
  state.needReadable = false;
  state.emittedReadable = true;
  tellReadable(one);
}

function announce(one) {
  const state = one._readableState;
  state.needReadable = false;
  if (state.emittedReadable) return;
  state.emittedReadable = true;
  later(tellReadable, one);
}

function tellReadable(one) {
  const state = one._readableState;
  if (!state.destroyed && !state.errored && (state.length || state.ended)) {
    one.emit("readable");
    state.emittedReadable = false;
  }
  state.needReadable ||= !state.flowing && !state.ended && state.length <= state.highWaterMark;
  flow(one);
}

function readMore(one) {
  const state = one._readableState;
  if (state.readingMore || state.reading || !state.constructed) return;
  state.readingMore = true;
  later(() => {
    while (!state.reading && !state.ended && (state.length < state.highWaterMark || state.flowing && state.length === 0)) {
      const {length} = state;
      one.read(0);
      if (length === state.length) break; // The source has nothing now.
    }
    state.readingMore = false;
  });
}

function read(count) {
  const state = this._readableState;
  const asked = count === undefined ? NaN : Number.isInteger(count) ? count : parseInt(count, 10);
  const amount = () => {
    if (asked <= 0 || state.length === 0 && state.ended) return 0;
    if (state.objectMode) return 1;
    if (Number.isNaN(asked)) return state.flowing && state.length ? state.buffer[state.first].length : state.length;
    return asked <= state.length ? asked : state.ended ? state.length : 0;
  };
  if (asked > state.highWaterMark) {
    if (asked > 1 << 30) throw range("size", "<= 1GiB", asked);
    state.highWaterMark = 2 ** Math.ceil(Math.log2(asked));
  }
  if (asked !== 0) state.emittedReadable = false;
  if (asked === 0 && state.needReadable && (state.ended || (state.highWaterMark ? state.length >= state.highWaterMark : state.length > 0))) {
    if (state.length === 0 && state.ended) finishReading(this);
    else announce(this);
    return null;
  }
  let take = amount();
  if (take === 0 && state.ended) {
    if (state.length === 0) finishReading(this);
    return null;
  }
  const wanted = state.needReadable || state.length === 0 || state.length - take < state.highWaterMark;
  if (wanted && !state.ended && !state.reading && !state.destroyed && !state.errored && state.constructed) {
    state.reading = state.sync = true;
    if (state.length === 0) state.needReadable = true;
    try {
      this._read(state.highWaterMark);
    } catch (error) {
      fail(this, error);
    }
    state.sync = false;
    if (!state.reading) take = amount();
  }
  let chunk = null;
  if (take > 0 && state.length > 0) {
    chunk = queue.take(state, take);
    state.length -= size(state, chunk);
    state.slow.clear();
  } else {
    state.needReadable ||= state.length <= state.highWaterMark;
    take = 0;
  }
  if (state.length === 0) {
    if (!state.ended) state.needReadable = true;
    if (asked !== take && state.ended) finishReading(this);
  }
  if (chunk !== null && !state.errorEmitted && !state.closeEmitted) {
    state.dataEmitted = true;
    this.emit("data", chunk);
  }
  return chunk;
}

function finishReading(one) {
  const state = one._readableState;
  if (state.endEmitted) return;
  state.ended = true;
  later(() => {
    if (state.errored || state.closeEmitted || state.endEmitted || state.length > 0) return;
    state.endEmitted = true;
    one.emit("end");
    const sink = one._writableState;
    if (one.writable && one.allowHalfOpen === false) later(() => one.writable && !one.writableEnded && !one.destroyed && one.end());
    else if (state.autoDestroy && (!sink || sink.autoDestroy && (sink.finished || sink.writable === false))) one.destroy();
  });
}

function flow(one) {
  while (one._readableState.flowing && one.read() !== null);
}

function resume() {
  const state = this._readableState;
  if (!state.flowing) {
    state.flowing = !state.readableListening;
    if (!state.resumeScheduled) {
      state.resumeScheduled = true;
      later(() => {
        if (!state.reading) this.read(0);
        state.resumeScheduled = false;
        this.emit("resume");
        flow(this);
        if (state.flowing && !state.reading) this.read(0);
      });
    }
  }
  state.paused = false;
  return this;
}

function pause() {
  const state = this._readableState;
  if (state.flowing !== false) {
    state.flowing = false;
    this.emit("pause");
  }
  state.paused = true;
  return this;
}

const {on, removeListener, removeAllListeners} = events.prototype;

function listen(name, listener) {
  on.call(this, name, listener);
  const state = this._readableState;
  if (name === "data") {
    state.readableListening ||= this.listenerCount("readable") > 0;
    if (state.flowing !== false) this.resume();
  } else if (name === "readable" && !state.endEmitted && !state.readableListening) {
    state.readableListening = state.needReadable = true;
    state.flowing = state.emittedReadable = false;
    if (state.length) announce(this);
    else if (!state.reading) later(() => this.read(0));
  }
  return this;
}

function listenersChanged(one) {
  const state = one._readableState;
  state.readableListening = one.listenerCount("readable") > 0;
  if (state.resumeScheduled && !state.paused) state.flowing = true;
  else if (one.listenerCount("data") > 0) one.resume();
  else if (!state.readableListening) state.flowing = null;
}

function unlisten(name, listener) {
  removeListener.call(this, name, listener);
  if (name === "readable") later(listenersChanged, this);
  return this;
}

// The runtime's process.stdout and process.stderr can only write.
const isOutput = one => given(one) && (one === process.stdout || one === process.stderr);
const sinkOf = one => {
  if (!isOutput(one) || typeof one.on === "function") return one;
  return Object.assign(new Writable({write(chunk, encoding, done) { one.write(chunk); done(); }}), {output: one});
};

function pipe(target, options) {
  const source = this, state = this._readableState, sink = sinkOf(target);
  let cleaned = false, paused = false;
  const drained = () => {
    state.slow.delete(sink);
    if (state.slow.size === 0 && source.listenerCount("data") > 0) source.resume();
  };
  const wait = () => {
    if (cleaned) return;
    state.slow.add(sink);
    source.pause();
    if (!paused) sink.on("drain", drained);
    paused = true;
  };
  const data = chunk => {
    try {
      if (sink.write(chunk) === false) wait();
    } catch (error) {
      sink.destroy(error);
    }
  };
  const unpipe = () => source.unpipe(sink);
  const end = options?.end !== false && !isOutput(target) ? () => sink.end() : unpipe;
  const failed = error => {
    unpipe();
    sink.removeListener("error", failed);
    if (sink.listenerCount("error") > 0) return;
    if (sides(sink).every(one => one.errorEmitted)) throw error;
    fail(sink, error);
  };
  const cleanup = (from, detail) => {
    if (from !== source || detail?.hasUnpiped !== false) return;
    detail.hasUnpiped = true;
    for (const [name, listener] of Object.entries(listeners)) sink.removeListener(name, listener);
    if (paused) sink.removeListener("drain", drained);
    source.removeListener("end", end);
    source.removeListener("data", data);
    cleaned = true;
    if (state.slow.size > 0 && paused && (!sink._writableState || sink._writableState.needDrain)) drained();
  };
  const listeners = {close: unpipe, finish: unpipe, unpipe: cleanup, error: failed};
  state.pipes.push(sink);
  if (state.endEmitted) later(end);
  else source.once("end", end);
  source.on("data", data);
  for (const name of ["unpipe", "close", "finish"]) sink.on(name, listeners[name]);
  sink.prependListener("error", failed);
  sink.emit("pipe", source);
  if (sink.writableNeedDrain === true) wait();
  else if (!state.flowing) source.resume();
  return target;
}

function unpipe(sink) {
  const state = this._readableState;
  const at = state.pipes.findIndex(one => !sink || one === sink || one.output === sink);
  if (at < 0) return this;
  const sinks = state.pipes.splice(at, sink ? 1 : Infinity);
  if (state.pipes.length === 0) this.pause();
  for (const one of sinks) one.emit("unpipe", this, {hasUnpiped: false});
  return this;
}

const reading = {
  _read() {}, // The runtime's own streams have no other.
  _destroy(error, callback) { callback(error); },
  destroy, read, resume, pause, pipe, unpipe, on: listen, addListener: listen, removeListener: unlisten, off: unlisten,
  push(chunk, encoding) { return push(this, chunk, encoding, false); },
  unshift(chunk, encoding) { return push(this, chunk, encoding, true); },
  isPaused() { return this._readableState.paused || this._readableState.flowing === false; },
  removeAllListeners(name) {
    removeAllListeners.call(this, name);
    if (name === undefined || name === "readable") later(listenersChanged, this);
    return this;
  },
  setEncoding(encoding) {
    const state = this._readableState;
    state.decoder = decoding(encoding);
    state.encoding = state.decoder.name;
    const text = state.buffer.slice(state.first).map(chunk => state.decoder.write(chunk)).join("");
    Object.assign(state, {buffer: text ? [text] : [], first: 0, length: text.length});
    return this;
  },
  wrap(old) {
    let paused = false;
    old.on("data", chunk => {
      if (this.push(chunk) || !old.pause) return;
      paused = true;
      old.pause();
    });
    old.on("end", () => this.push(null));
    old.on("error", error => fail(this, error));
    for (const name of ["close", "destroy"]) old.on(name, () => this.destroy());
    this._read = () => {
      if (paused && old.resume) {
        paused = false;
        old.resume();
      }
    };
    for (const name of Object.keys(old)) if (this[name] === undefined && typeof old[name] === "function") this[name] = old[name].bind(old);
    return this;
  },
};

// ---- Writing

// The stream of a response loses bytes that come with the encoding "buffer".
const send = (one, chunk, encoding) => {
  const response = encoding === "buffer" && Object.hasOwn(one, "setContentType");
  one._write(chunk, response ? undefined : encoding, one._writableState.onwrite);
};

function write(one, chunk, encoding, callback) {
  const state = one._writableState;
  if (typeof encoding === "function") [encoding, callback] = [null, encoding];
  if (typeof callback !== "function") callback = none;
  if (chunk === null) throw empty();
  if (!state.objectMode) {
    if (encoding && encoding !== "buffer" && !Buffer.isEncoding(encoding)) throw fault("ERR_UNKNOWN_ENCODING", `Unknown encoding: ${encoding}`, TypeError);
    encoding ||= state.defaultEncoding;
    if (ArrayBuffer.isView(chunk)) [chunk, encoding] = [bytesOf(chunk), "buffer"];
    else if (typeof chunk !== "string") throw invalid("chunk", "of type string or an instance of Buffer, TypedArray, or DataView");
    else if (state.decodeStrings) [chunk, encoding] = [Buffer.from(chunk, encoding), "buffer"];
  }
  const error = state.ending ? fault("ERR_STREAM_WRITE_AFTER_END", "write after end") : state.destroyed ? gone("write") : undefined;
  if (error) {
    later(callback, error);
    fail(one, error, true);
    return error;
  }
  state.pendingcb++;
  state.length += size(state, chunk);
  if (state.writing || state.corked || state.errored || !state.constructed) state.buffered.push({chunk, encoding, callback});
  else {
    Object.assign(state, {writelen: size(state, chunk), callback, writing: true, sync: true});
    send(one, chunk, encoding);
    state.sync = false;
  }
  const room = state.length < state.highWaterMark || state.length === 0;
  if (!room) state.needDrain = true;
  return room && !state.errored && !state.destroyed;
}

function written(one, error) {
  const state = one._writableState, {callback, sync} = state;
  if (!callback) return fail(one, again());
  state.writing = false;
  state.callback = null;
  state.length -= state.writelen;
  if (error) {
    errored(one, error);
    const report = () => {
      state.pendingcb--;
      callback(error);
      release(one);
      fail(one, error);
    };
    return sync ? later(report) : report();
  }
  flush(one);
  if (!sync) return settle(one, [callback]);
  if (callback === none && (state.ticked || !state.needDrain || state.length > 0)) {
    state.pendingcb--;
    return finishMaybe(one, true);
  }
  if (state.ticked?.[0] === callback) return void state.ticked.push(callback);
  const callbacks = state.ticked = [callback];
  later(() => {
    state.ticked = null;
    settle(one, callbacks);
  });
}

// Tells the writers that the sink took their chunks.
function settle(one, callbacks) {
  const state = one._writableState;
  if (!state.ending && !state.destroyed && state.length === 0 && state.needDrain) {
    state.needDrain = false;
    one.emit("drain");
  }
  for (const callback of callbacks) {
    state.pendingcb--;
    callback(null);
  }
  if (state.destroyed) release(one);
  finishMaybe(one, true);
}

// Tells the writers whose chunks the sink will never take.
function release(one) {
  const state = one._writableState;
  if (state.writing) return;
  for (const {chunk, callback} of state.buffered.splice(0)) {
    state.length -= size(state, chunk);
    callback(state.errored ?? gone("write"));
  }
  for (const callback of state.onfinish.splice(0)) callback(state.errored ?? gone("end"));
}

function flush(one) {
  const state = one._writableState;
  if (state.corked || state.clearing || state.destroyed || !state.constructed || state.buffered.length === 0) return;
  state.clearing = true;
  const next = (length, callback, action) => {
    Object.assign(state, {writelen: length, callback, writing: true, sync: true});
    if (state.destroyed) state.onwrite(gone("write"));
    else action();
    state.sync = false;
  };
  if (state.buffered.length > 1 && one._writev) {
    const chunks = state.buffered.splice(0);
    state.pendingcb -= chunks.length - 1;
    const all = error => { for (const {callback} of chunks) callback(error); };
    chunks.allBuffers = chunks.every(({encoding}) => encoding === "buffer");
    next(state.length, all, () => one._writev(chunks, state.onwrite));
  } else {
    let at = 0;
    while (at < state.buffered.length && !state.writing) {
      const {chunk, encoding, callback} = state.buffered[at++];
      next(size(state, chunk), callback, () => send(one, chunk, encoding));
    }
    state.buffered.splice(0, at);
  }
  state.clearing = false;
}

const complete = state => state.ending && !state.destroyed && state.constructed && state.length === 0 && !state.errored
  && state.buffered.length === 0 && !state.finished && !state.writing && !state.errorEmitted && !state.closeEmitted;

function finishMaybe(one, sync) {
  const state = one._writableState;
  if (!complete(state)) return;
  prefinish(one);
  if (state.pendingcb > 0) return;
  if (sync) {
    state.pendingcb++;
    later(() => complete(state) ? finish(one) : state.pendingcb--);
  } else if (complete(state)) {
    state.pendingcb++;
    finish(one);
  }
}

function prefinish(one) {
  const state = one._writableState;
  if (state.prefinished || state.finalCalled) return;
  const ready = () => {
    state.prefinished = true;
    // An own final of a Transform does not replace its flush.
    if (Transform.prototype.isPrototypeOf(one) && one._final !== transforming._final) transforming._final.call(one);
    one.emit("prefinish");
  };
  if (typeof one._final !== "function") return ready();
  state.finalCalled = true;
  state.pendingcb++;
  let called = false;
  const done = error => {
    if (called) return fail(one, error ?? again());
    called = true;
    state.pendingcb--;
    if (error) {
      for (const callback of state.onfinish.splice(0)) callback(error);
      fail(one, error, state.sync);
    } else if (complete(state)) {
      ready();
      state.pendingcb++;
      later(finish, one);
    }
  };
  state.sync = true;
  try {
    one._final(done);
  } catch (error) {
    done(error);
  }
  state.sync = false;
}

function finish(one) {
  const state = one._writableState, source = one._readableState;
  state.pendingcb--;
  state.finished = true;
  for (const callback of state.onfinish.splice(0)) callback(null);
  one.emit("finish");
  if (state.autoDestroy && (!source || source.autoDestroy && (source.endEmitted || source.readable === false))) one.destroy();
}

const writing = {
  _destroy: reading._destroy,
  destroy,
  _write(chunk, encoding, callback) {
    if (!this._writev) throw absent("_write()");
    this._writev([{chunk, encoding}], callback);
  },
  write(chunk, encoding, callback) { return write(this, chunk, encoding, callback) === true; },
  end(chunk, encoding, callback) {
    const state = this._writableState;
    if (typeof chunk === "function") [chunk, encoding, callback] = [undefined, undefined, chunk];
    else if (typeof encoding === "function") [encoding, callback] = [null, encoding];
    let error = given(chunk) ? write(this, chunk, encoding) : undefined;
    if (!(error instanceof Error)) error = undefined;
    if (state.corked) {
      state.corked = 1;
      this.uncork();
    }
    if (!error) {
      if (!state.errored && !state.ending) {
        state.ending = true;
        finishMaybe(this, true);
        state.ended = true;
      } else if (state.finished) error = fault("ERR_STREAM_ALREADY_FINISHED", "Cannot call end after a stream was finished");
      else if (state.destroyed) error = gone("end");
    }
    if (typeof callback === "function") {
      if (error || state.errored) later(callback, error ?? state.errored);
      else if (state.finished) later(callback, null);
      else state.onfinish.push(callback);
    }
    return this;
  },
  cork() { this._writableState.corked++; },
  uncork() {
    const state = this._writableState;
    if (state.corked && --state.corked === 0 && !state.writing) flush(this);
  },
  setDefaultEncoding(encoding) {
    if (!Buffer.isEncoding(encoding)) throw fault("ERR_UNKNOWN_ENCODING", `Unknown encoding: ${encoding}`, TypeError);
    this._writableState.defaultEncoding = `${encoding}`.toLowerCase();
    return this;
  },
};

const held = Symbol("held"); // The callback of a write that waits for the reader.
const transforming = {
  _write(chunk, encoding, callback) {
    const source = this._readableState, {length} = source;
    this._transform(chunk, encoding, (error, value) => {
      if (error) return callback(error);
      if (given(value)) this.push(value);
      if (this._writableState.ended || length === source.length || source.length < source.highWaterMark) callback();
      else this[held] = callback;
    });
  },
  _read() {
    const callback = this[held];
    this[held] = undefined;
    callback?.();
  },
  _final(callback) {
    const done = (error, value) => {
      if (error) return callback ? callback(error) : void this.destroy(error);
      if (given(value)) this.push(value);
      this.push(null);
      callback?.();
    };
    if (typeof this._flush === "function" && !this.destroyed) this._flush(done);
    else done();
  },
};

// The constructors of the runtime set some of these to their first values.
const readingFields = {
  readable: [one => one.readable !== false && !one.destroyed && !one.errorEmitted && !one.endEmitted, (one, value) => { one.readable = Boolean(value); }],
  readableEnded: [one => one.endEmitted],
  readableAborted: [one => one.readable !== false && (one.destroyed || Boolean(one.errored)) && !one.endEmitted],
  readableDidRead: [one => one.dataEmitted],
  readableFlowing: [one => one.flowing, (one, value) => { one.flowing = value; }],
  readableLength: [one => one.length],
  readableBuffer: [one => one.buffer.slice(one.first)],
  readableHighWaterMark: [one => one.highWaterMark],
  readableObjectMode: [one => one.objectMode],
  readableEncoding: [one => one.encoding],
};
const writingFields = {
  writable: [one => one.writable !== false && !one.destroyed && !one.ending && !one.ended && !one.errored, (one, value) => { one.writable = Boolean(value); }],
  writableEnded: [one => one.ending],
  writableFinished: [one => one.finished],
  writableLength: [one => one.length],
  writableBuffer: [one => one.buffered],
  writableHighWaterMark: [one => one.highWaterMark],
  writableObjectMode: [one => one.objectMode],
  writableCorked: [one => one.corked],
  writableNeedDrain: [one => !one.destroyed && !one.ending && one.needDrain],
};
// A Duplex of Node.js lacks this one.
const writableAborted = [one => one.writable !== false && (one.destroyed || Boolean(one.errored)) && !one.finished];
const sharedFields = {
  destroyed: [states => states.some(state => state.destroyed), (states, value) => { for (const state of states) state.destroyed = Boolean(value); }],
  closed: [states => states.some(state => state.closed)],
  errored: [states => states.find(state => state.errored)?.errored ?? null],
};

const define = (owner, methods) => {
  for (const name of Reflect.ownKeys(methods)) Object.defineProperty(owner, name, {value: methods[name], writable: true, configurable: true});
};
const expose = (prototype, fields, stateOf) => {
  for (const [name, [get, set]] of Object.entries(fields)) {
    Object.defineProperty(prototype, name, {
      configurable: true,
      get() { return stateOf(this) && get(stateOf(this)); },
      set(value) { if (stateOf(this)) set?.(stateOf(this), value); },
    });
  }
};

// ---- What a value is

const isNode = one => Boolean(one && (one._readableState || one._writableState || typeof one.on === "function" && (typeof one.write === "function" || typeof one.pipe === "function")));
const isSource = one => Boolean(one && typeof one.pipe === "function" && typeof one.on === "function" && (!one._writableState || one._readableState && one._readableState.readable !== false));
const isSink = one => Boolean(one && typeof one.write === "function" && typeof one.on === "function" && (!one._readableState || one._writableState && one._writableState.writable !== false));
const isWeb = one => ["getReader", "getWriter"].some(name => typeof one?.[name] === "function" || typeof one?.readable?.[name] === "function");
const isRequest = one => Boolean(one?.setHeader && typeof one.abort === "function");
const iterates = value => given(value) && (typeof value[asyncIterator] === "function" || typeof value[iterator] === "function");
const isDestroyed = one => isNode(one) ? Boolean(one.destroyed) : null;
// Whether all data was read or written, also if the event for it is yet to come.
const readEnd = one => {
  const state = one._readableState;
  return isSource(one) && !state?.errored && Boolean(state?.ended && state.length === 0);
};
const writeEnd = one => {
  const state = one._writableState;
  return isSink(one) && (one.writableFinished === true || !state?.errored && Boolean(state?.ended && state.length === 0));
};
const ofWeb = (one, name) => one?.[Symbol.for(`nodejs.stream.${name}`)]; // A web stream answers itself.
const isReadable = one => ofWeb(one, "readable") ?? (typeof one?.readable !== "boolean" ? null : isSource(one) && one.readable && !one.destroyed && !one.readableEnded);
const isWritable = one => typeof one?.writable !== "boolean" ? null : isSink(one) && one.writable && !one.destroyed && !one.writableEnded;
const isErrored = one => Boolean(ofWeb(one, "errored") ?? (one?._readableState ?? one?._writableState)?.errorEmitted);
const isDisturbed = one => Boolean(ofWeb(one, "disturbed") ?? (one && (one.readableDidRead || one.readableAborted)));

function discard(one, error) {
  if (!one || one.destroyed) return;
  if (!error && (isReadable(one) || isWritable(one))) error = aborted();
  if (isRequest(one)) one.abort();
  else if (isRequest(one.req)) one.req.abort();
  else if (typeof one.destroy === "function") one.destroy(error);
}

// ---- finished

function finished(one, options, callback) {
  if (callback === undefined && typeof options === "function") [options, callback] = [{}, options];
  options ??= {};
  record(options, "options");
  callable(callback, "callback");
  watched(options.signal, "options.signal");
  if (isWeb(one)) throw unsupported("web streams in stream.finished");
  if (!isNode(one)) throw invalid("stream", "an instance of Stream");
  const readable = options.readable ?? isSource(one), writable = options.writable ?? isSink(one);
  const state = one._writableState ?? one._readableState;
  let closes = Boolean(state?.autoDestroy && state.emitClose && !state.closed) && isSource(one) === readable && isSink(one) === writable;
  let readDone = readEnd(one), writeDone = writeEnd(one), forget = none;
  const done = once(error => {
    forget();
    if (error) callback.call(one, error);
    else callback.call(one);
  });
  let settled = done;
  const end = () => {
    readDone = true;
    if (one.destroyed) closes = false;
    if (!(closes && (!one.writable || writable)) && (!writable || writeDone)) settled();
  };
  const finish = () => {
    writeDone = true;
    if (one.destroyed) closes = false;
    if (!(closes && (!one.readable || readable)) && (!readable || readDone)) settled();
  };
  const close = () => {
    const early = readable && !readDone && isSource(one) && !readEnd(one) || writable && !writeDone && !writeEnd(one);
    settled(one.errored || (early ? premature() : undefined));
  };
  const over = () => settled(one.errored);
  const listeners = {end, finish, close, aborted: close, complete: finish};
  if (options.error !== false) listeners.error = error => settled(error);
  if (closes) delete listeners.aborted;
  const asked = () => one.req.on("finish", finish);
  if (isRequest(one)) Object.assign(listeners, {abort: close, request: asked});
  else if (writable && !one._writableState) {
    // Such a sink is no stream of this module, and need not tell its finish.
    for (const name of ["end", "close"]) {
      const listener = listeners[name];
      listeners[name] = () => {
        if (!one.writable) finish();
        listener();
      };
    }
  }
  for (const [name, listener] of Object.entries(listeners)) one.on(name, listener);
  if (isRequest(one) && one.req) asked();
  if (one.closed) later(close);
  else if (sides(one).some(({errorEmitted}) => errorEmitted)) closes || later(over);
  else if (!readable && (!closes || isReadable(one)) && (writeDone || isWritable(one) === false) && !(one._writableState?.pendingcb > 0)) later(over);
  else if (!writable && (!closes || isWritable(one)) && (readDone || isReadable(one) === false)) later(over);
  const cleanup = () => {
    settled = none;
    forget();
    for (const [name, listener] of Object.entries(listeners)) one.removeListener(name, listener);
    if (isRequest(one)) one.req?.removeListener("finish", finish);
  };
  if (options.signal && !one.closed) {
    forget = onAbort(options.signal, () => {
      cleanup();
      done(aborted(options.signal));
    });
  }
  return cleanup;
}

const finishedPromise = (one, options) => {
  if (options?.cleanup && options.cleanup !== true) throw invalid("cleanup", "of type boolean");
  return new Promise((resolve, reject) => {
    const cleanup = finished(one, options, error => {
      if (options?.cleanup) cleanup();
      if (error) reject(error);
      else resolve();
    });
  });
};

// Stops a stream at the end of a block that has it with `await using`. `over`
// names the field that tells whether the stream did all of its work.
const disposing = (over, expected) => async function () {
  const error = this.destroyed || this[over] ? undefined : aborted();
  if (!this.destroyed) this.destroy(error);
  await new Promise((resolve, reject) => finished(this, {}, failure => failure && !expected(failure, error) ? reject(failure) : resolve()));
};

// ---- pipeline

// Writes what `source` gives and calls `done` when the sink has taken it.
async function pump(source, sink, end, done) {
  let error, wake = none;
  const tell = failure => {
    error = failure ?? error;
    wake();
  };
  const wait = () => new Promise((resolve, reject) => {
    wake = () => error ? reject(error) : resolve();
    if (error) wake();
  });
  const drain = () => tell();
  sink.on("drain", drain);
  const cleanup = finished(sink, {readable: false}, tell);
  try {
    if (sink.writableNeedDrain) await wait();
    for await (const chunk of source) if (!sink.write(chunk)) await wait();
    if (end) {
      sink.end();
      await wait();
    }
    done();
  } catch (failure) {
    done(error === failure ? failure : both(error, failure));
  } finally {
    cleanup();
    sink.removeListener("drain", drain);
  }
}

function connect(source, sink, end, done, failed) {
  let ending = false;
  sink.on("close", () => ending || failed(premature()));
  source.pipe(sink, {end: false});
  if (end) {
    const finish = () => {
      ending = true;
      sink.end();
    };
    if (source.readableEnded) later(finish);
    else source.once("end", finish);
  } else done();
  finished(source, {readable: true, writable: false}, error => {
    const state = source._readableState;
    // The source closed after its last chunk, which the sink has yet to take.
    if (error?.code === "ERR_STREAM_PREMATURE_CLOSE" && state?.ended && !state.errored && !state.errorEmitted) source.once("end", done).once("error", done);
    else done(error);
  });
  return finished(sink, {readable: false, writable: true}, done);
}

function run(stages, callback, options = {}) {
  if (stages.length === 1 && Array.isArray(stages[0])) stages = stages[0];
  if (stages.length < 2) throw missing("streams");
  const outer = options.signal;
  watched(outer, "options.signal");
  for (const [at, stage] of stages.entries()) if (isWeb(stage) && !(at === 0 && iterates(stage))) throw unsupported("web streams in stream.pipeline");
  const controller = new AbortController(), {signal} = controller;
  const destroys = [], cleanups = [];
  let error, value, open = 0, forget = none;
  const conclude = (failure, final) => {
    if (failure && (!error || error.code === "ERR_STREAM_PREMATURE_CLOSE" || error.name === "AbortError")) error = failure;
    if (!error && !final) return;
    for (const action of destroys.splice(0)) action(error);
    forget();
    controller.abort();
    if (!final) return;
    if (!error) for (const cleanup of cleanups) cleanup();
    later(callback, error, value);
  };
  const done = failure => conclude(failure, --open === 0);
  const failed = failure => conclude(failure, false);
  const abort = () => failed(aborted(outer));
  if (outer) forget = onAbort(outer, abort);

  // Destroys the stage if the pipeline fails before the stage has ended.
  const guard = (stage, source, sink, final) => {
    let over = false;
    stage.on("close", () => { over = true; });
    const cleanup = finished(stage, {readable: source, writable: sink}, failure => { over = !failure; });
    destroys.push(failure => {
      if (over) return;
      over = true;
      discard(stage, failure ?? gone("pipe"));
    });
    if (final) cleanups.push(cleanup);
  };
  let flowing;
  for (const [at, stage] of stages.entries()) {
    const more = at < stages.length - 1, end = more || options.end !== false && !isOutput(stage);
    const node = isNode(stage) || isOutput(stage) ? sinkOf(stage) : undefined;
    if (node) {
      const next = stages[at + 1];
      if (next?.closed || next?.destroyed) throw closed();
      const reads = !more && isReadable(node);
      if (end) guard(node, more, at > 0, reads);
      const listener = failure => {
        if (failure && failure.name !== "AbortError" && failure.code !== "ERR_STREAM_PREMATURE_CLOSE") failed(failure);
      };
      node.on("error", listener);
      if (reads) cleanups.push(() => node.removeListener("error", listener));
    }
    if (at === 0) {
      flowing = typeof stage === "function" ? stage({signal}) : iterates(stage) || isSource(stage) ? stage : Duplex.from(stage);
      if (!iterates(flowing) && !isSource(flowing)) throw wrong("Iterable, AsyncIterable or Stream", "source");
    } else if (typeof stage === "function") {
      flowing = stage(iterates(flowing) ? flowing : Readable.wrap(flowing), {signal});
      if (more) {
        if (typeof flowing?.[asyncIterator] !== "function") throw wrong("AsyncIterable", `transform[${at - 1}]`);
        continue;
      }
      // The caller gets a stream with the result.
      const result = new PassThrough({objectMode: true}), then = flowing?.then;
      open++;
      if (typeof then === "function") {
        then.call(flowing, outcome => {
          value = outcome;
          if (given(outcome)) result.write(outcome);
          if (end) result.end();
          later(done);
        }, failure => {
          result.destroy(failure);
          later(done, failure);
        });
      } else if (typeof flowing?.[asyncIterator] === "function") pump(flowing, result, end, done);
      else throw wrong("AsyncIterable or Promise", "destination");
      flowing = result;
      guard(result, false, true, true);
    } else {
      const sink = node ?? Duplex.from(stage);
      if (isSource(flowing)) {
        open += 2;
        const cleanup = connect(flowing, sink, end, done, failed);
        if (!more && isReadable(sink)) cleanups.push(cleanup);
      } else {
        open++;
        pump(flowing, sink, end, done);
      }
      flowing = node ? stage : sink;
    }
  }
  return flowing;
}

const pipeline = (...stages) => {
  const callback = stages.pop();
  callable(callback, "streams[stream.length - 1]");
  return run(stages, once(callback));
};

const pipelinePromise = (...stages) => new Promise((resolve, reject) => {
  const final = stages.at(-1);
  const options = final && typeof final === "object" && !isNode(final) && !isOutput(final) && !iterates(final) && !isWeb(final) ? stages.pop() : {};
  run(stages, (error, value) => error ? reject(error) : resolve(value), options);
});

// ---- Sources from other values

function from(source, options, Class = Readable) {
  if (typeof source === "string" || Buffer.isBuffer(source)) {
    return new Class({objectMode: true, ...options, read() {
      this.push(source);
      this.push(null);
    }});
  }
  if (!iterates(source)) throw invalid("iterable", "an instance of Iterable");
  const steps = source[asyncIterator] ? source[asyncIterator]() : source[iterator]();
  const readable = new Class({objectMode: true, highWaterMark: 1, ...options});
  const first = readable._destroy;
  let busy = false;
  readable._read = async () => {
    if (busy) return;
    busy = true;
    try {
      for (;;) {
        // An iterator that gives its values at once fills the stream at once.
        const step = steps.next();
        const {value, done} = source[asyncIterator] ? await step : step;
        if (done) return void readable.push(null);
        const chunk = typeof value?.then === "function" ? await value : value;
        if (chunk === null) throw empty();
        if (readable.push(chunk)) continue;
        busy = false;
        return;
      }
    } catch (error) {
      readable.destroy(error);
    }
  };
  const close = async error => {
    if (given(error) && typeof steps.throw === "function") {
      const {value, done} = await steps.throw(error);
      await value;
      if (done) return;
    }
    if (typeof steps.return === "function") await (await steps.return()).value;
  };
  readable._destroy = (error, callback) => first.call(readable, error, failure => {
    error = failure || error;
    close(error).then(() => later(callback, error), other => later(callback, both(error, other)));
  });
  return readable;
}

async function* chunks(one, options) {
  let wake = none, error;
  const readable = () => wake();
  one.on("readable", readable);
  const cleanup = finished(one, {writable: false}, failure => {
    error = failure ? both(error, failure) : null;
    wake();
  });
  try {
    for (;;) {
      const chunk = one.destroyed ? null : one.read();
      if (chunk !== null) yield chunk;
      else if (error) throw error;
      else if (error === null) return;
      else {
        await new Promise(resolve => { wake = resolve; });
        wake = none;
      }
    }
  } catch (failure) {
    error = both(error, failure);
    throw error;
  } finally {
    // A duplex that gave all its data can still be written to.
    const open = error === null && one.allowHalfOpen === true && one.writable === true && !one.writableEnded;
    if ((error || options?.destroyOnReturn !== false) && (error === undefined || one._readableState?.autoDestroy) && !open) discard(one, null);
    else {
      one.removeListener("readable", readable);
      cleanup();
    }
  }
}

// ---- Helpers of a readable stream

const nothing = Symbol("nothing");
const settings = options => {
  if (given(options)) record(options, "options");
  watched(options?.signal ?? undefined, "options.signal");
  return options?.signal;
};
const count = (value, name) => {
  const number = Number(value);
  if (Number.isNaN(number)) return 0;
  if (number < 0) throw range(name, ">= 0", number);
  return Math.trunc(number);
};
const guarded = async function* (source, signal) {
  if (signal?.aborted) throw aborted(signal);
  for await (const value of source) {
    if (signal?.aborted) throw aborted(signal);
    yield value;
  }
};

// Calls `action` for up to `concurrency` values at a time and keeps their order.
function mapped(source, action, options) {
  callable(action, "fn");
  settings(options);
  const concurrency = Math.floor(options?.concurrency ?? 1);
  const ahead = Math.floor(options?.highWaterMark ?? concurrency - 1) + concurrency;
  if (!(concurrency >= 1)) throw range("options.concurrency", ">= 1", options.concurrency);
  if (!(ahead >= concurrency)) throw range("options.highWaterMark", ">= 0", options.highWaterMark);
  const signal = options?.signal ?? new AbortController().signal;
  return (async function* () {
    const results = [];
    let active = 0, over = false, arrived = none, room = none;
    const settled = failed => {
      active--;
      if (failed) over = true;
      room();
    };
    const add = result => {
      active++;
      result.then(() => settled(false), () => settled(true));
      results.push(result);
      arrived();
    };
    const start = async () => {
      try {
        for await (const value of source) {
          if (over) return;
          if (signal.aborted) throw aborted(signal);
          let result;
          try {
            result = Promise.resolve(action(value, {signal}));
          } catch (error) {
            result = Promise.reject(error);
          }
          add(result);
          while (!over && (results.length >= ahead || active >= concurrency)) await new Promise(resolve => { room = resolve; });
        }
        results.push(nothing);
      } catch (error) {
        add(Promise.reject(error));
      } finally {
        over = true;
        arrived();
      }
    };
    start();
    try {
      for (;;) {
        while (results.length > 0) {
          if (results[0] === nothing) return;
          const value = await results[0];
          if (signal.aborted) throw aborted(signal);
          if (value !== nothing) yield value;
          results.shift();
          room();
        }
        await new Promise(resolve => { arrived = resolve; });
      }
    } finally {
      over = true;
      room();
    }
  })();
}

const filtered = (source, action, options) => {
  callable(action, "fn");
  return mapped(source, async (value, context) => await action(value, context) ? value : nothing, options);
};

const giving = {
  map(action, options) { return mapped(this, action, options); },
  filter(action, options) { return filtered(this, action, options); },
  flatMap(action, options) {
    const values = mapped(this, action, options);
    return (async function* () { for await (const value of values) yield* value; })();
  },
  drop(number, options) {
    const signal = settings(options);
    let rest = count(number, "number");
    const source = this;
    return (async function* () { for await (const value of guarded(source, signal)) if (rest-- <= 0) yield value; })();
  },
  take(number, options) {
    const signal = settings(options);
    let rest = count(number, "number");
    const source = this;
    return (async function* () {
      for await (const value of guarded(source, signal)) {
        if (rest-- > 0) yield value;
        if (rest <= 0) return;
      }
    })();
  },
};
const answering = {
  async toArray(options) {
    const result = [];
    for await (const value of guarded(this, settings(options))) result.push(value);
    return result;
  },
  async forEach(action, options) {
    callable(action, "fn");
    for await (const value of mapped(this, async (one, context) => { await action(one, context); return nothing; }, options)) void value;
  },
  async some(action, options) {
    for await (const value of filtered(this, action, options)) return void value, true;
    return false;
  },
  async every(action, options) {
    callable(action, "fn");
    for await (const value of filtered(this, async (...input) => !await action(...input), options)) return void value, false;
    return true;
  },
  async find(action, options) {
    for await (const value of filtered(this, action, options)) return value;
  },
  async reduce(...input) {
    const [action, first, options] = input;
    callable(action, "reducer");
    const outer = settings(options);
    let result = first, started = input.length > 1;
    if (outer?.aborted) {
      const error = aborted(outer);
      this.once("error", none);
      await finishedPromise(this.destroy(error)).catch(none);
      throw error;
    }
    const controller = new AbortController(), {signal} = controller;
    const forget = outer ? onAbort(outer, () => controller.abort()) : none;
    try {
      for await (const value of this) {
        if (outer?.aborted) throw aborted();
        result = started ? await action(result, value, {signal}) : value;
        started = true;
      }
    } finally {
      controller.abort();
      forget();
    }
    if (!started) throw fault("ERR_MISSING_ARGS", "Reduce of an empty stream requires an initial value", TypeError);
    return result;
  },
};

// ---- Streams from other streams and functions

// A stream that writes to `head` and reads from `tail`. `watch` gets the
// function to call when one of them is over. `arrive` calls back when all that
// was written has arrived. `parts` are destroyed with the stream.
function joined(head, tail, {watch, arrive, parts, flows}) {
  const writable = Boolean(isWritable(head)), readable = Boolean(isReadable(tail));
  const one = new Duplex({readable, writable, readableObjectMode: Boolean(tail?.readableObjectMode), writableObjectMode: Boolean(head?.writableObjectMode)});
  const waiting = {};
  const tell = name => {
    const callback = waiting[name];
    waiting[name] = undefined;
    callback?.();
  };
  let close, over = false;
  if (writable) {
    one._write = (chunk, encoding, callback) => {
      if (head.write(chunk, encoding)) callback();
      else waiting.drain = callback;
    };
    one._final = callback => {
      waiting.finish = callback;
      head.end();
    };
    head.on("drain", () => tell("drain"));
    arrive(() => tell("finish"));
  }
  if (readable) {
    one._read = flows ? () => tail.resume() : () => {
      for (;;) {
        const chunk = tail.read();
        if (chunk === null) return void (waiting.more = one._read);
        if (!one.push(chunk)) return;
      }
    };
    if (flows) tail.on("data", chunk => one.push(chunk) || tail.pause());
    else tail.on("readable", () => tell("more"));
    tail.on("end", () => one.push(null));
  }
  one._destroy = (error, callback) => {
    const late = over;
    if (!error && !late) error = aborted();
    Object.assign(waiting, {drain: undefined, finish: undefined, more: undefined});
    if (!late) close = callback;
    for (const part of parts(late)) discard(part, error);
    if (late) callback(error);
  };
  watch(error => {
    const callback = close;
    over = true;
    close = undefined;
    if (callback) callback(error);
    else if (error) one.destroy(error);
    else if (flows && !readable && !writable) one.destroy();
  });
  return one;
}

function pair(source, sink) {
  if (source && typeof source.read !== "function") source = Readable.wrap(source);
  return joined(sink, source, {
    arrive: callback => sink.on("finish", callback),
    parts: over => over ? [] : [sink, source],
    watch(done) {
      for (const [part, other, open] of [[sink, source, isWritable(sink)], [source, sink, isReadable(source)]]) {
        if (!open) continue;
        finished(part, error => {
          if (error) discard(other, error);
          done(error);
        });
      }
    },
  });
}

// A stream that gives a function what is written, and reads what it returns.
function duplexOf(action) {
  const controller = new AbortController(), {signal} = controller, input = [];
  let taken;
  const give = step => {
    if (!taken) return void input.push(step);
    taken(step);
    taken = undefined;
  };
  const result = action((async function* () {
    for (;;) {
      const {done, chunk, callback} = await (input.shift() ?? new Promise(resolve => { taken = resolve; }));
      later(callback);
      if (done) return;
      if (signal.aborted) throw aborted(signal);
      yield chunk;
    }
  })(), {signal});
  if (result instanceof Duplex) return result;
  const final = callback => give({done: true, callback});
  const options = {objectMode: true, final, write: (chunk, encoding, callback) => give({chunk, callback}), destroy(error, callback) {
    controller.abort(error);
    give({done: true, callback: none}); // The function may wait for its input.
    callback(error);
  }};
  if (iterates(result)) return from(result, options, Duplex);
  if (typeof result?.then !== "function") throw wrong("Iterable, AsyncIterable or AsyncFunction", "body");
  const answer = result.then(value => {
    if (given(value)) throw wrong("nully", "body");
  });
  const one = new Duplex({...options, readable: false, final(callback) {
    final(() => answer.then(() => later(callback, null), error => later(callback, error)));
  }});
  answer.catch(error => discard(one, error));
  return one;
}

function duplexFrom(body) {
  if (body instanceof Duplex) return body;
  if (isWeb(body) || isWeb(body?.writable)) throw unsupported("web streams in stream.Duplex.from");
  if (typeof Blob === "function" && body instanceof Blob) throw unsupported("a Blob in stream.Duplex.from");
  if (isSource(body)) return pair(body, isSink(body) ? body : undefined);
  if (isSink(body)) return pair(undefined, body);
  if (typeof body === "function") return duplexOf(body);
  if (iterates(body)) return from(body, {writable: false}, Duplex);
  if (body && [body.readable, body.writable].some(part => part && typeof part === "object")) {
    const {readable, writable} = body;
    return pair(!readable || isSource(readable) ? readable : duplexFrom(readable), !writable || isSink(writable) ? writable : duplexFrom(writable));
  }
  if (typeof body?.then !== "function") throw invalid("body", "an instance of Stream, Iterable, AsyncIterable, Promise, a function, or an object with readable and writable");
  const one = new Duplex({objectMode: true, writable: false});
  body.then(value => {
    if (given(value)) one.push(value);
    one.push(null);
  }, error => discard(one, error));
  return one;
}

function compose(...stages) {
  if (stages.length === 0) throw missing("streams");
  if (stages.length === 1) return duplexFrom(stages[0]);
  const parts = stages.map((stage, at) => typeof stage === "function" && (at === 0 || at === stages.length - 1) ? duplexFrom(stage) : stage);
  const refuse = (at, kind) => { throw fault("ERR_INVALID_ARG_VALUE", `The argument 'streams[${at}]' must be ${kind}`, TypeError); };
  for (const [at, part] of parts.entries()) {
    if (isWeb(part)) throw unsupported("web streams in stream.compose");
    if (!isNode(part)) continue;
    if (at < parts.length - 1 && !isReadable(part)) refuse(at, "readable");
    if (at > 0 && !isWritable(part)) refuse(at, "writable");
  }
  let done = none;
  const [head] = parts, tail = run(parts, once(error => done(error)));
  return joined(head, tail, {
    flows: true, parts: () => [tail],
    arrive: callback => finished(tail, callback),
    watch(action) { done = action; },
  });
}

function addAbortSignal(signal, one) {
  if (signal === null || typeof signal !== "object" || !("aborted" in signal)) throw invalid("signal", "an instance of AbortSignal");
  if (isWeb(one)) throw unsupported("web streams in stream.addAbortSignal");
  if (!isNode(one)) throw invalid("stream", "an instance of Stream");
  const abort = () => one.destroy(aborted(signal));
  if (signal.aborted) abort();
  else finished(one, onAbort(signal, abort));
  return one;
}

// ---- stream/consumers, which the layer gives to require and import

const gather = async source => {
  const parts = [];
  for await (const chunk of source) parts.push(ArrayBuffer.isView(chunk) ? bytesOf(chunk) : chunk instanceof ArrayBuffer ? Buffer.from(chunk) : Buffer.from(`${chunk}`));
  return Buffer.concat(parts);
};
const consumers = {
  arrayBuffer: async source => new Uint8Array(await gather(source)).buffer,
  blob: async source => new Blob([await gather(source)]),
  buffer: gather,
  bytes: async source => new Uint8Array(await gather(source)),
  async text(source) {
    const decoder = decoding("utf8");
    let result = "";
    for await (const chunk of source) {
      if (typeof chunk === "string") result += chunk;
      else if (ArrayBuffer.isView(chunk) || chunk instanceof ArrayBuffer) result += decoder.write(ArrayBuffer.isView(chunk) ? bytesOf(chunk) : Buffer.from(chunk));
      else throw invalid("list", "an instance of SharedArrayBuffer, ArrayBuffer or ArrayBufferView");
    }
    return (result + decoder.end()).replace(/^\ufeff/, "");
  },
  json: async source => JSON.parse(await consumers.text(source)),
};

// ---- events.once and events.on

const attach = (emitter, name, listener, options) => {
  if (typeof emitter?.on === "function") {
    emitter[options?.once ? "once" : "on"](name, listener);
    return () => emitter.removeListener(name, listener);
  }
  if (typeof emitter?.addEventListener !== "function") throw invalid("emitter", "an instance of EventEmitter");
  emitter.addEventListener(name, listener, options);
  return () => emitter.removeEventListener(name, listener);
};

async function onceEvent(emitter, name, options = {}) {
  record(options, "options");
  const {signal} = options;
  watched(signal, "options.signal");
  if (signal?.aborted) throw aborted(signal);
  return new Promise((resolve, reject) => {
    const forget = [];
    const settle = action => value => {
      for (const one of forget) one();
      action(value);
    };
    const resolved = settle(resolve), rejected = settle(reject);
    forget.push(attach(emitter, name, (...values) => resolved(values), {once: true}));
    if (name !== "error" && typeof emitter.once === "function") forget.push(attach(emitter, "error", rejected, {once: true}));
    if (signal) forget.push(onAbort(signal, () => rejected(aborted(signal))));
  });
}

function onEvent(emitter, name, options = {}) {
  record(options, "options");
  const {signal, close = []} = options;
  const high = options.highWaterMark ?? options.highWatermark ?? Number.MAX_SAFE_INTEGER;
  const low = options.lowWaterMark ?? options.lowWatermark ?? 1;
  watched(signal, "options.signal");
  for (const [mark, value] of [["highWaterMark", high], ["lowWaterMark", low]]) if (!Number.isInteger(value) || value < 1) throw range(mark, ">= 1", value);
  if (signal?.aborted) throw aborted(signal);
  const values = [], readers = [], forget = [];
  let error, over = false, paused = false;
  const finish = () => {
    for (const one of forget.splice(0)) one();
    over = true;
    for (const {resolve} of readers.splice(0)) resolve({value: undefined, done: true});
    return Promise.resolve({value: undefined, done: true});
  };
  const failed = failure => {
    if (readers.length > 0) readers.shift().reject(failure);
    else error = failure;
    finish();
  };
  forget.push(attach(emitter, name, (...value) => {
    if (readers.length > 0) return readers.shift().resolve({value, done: false});
    values.push(value);
    if (!paused && values.length > high && emitter.pause) {
      paused = true;
      emitter.pause();
    }
  }));
  if (name !== "error" && typeof emitter.on === "function") forget.push(attach(emitter, "error", failed));
  for (const one of close) forget.push(attach(emitter, one, finish));
  if (signal) forget.push(onAbort(signal, () => failed(aborted(signal))));
  return Object.setPrototypeOf({
    next() {
      if (values.length > 0) {
        const value = values.shift();
        if (paused && values.length < low) {
          paused = false;
          emitter.resume();
        }
        return Promise.resolve({value, done: false});
      }
      if (error) {
        const failure = error;
        error = undefined;
        return Promise.reject(failure);
      }
      if (over) return finish();
      return new Promise((resolve, reject) => readers.push({resolve, reject}));
    },
    return: finish,
    throw(failure) {
      if (!(failure instanceof Error)) throw invalid("EventEmitter.AsyncIterator", "an instance of Error");
      failed(failure);
    },
    [asyncIterator]() { return this; },
  }, Object.getPrototypeOf(Object.getPrototypeOf(async function* () {}).prototype));
}

// ---- The class of older code

// It has no queue: its code emits the data itself. An emitter of the runtime
// needs no constructor.
function Stream() {}
Stream.prototype = Object.create((events.EventEmitter ?? events).prototype);
const isStream = value => [Readable, Writable].some(Class => value instanceof Class) || Object.prototype.isPrototypeOf.call(Stream.prototype, value);
define(Stream, {[hasInstance](value) { return this === Stream ? isStream(value) : Function.prototype[hasInstance].call(this, value); }});
define(Stream.prototype, {
  constructor: Stream,
  pipe(target, options) {
    const source = this, sink = sinkOf(target), forget = [];
    const clean = () => { for (const one of forget.splice(0)) one(); };
    const on = (one, name, listener) => forget.push(attach(one, name, listener));
    let over = false;
    const once = action => () => {
      if (!over) action();
      over = true;
    };
    on(source, "data", chunk => { if (sink.writable && sink.write(chunk) === false) source.pause?.(); });
    on(sink, "drain", () => { if (source.readable) source.resume?.(); });
    if (options?.end !== false && !isOutput(target)) {
      on(source, "end", once(() => sink.end()));
      on(source, "close", once(() => sink.destroy?.()));
    }
    for (const one of [source, sink]) {
      const failed = error => {
        clean();
        if (one.listenerCount("error") === 0) throw error;
      };
      one.prependListener("error", failed);
      forget.push(() => one.removeListener("error", failed));
    }
    for (const [one, name] of [[source, "end"], [source, "close"], [sink, "close"]]) on(one, name, clean);
    sink.emit("pipe", source);
    return target;
  },
});

// ---- Installation

function repair() {
  const prototypes = [Writable, Duplex, Transform, PassThrough].map(({prototype}) => prototype);
  const options = {
    configurable: true,
    get() { return sides(this)[0]?.options; },
    set(value) { start(this, value); },
  };
  define(Readable.prototype, reading);
  expose(Readable.prototype, readingFields, one => one._readableState);
  for (const prototype of prototypes) {
    define(prototype, writing);
    expose(prototype, writingFields, one => one._writableState);
  }
  expose(Writable.prototype, {writableAborted}, one => one._writableState);
  define(Writable.prototype, {[asyncDispose]: disposing("writableFinished", failure => failure.name === "AbortError")}); // A Duplex has that of Readable.
  for (const {prototype} of [Transform, PassThrough]) define(prototype, transforming);
  for (const {prototype} of [Readable, Writable]) {
    expose(prototype, sharedFields, one => sides(one).length > 0 && sides(one));
    Object.defineProperty(prototype, "_options", options);
  }
  define(Readable.prototype, {
    ...answering,
    ...Object.fromEntries(Object.entries(giving).map(([name, method]) => [name, {[name](...input) { return from(method.apply(this, input)); }}[name]])),
    [asyncIterator]() { return chunks(this); },
    [asyncDispose]: disposing("readableEnded", (failure, error) => failure === error),
    iterator(options) {
      if (options !== undefined) record(options, "options");
      return chunks(this, options);
    },
    compose(next, options) {
      const signal = settings(options);
      if (isNode(next) && !isWritable(next)) throw fault("ERR_INVALID_ARG_VALUE", "The argument 'stream' must be writable", TypeError);
      const one = compose(this, next);
      return signal ? addAbortSignal(signal, one) : one;
    },
  });
  define(Readable, {
    from,
    wrap: (old, options) => new Readable({objectMode: old.readableObjectMode ?? old.objectMode ?? true, ...options, destroy(error, callback) {
      discard(old, error);
      callback(error);
    }}).wrap(old),
  });
  define(Duplex, {from: duplexFrom});
  // A Duplex is a Writable too, but inherits only from Readable.
  define(Writable, {[hasInstance](value) {
    return Function.prototype[hasInstance].call(this, value) || this === Writable && value instanceof Duplex;
  }});
  // The module of Node.js is the class Stream itself. A module that is no function
  // can still be inherited from as older code does it.
  if (typeof stream !== "function") {
    define(stream, {prototype: Stream.prototype, call: Stream.call.bind(Stream), apply: Stream.apply.bind(Stream), [hasInstance]: isStream});
    stream.Stream = Stream;
  }
  Object.assign(stream.promises, {pipeline: pipelinePromise, finished: finishedPromise});
  Object.assign(stream, {
    pipeline, finished, compose, addAbortSignal, isReadable, isWritable, isErrored, isDisturbed, isDestroyed,
    getDefaultHighWaterMark: standard,
    setDefaultHighWaterMark(objectMode, value) {
      if (!Number.isInteger(value) || value < 0) throw range("value", ">= 0", value);
      marks[objectMode ? "objects" : "bytes"] = value;
    },
  });
}

// A newer runtime can have other classes. This file changes only those that
// have the gaps and keep their options where it finds them.
const plain = () => {
  const options = {highWaterMark: 1, write() {}};
  const keeps = [Readable, Writable].every(Class => new Class(options)._options === options);
  return keeps && new Writable(options).write("ab") !== false;
};
if (plain()) repair();
if (events.once === undefined) events.once = onceEvent;
if (events.on === undefined) events.on = onEvent;

module.exports = {consumers};
