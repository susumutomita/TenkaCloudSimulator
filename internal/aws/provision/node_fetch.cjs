// Gives functions the Fetch API of Node.js in a Lambda runtime of the AWS
// Emulator whose Response has no `body` (docs/aws-service-routing.md). There,
// code that builds a response from another one would send an empty body.
"use strict";

if ("body" in globalThis.Response.prototype) return;

const {randomBytes} = require("node:crypto");
const clients = {"http:": require("node:http"), "https:": require("node:https")};
const zlib = require("node:zlib");

const set = (owner, name, value) => Object.defineProperty(owner, name, {value, writable: true, configurable: true});
const unsupported = what => new TypeError(`The AWS Emulator's Lambda runtime does not support ${what}`);
const token = /^[\w!#$%&'*+.^`|~-]+$/;
const redirects = [301, 302, 303, 307, 308];
const bodiless = [101, 103, 204, 205, 304];

const dictionary = init => {
  if (init === undefined || init === null) return {};
  if (typeof init !== "object" && typeof init !== "function") throw new TypeError("The init argument must be an object");
  return init;
};

const login = ({username, password}) => username || password ? `${username}${password && `:${password}`}@` : "";
// Servers write addresses in UTF-8, and a header has each byte as a character.
const readable = text => {
  const bytes = Buffer.from(text, "latin1"), read = bytes.toString();
  return Buffer.from(read).equals(bytes) ? read : text;
};

// What Node.js encodes in the parts of an address. encodeURIComponent keeps "'".
const inPath = /[^!-~]+|["<>^`{}]/g, inQuery = /[^!-~]+|["<>']/g, inHash = /[^!-~]+|["<>`]/g;
const encode = (part, unsafe) => part.replace(unsafe, text => encodeURIComponent(text).replace(/'/g, "%27"));

// A part of the name of a host in ASCII (Punycode, RFC 3492).
const ascii = label => {
  if (/^[\0-\x7f]*$/.test(label)) return label;
  const points = [...label].map(letter => letter.codePointAt(0)), plain = points.filter(point => point < 128);
  const digit = value => "abcdefghijklmnopqrstuvwxyz0123456789"[value];
  let text = `xn--${String.fromCharCode(...plain)}${plain.length > 0 ? "-" : ""}`;
  for (let done = plain.length, delta = 0, bias = 72, next = 128; done < points.length; delta++, next++) {
    const least = Math.min(...points.filter(point => point >= next));
    delta += (least - next) * (done + 1);
    next = least;
    for (const point of points) {
      if (point < next) delta++;
      if (point !== next) continue;
      let rest = delta;
      for (let at = 36; ; at += 36) {
        const limit = Math.min(Math.max(at - bias, 1), 26);
        if (rest < limit) break;
        text += digit(limit + (rest - limit) % (36 - limit));
        rest = Math.floor((rest - limit) / (36 - limit));
      }
      text += digit(rest);
      delta = Math.floor(delta / (done === plain.length ? 700 : 2));
      delta += Math.floor(delta / ++done);
      for (bias = 0; delta > 455; bias += 36) delta = Math.floor(delta / 35);
      bias += Math.floor(36 * delta / (delta + 38));
      delta = 0;
    }
  }
  return text;
};
// Letters that show nothing. A name loses them.
const hidden = /[\u00ad\u034f\u115f\u1160\u17b4\u17b5\u180b-\u180f\u200b\u2060-\u2064\u206a-\u206f\ufe00-\ufe0f\ufeff]/g;
// A host as Node.js writes it, but numbers of an address stay as they are.
const hostOf = (host, usual) => {
  const [, name, port] = /^(.*?)(:\d*)?$/s.exec(host);
  let text = name;
  if (!name.startsWith("[")) {
    try {
      text = decodeURIComponent(name);
      // Each letter alone, because the end of a word can change a small letter.
      if (/[^\0-\x7f]/.test(text)) text = text.normalize("NFKC").replace(/\u3002/g, ".").replace(hidden, "").replace(/[^]/gu, letter => letter.toLowerCase()).normalize("NFC");
    } catch {
      text = "";
    }
    if (text === "" || /[\0- #%/:<>?@[\\\]^|\x7f]/.test(text)) throw new TypeError("Invalid URL");
  }
  return text.toLowerCase().split(".").map(ascii).join(".") + (port === ":" || port === usual ? "" : port ?? "");
};

// The address as Node.js writes it. The emulator's URL encodes nothing, changes
// the query in `href`, and joins only paths.
const locate = (input, base) => {
  let text = (/[^\0- ](?:[^]*[^\0- ])?/.exec(`${input}`)?.[0] ?? "").replace(/[\t\n\r]/g, "").toWellFormed();
  // In front of the query, a backslash is a slash, but not in other schemes.
  if (!/^(?!https?:)[a-z][a-z\d+.-]*:/i.test(text)) text = text.replace(/^[^?#]+/, path => path.replace(/\\/g, "/"));
  if (base) {
    const from = new URL(base), {protocol, host, pathname, search} = from;
    // With the scheme of the base and no slashes, the rest is relative too.
    const rest = text.slice(protocol.length);
    const same = text.toLowerCase().startsWith(protocol) && !rest.startsWith("//");
    if (same) text = rest;
    if (same || !/^[a-z][a-z\d+.-]*:/i.test(text)) {
      const start = {"": pathname + search, "#": pathname + search, "?": pathname, "/": ""}[text.charAt(0)] ?? pathname.replace(/[^/]*$/, "");
      text = protocol + (text.startsWith("//") ? "" : `//${login(from)}${host}${start}`) + text;
    }
  }
  const url = new URL(text), {protocol, host: given, pathname, search, hash} = url;
  if (!clients[protocol]) {
    const [, way, query, rest] = /^([^?#]*)([^#]*)(.*)/s.exec(text.slice(protocol.length));
    return {protocol, href: protocol + encode(way, way.startsWith("/") ? inPath : /[^ -~]+| $/g) + encode(query, /[^!-~]+|["<>]/g) + encode(rest, inHash)};
  }
  const host = hostOf(given, protocol === "https:" ? ":443" : ":80");
  const steps = [], dotted = pathname.replace(/(?<=\/)(?:\.|%2e){1,2}(?=\/|$)/gi, step => step.replace(/%2e/gi, "."));
  for (const step of dotted.split("/").slice(1)) {
    if (step === "..") steps.pop();
    else if (step !== ".") steps.push(step);
  }
  if (/\/\.\.?$/.test(dotted)) steps.push("");
  const origin = `${protocol}//${host}`, secret = encode(login(url), inPath), path = `/${encode(steps.join("/"), inPath)}${encode(search, inQuery)}`;
  return {protocol, origin, path, secret, href: `${protocol}//${secret}${host}${path}`, hash: encode(hash, inHash)};
};
const parsed = input => {
  try {
    return locate(input);
  } catch (cause) {
    throw new TypeError(`Failed to parse URL from ${input}`, {cause});
  }
};

const visitAll = (list, visit, bound) => {
  if (typeof visit !== "function") throw new TypeError("The callback must be a function");
  for (const [name, value] of list) visit.call(bound, value, name, list);
};

const fixed = new WeakSet(); // The headers that nobody may change.
class Headers {
  #values = new Map();

  constructor(init) {
    if (init === undefined) return;
    if (init === null || typeof init !== "object" && typeof init !== "function") throw new TypeError("Headers need an object or a sequence of pairs");
    if (init[Symbol.iterator] === undefined) {
      for (const name of Reflect.ownKeys(init)) if (Object.prototype.propertyIsEnumerable.call(init, name)) this.append(name, init[name]);
      return;
    }
    for (const entry of init) {
      const pair = typeof entry === "object" ? [...entry] : [];
      if (pair.length !== 2) throw new TypeError("Each header must be a name and a value");
      this.append(...pair);
    }
  }

  #name(name) {
    const text = `${name}`;
    if (!token.test(text)) throw new TypeError(`${text} is an invalid header name`);
    return text.toLowerCase();
  }
  #value(value) {
    const text = `${value}`.replace(/^[\t\n\r ]+|[\t\n\r ]+$/g, "");
    if (/[\0\n\r]|[^\0-\xff]/.test(text)) throw new TypeError("This header value is invalid");
    return text;
  }
  #entries() {
    return [...this.#values.keys()].sort().flatMap(name => name === "set-cookie" ? this.#values.get(name).map(value => [name, value]) : [[name, this.get(name)]]);
  }
  // Code may change the headers while it iterates.
  *#walk(pick) {
    for (let at = 0, list = this.#entries(); at < list.length; list = this.#entries()) yield pick(list[at++]);
  }
  #change() {
    if (fixed.has(this)) throw new TypeError("immutable");
  }

  append(name, value) {
    [name, value] = [this.#name(name), this.#value(value)];
    this.#change();
    this.#values.set(name, [...this.#values.get(name) ?? [], value]);
  }
  set(name, value) {
    [name, value] = [this.#name(name), this.#value(value)];
    this.#change();
    this.#values.set(name, [value]);
  }
  delete(name) {
    name = this.#name(name);
    this.#change();
    this.#values.delete(name);
  }
  get(name) {
    name = this.#name(name);
    return this.#values.get(name)?.join(name === "cookie" ? "; " : ", ") ?? null;
  }
  has(name) { return this.#values.has(this.#name(name)); }
  getSetCookie() { return [...this.#values.get("set-cookie") ?? []]; }
  keys() { return this.#walk(([name]) => name); }
  values() { return this.#walk(([, value]) => value); }
  entries() { return this.#walk(entry => entry); }
  forEach(visit, bound) { visitAll(this, visit, bound); }
}
set(Headers.prototype, Symbol.iterator, Headers.prototype.entries);

const fix = headers => {
  fixed.add(headers);
  return headers;
};

class FormData {
  #entries = [];

  constructor(form) {
    if (form !== undefined) throw new TypeError("FormData takes no argument");
  }

  #entry([name, value, filename], count) {
    if (count < 2) throw new TypeError("FormData needs a name and a value");
    if (!(value instanceof Blob)) {
      if (count > 2) throw new TypeError("Only a Blob can have a file name");
      return [`${name}`, `${value}`];
    }
    if (value instanceof File && filename === undefined) return [`${name}`, value];
    return [`${name}`, new File([value], filename ?? "blob", {type: value.type, lastModified: value.lastModified})];
  }

  append(...input) { this.#entries.push(this.#entry(input, input.length)); }
  set(...input) {
    const entry = this.#entry(input, input.length);
    const at = this.#entries.findIndex(([name]) => name === entry[0]);
    if (at < 0) return void this.#entries.push(entry);
    this.#entries[at] = entry;
    this.#entries = this.#entries.filter(([name], index) => index <= at || name !== entry[0]);
  }
  delete(name) { this.#entries = this.#entries.filter(entry => entry[0] !== `${name}`); }
  getAll(name) { return this.#entries.filter(entry => entry[0] === `${name}`).map(([, value]) => value); }
  get(name) { return this.getAll(name)[0] ?? null; }
  has(name) { return this.getAll(name).length > 0; }
  *#walk(pick) { for (let at = 0; at < this.#entries.length; at++) yield pick(this.#entries[at]); }
  keys() { return this.#walk(([name]) => name); }
  values() { return this.#walk(([, value]) => value); }
  entries() { return this.#walk(entry => [...entry]); }
  forEach(visit, bound) { visitAll(this, visit, bound); }
}
set(FormData.prototype, Symbol.iterator, FormData.prototype.entries);

// The last valid type in the Content-Type header.
const mediaType = headers => {
  const list = headers.get("content-type")?.match(/(?:[^,"]|"(?:\\.|[^"\\])*"?)+/g) ?? [];
  for (const text of list.reverse()) {
    const [, essence, rest] = /^\s*([^\s;]+)\s*(;.*)?$/.exec(text) ?? [];
    if (!essence?.split("/").every(part => token.test(part)) || !/^[^/]+\/[^/]+$/.test(essence)) continue;
    const parameters = {};
    for (const [, name, quoted, plain] of (rest ?? "").matchAll(/;\s*([^\s;=]+)=(?:"((?:\\.|[^"\\])*)"[^;]*|([^;]*))/g)) {
      parameters[name.toLowerCase()] ??= quoted?.replace(/\\(.)/g, "$1") ?? plain.trimEnd();
    }
    return {essence: essence.toLowerCase(), parameters};
  }
};

const writeForm = form => {
  const boundary = `----formdata-tenka-${randomBytes(12).toString("hex")}`;
  const lines = text => text.replace(/\r?\n|\r/g, "\r\n");
  const quote = text => text.replaceAll("\n", "%0A").replaceAll("\r", "%0D").replaceAll('"', "%22");
  const parts = [];
  for (const [name, value] of form) {
    const head = `--${boundary}\r\nContent-Disposition: form-data; name="${quote(lines(name))}"`;
    if (typeof value === "string") parts.push(Buffer.from(`${head}\r\n\r\n${lines(value)}\r\n`));
    else parts.push(Buffer.from(`${head}${value.name && `; filename="${quote(value.name)}"`}\r\nContent-Type: ${value.type || "application/octet-stream"}\r\n\r\n`), value, Buffer.from("\r\n"));
  }
  parts.push(Buffer.from(`--${boundary}--\r\n`));
  return {parts, type: `multipart/form-data; boundary=${boundary}`};
};

const attribute = String.raw`;[ \t]*([\w!#$%&'+.^|~-]+)(\*?)=[ \t]*(?:"([^"\r\n]*)"|([^\s;"]+))`;
const disposition = new RegExp(`^form-data(?:[ \\t]*${attribute})*[ \\t;]*$`, "i");
const readForm = (bytes, boundary) => {
  const form = new FormData();
  const wrong = () => new TypeError("Failed to parse body as FormData.");
  const mark = `--${boundary}`;
  const at2 = at => bytes.toString("latin1", at, at + 2);
  for (let at = bytes.indexOf(mark), end; ; at = end + 2) {
    if (boundary === undefined || at < 0) throw wrong();
    at += Buffer.byteLength(mark);
    if (at2(at) === "--") return form;
    const start = bytes.indexOf("\r\n\r\n", at);
    end = bytes.indexOf(`\r\n${mark}`, start + 4);
    if (at2(at) !== "\r\n" || start < 0 || end < 0) throw wrong();
    const fields = {};
    for (const line of bytes.toString("utf8", at + 2, start).split("\r\n")) {
      const [, name = "", value] = /^[ \t]*([^\s:]+)[ \t]*:[ \t]*(.*?)[ \t]*$/.exec(line) ?? [];
      if (!token.test(name)) throw wrong();
      fields[name.toLowerCase()] = value;
    }
    const given = {};
    if (!disposition.test(fields["content-disposition"])) throw wrong();
    for (const [, name, extended, quoted, plain] of fields["content-disposition"].matchAll(new RegExp(attribute, "g"))) {
      if (extended && !/^utf-8''/i.test(plain)) throw wrong();
      given[name.toLowerCase() + extended] = extended ? decodeURIComponent(plain.slice(7)) : plain ?? quoted.replace(/%0a/gi, "\n").replace(/%0d/gi, "\r").replaceAll("%22", '"');
    }
    const name = given["name*"] ?? given.name;
    const filename = given["filename*"] ?? given.filename;
    if (name === undefined) throw wrong();
    let content = bytes.subarray(start + 4, end);
    if (fields["content-transfer-encoding"] === "base64") content = Buffer.from(content.toString(), "base64");
    form.append(name, filename === undefined ? content.toString() : new File([content], filename, {type: fields["content-type"] ?? "text/plain"}));
  }
};
// One character of the text stands for one byte.
const unescaped = text => Buffer.from(text.replace(/%([\da-f]{2})/gi, (_, hex) => String.fromCharCode(parseInt(hex, 16))), "latin1");
const readParameters = bytes => {
  const form = new FormData();
  const decode = text => unescaped(text.replaceAll("+", " ")).toString();
  for (const pair of bytes.toString("latin1").split("&")) {
    if (pair === "") continue;
    const [, name, value] = /^([^=]*)=?(.*)$/s.exec(pair);
    form.append(decode(name), decode(value));
  }
  return form;
};

const streamed = parts => {
  const rest = parts.values();
  return new ReadableStream({
    type: "bytes",
    async pull(controller) {
      for (const part of rest) {
        const bytes = part instanceof Blob ? await part.bytes() : part;
        if (bytes.length > 0) return controller.enqueue(new Uint8Array(bytes)); // The stream may take the buffer away.
      }
      controller.close();
    },
  });
};
const disturbed = stream => stream[Symbol.for("nodejs.stream.disturbed")];
const unusable = ({stream}) => stream.locked || disturbed(stream);

// The stream of a body and its type. `kept` says that a redirect can send it again.
const extract = (body, keepalive) => {
  const own = (parts, type) => ({stream: streamed(parts), kept: true, type});
  if (body instanceof URLSearchParams) return own([Buffer.from(`${body}`)], "application/x-www-form-urlencoded;charset=UTF-8");
  if (body instanceof ArrayBuffer) return own([Buffer.from(body.slice())]);
  if (ArrayBuffer.isView(body)) return own([new Uint8Array(body.buffer, body.byteOffset, body.byteLength).slice()]);
  if (body instanceof FormData) {
    const {parts, type} = writeForm(body);
    return own(parts, type);
  }
  if (body instanceof Blob) return own([body], body.type || undefined);
  if (typeof body[Symbol.asyncIterator] !== "function") return own([Buffer.from(`${body}`.toWellFormed())], "text/plain;charset=UTF-8");
  if (keepalive) throw new TypeError("A request with keepalive cannot send a stream");
  if (unusable({stream: body}) || body.readableDidRead || body.readableAborted) throw new TypeError("Response body object should not be disturbed or locked");
  if (!(body instanceof ReadableStream)) {
    const chunks = async function* () { for await (const chunk of body) if (chunk.length !== 0) yield new Uint8Array(Buffer.from(chunk)); };
    return {stream: ReadableStream.from(chunks()), kept: false};
  }
  return {stream: body, kept: false};
};

const readAll = async (stream, signal) => {
  const reader = stream.getReader();
  const chunks = [];
  for (;;) {
    const {value, done} = await reader.read();
    if (signal?.aborted) return; // Nobody waits for the rest, and a source may have no end.
    if (done) return Buffer.concat(chunks);
    if (!(value instanceof Uint8Array)) throw new TypeError("Received non-Uint8Array chunk");
    chunks.push(value);
  }
};

const states = new WeakMap(); // Of requests and responses.
const stateOf = (object, Class) => {
  if (!(object instanceof Class && states.has(object))) throw Object.assign(new TypeError("Illegal invocation"), {code: "ERR_INVALID_THIS"});
  return states.get(object);
};
const make = (Class, state) => {
  const object = Object.create(Class.prototype);
  states.set(object, state);
  return object;
};
const copy = (object, Class) => {
  const state = stateOf(object, Class);
  const {body, headers} = state;
  if (body && unusable(body)) throw new TypeError(`${Class.name}.clone: Body has already been consumed.`);
  const [mine, other] = body?.stream.tee() ?? [];
  if (body) state.body = {...body, stream: mine};
  const copied = new Headers(headers);
  return {...state, headers: fixed.has(headers) ? fix(copied) : copied, body: body && {...body, stream: other}};
};
const typed = (headers, body) => {
  if (body?.type !== undefined && !headers.has("content-type")) headers.append("content-type", body.type);
};

const text = bytes => bytes.toString().replace(/^\ufeff{1,2}/, ""); // Node.js drops two marks as well.
const results = {
  text,
  json: bytes => JSON.parse(text(bytes)),
  bytes: bytes => new Uint8Array(bytes),
  arrayBuffer: bytes => new Uint8Array(bytes).buffer,
  blob(bytes, headers) {
    const {essence = "", parameters = {}} = mediaType(headers) ?? {};
    const given = Object.entries(parameters).map(([name, value]) => `;${name}=${token.test(value) ? value : `"${value.replace(/["\\]/g, "\\$&")}"`}`);
    return new Blob([bytes], {type: essence + given.join("")});
  },
  formData(bytes, headers) {
    const {essence, parameters} = mediaType(headers) ?? {};
    if (essence === "multipart/form-data") return readForm(bytes, parameters.boundary);
    if (essence === "application/x-www-form-urlencoded") return readParameters(bytes);
    throw new TypeError('Content-Type was not one of "multipart/form-data" or "application/x-www-form-urlencoded".');
  },
};
// Gives a class the getters of its state and the methods that read its body.
const complete = (Class, names) => {
  const getter = (name, get) => Object.defineProperty(Class.prototype, name, {get, configurable: true});
  for (const name of names) getter(name, function () { return stateOf(this, Class)[name]; });
  getter("body", function () { return stateOf(this, Class).body?.stream ?? null; });
  getter("bodyUsed", function () {
    const {body} = stateOf(this, Class);
    return body ? disturbed(body.stream) : false;
  });
  for (const [name, convert] of Object.entries(results)) {
    set(Class.prototype, name, {async [name]() {
      const {body, headers} = stateOf(this, Class);
      if (body && unusable(body)) throw new TypeError("Body is unusable: Body has already been read");
      return convert(body ? await readAll(body.stream) : Buffer.alloc(0), headers);
    }}[name]);
  }
};

class Response {
  constructor(body, init) {
    const {status = 200, statusText = "", headers} = dictionary(init);
    const state = {type: "default", url: "", redirected: false, status: Math.trunc(Number(status)), statusText: `${statusText}`, headers: new Headers(headers), body: undefined};
    if (!(state.status >= 200 && state.status <= 599)) throw new RangeError('init["status"] must be in the range of 200 to 599, inclusive.');
    if (!/^[\t -~\x80-\xff]*$/.test(state.statusText)) throw new TypeError("Invalid statusText");
    if (body !== undefined && body !== null) {
      if (bodiless.includes(state.status)) throw new TypeError(`Response constructor: Invalid response status code ${state.status}`);
      state.body = extract(body);
      typed(state.headers, state.body);
    }
    states.set(this, state);
  }

  static error() { return make(Response, {...states.get(new Response()), type: "error", status: 0, headers: fix(new Headers())}); }
  static json(data, init) {
    const body = JSON.stringify(data);
    if (body === undefined) throw new TypeError("Value is not JSON serializable");
    const {status, statusText, headers} = dictionary(init);
    const own = new Headers(headers);
    typed(own, {type: "application/json"});
    return new Response(body, {status, statusText, headers: own});
  }
  static redirect(url, status = 302) {
    const {href, hash = ""} = parsed(url);
    if (!redirects.includes(status)) throw new RangeError(`Invalid status code ${status}`);
    const response = new Response(null, {status, headers: {location: href + hash}});
    fix(response.headers);
    return response;
  }

  get ok() { return this.status >= 200 && this.status <= 299; }
  clone() { return make(Response, copy(this, Response)); }
}
complete(Response, ["type", "url", "redirected", "status", "statusText", "headers"]);

const choices = {
  redirect: ["follow", "error", "manual"],
  credentials: ["same-origin", "omit", "include"],
  mode: ["cors", "no-cors", "same-origin"],
  cache: ["default", "no-store", "reload", "no-cache", "force-cache", "only-if-cached"],
  referrerPolicy: ["", "no-referrer", "no-referrer-when-downgrade", "same-origin", "origin", "strict-origin", "origin-when-cross-origin", "strict-origin-when-cross-origin", "unsafe-url"],
  duplex: ["half"],
};
const verb = method => {
  const upper = `${method}`.toUpperCase();
  if (!token.test(method) || ["CONNECT", "TRACE", "TRACK"].includes(upper)) throw new TypeError(`'${method}' is not a valid HTTP method.`);
  return ["DELETE", "GET", "HEAD", "OPTIONS", "POST", "PUT"].includes(upper) ? upper : `${method}`;
};
// Moves the body of a request to a new one. The first counts as used at once.
const takeOver = body => {
  if (unusable(body)) throw new TypeError("Cannot construct a Request with a Request object that has already been used.");
  const reader = body.stream.getReader();
  let next = reader.read();
  next.catch(() => {});
  const stream = new ReadableStream({
    async pull(controller) {
      const {value, done} = await (next ?? reader.read());
      next = undefined;
      if (done) controller.close();
      else controller.enqueue(value);
    },
    cancel: reason => reader.cancel(reason),
  }, {highWaterMark: 0});
  return {...body, stream};
};

class Request {
  constructor(input, init) {
    init = dictionary(init);
    const from = input instanceof Request ? stateOf(input, Request) : undefined;
    const state = {destination: "", isHistoryNavigation: false, isReloadNavigation: false, referrer: "about:client"};
    if (from) {
      state.url = from.url;
    } else {
      const {href, hash = "", secret} = parsed(input);
      if (secret) throw new TypeError(`Request cannot be constructed from a URL that includes credentials: ${input}`);
      state.url = href + hash;
    }
    for (const [name, list] of Object.entries(choices)) {
      state[name] = init[name] === undefined ? name !== "referrerPolicy" && from?.[name] || list[0] : `${init[name]}`;
      if (!list.includes(state[name])) throw new TypeError(`Request constructor: ${state[name]} is not an accepted type for ${name}`);
    }
    if (state.cache === "only-if-cached" && state.mode !== "same-origin") throw new TypeError("'only-if-cached' can be set only with 'same-origin' mode");
    if (init.window !== undefined && init.window !== null) throw new TypeError("'window' option must be null");
    if (init.referrer !== undefined && init.referrer !== "about:client") state.referrer = init.referrer === "" ? "" : parsed(init.referrer).href;
    state.integrity = `${init.integrity ?? from?.integrity ?? ""}`;
    state.keepalive = Boolean(init.keepalive ?? from?.keepalive);
    state.method = init.method === undefined ? from?.method ?? "GET" : verb(init.method);
    const signals = [init.signal === undefined ? from?.signal : init.signal].filter(signal => signal !== undefined && signal !== null);
    if (!signals.every(signal => signal instanceof AbortSignal)) throw new TypeError("The signal must be an AbortSignal");
    state.signal = AbortSignal.any(signals);
    // The message is the one of Node.js. It does not check the mode of another Request.
    if (init.mode !== undefined && state.mode === "no-cors" && !["GET", "HEAD", "POST"].includes(state.method)) throw new TypeError(`'${state.method} is unsupported in no-cors mode.`);
    state.headers = new Headers(init.headers === undefined ? from?.headers : init.headers);
    const given = init.body !== undefined && init.body !== null;
    if ((given || from?.body) && ["GET", "HEAD"].includes(state.method)) throw new TypeError("Request with GET/HEAD method cannot have body.");
    state.body = given ? extract(init.body, state.keepalive) : from?.body && takeOver(from.body);
    if (given) {
      typed(state.headers, state.body);
      if (!state.body.kept && init.duplex === undefined) throw new TypeError("RequestInit: duplex option is required when sending a body.");
    }
    states.set(this, state);
  }

  clone() {
    const state = copy(this, Request);
    return make(Request, {...state, signal: AbortSignal.any([state.signal])});
  }
}
complete(Request, ["method", "url", "headers", "destination", "referrer", "referrerPolicy", "mode", "credentials", "cache", "redirect", "integrity", "keepalive", "isReloadNavigation", "isHistoryNavigation", "signal", "duplex"]);

const failed = cause => new TypeError("fetch failed", {cause: typeof cause === "string" ? new Error(cause) : cause});

// Sends one request with the clients that tenka-egress.cjs watches. Like Node.js,
// it does not send the credentials of an address.
const send = ({origin, path, protocol}, {method, cache, mode, signal}, given, bytes) => new Promise((resolve, reject) => {
  const headers = new Headers(given);
  const refuse = (code, message) => reject(failed(Object.assign(new Error(message), {code})));
  const sends = ["POST", "PUT", "PATCH"].includes(method);
  const length = headers.get("content-length");
  if (length !== null && !/^\d+$/.test(length)) return refuse("UND_ERR_INVALID_ARG", "invalid content-length header");
  // Node.js takes 0 for no length if the method needs no body.
  if (length !== null && bytes && Number(length) !== bytes.length && (sends || Number(length) > 0)) return refuse("UND_ERR_REQ_CONTENT_LENGTH_MISMATCH", "Request body length does not match content-length header");
  const usual = {
    accept: "*/*", "accept-language": "*", "sec-fetch-mode": mode, "user-agent": "node",
    "accept-encoding": headers.has("range") ? "identity" : protocol === "https:" ? "br, gzip, deflate" : "gzip, deflate",
    ...(["no-store", "reload"].includes(cache) && {pragma: "no-cache", "cache-control": "no-cache"}),
    ...(cache === "no-cache" && {"cache-control": "max-age=0"}),
  };
  for (const [name, value] of Object.entries(usual)) if (!headers.has(name)) headers.set(name, value);
  for (const name of ["host", "content-length"]) headers.delete(name);
  if (bytes || sends) headers.set("content-length", bytes?.length ?? 0);
  const stop = () => {
    reject(signal.reason);
    request.destroy();
  };
  const fail = error => {
    signal.removeEventListener("abort", stop);
    reject(failed(error));
  };
  const request = clients[protocol].request(origin + path, {method, headers: Object.fromEntries(headers)}, response => {
    const chunks = [];
    response.on("data", chunk => chunks.push(chunk));
    response.on("error", fail);
    response.on("end", () => {
      signal.removeEventListener("abort", stop);
      const list = new Headers();
      for (let at = 0; at < response.rawHeaders.length; at += 2) {
        const value = response.rawHeaders[at + 1];
        // Node.js reads bytes here, and other text than Latin-1 is no header value.
        list.append(response.rawHeaders[at], /[^\0-\xff]/.test(value) ? Buffer.from(value).toString("latin1") : value);
      }
      resolve({status: response.statusCode, statusText: response.statusMessage, headers: fix(list), bytes: Buffer.concat(chunks)});
    });
  });
  request.on("error", fail);
  signal.addEventListener("abort", stop);
  request.end(bytes);
});

const unpackers = {
  gzip: zlib.gunzipSync,
  "x-gzip": zlib.gunzipSync,
  br: zlib.brotliDecompressSync,
  deflate: bytes => (bytes[0] & 15) === 8 ? zlib.inflateSync(bytes) : zlib.inflateRawSync(bytes),
};
const unpack = (bytes, encoding) => {
  const names = encoding?.toLowerCase().split(",").map(name => name.trim()).reverse() ?? [];
  if (names.includes("zstd")) throw unsupported("the content encoding zstd");
  if (!names.every(name => Object.hasOwn(unpackers, name))) return bytes; // Node.js returns such a body as it is.
  return names.reduce((packed, name) => packed.length > 0 ? unpackers[name](packed) : packed, bytes);
};
// The body of an answer. Its end comes with the read after the chunk, so that a
// signal can still end it before. A body that has ended keeps no bytes.
const received = ({bytes, headers}, signal) => {
  let stop;
  const forget = () => {
    signal.removeEventListener("abort", stop);
    bytes = undefined;
  };
  return new ReadableStream({
    type: "bytes",
    start(controller) {
      stop = () => {
        forget();
        controller.error(signal.reason);
      };
      signal.addEventListener("abort", stop);
    },
    pull(controller) {
      let content;
      try {
        content = bytes && unpack(bytes, headers.get("content-encoding"));
      } catch (cause) {
        forget();
        throw new TypeError("terminated", {cause});
      }
      bytes = undefined;
      if (content?.length > 0) return controller.enqueue(new Uint8Array(content));
      forget();
      controller.close();
    },
    cancel: forget,
  });
};

const broken = "failed to fetch the data URL";

// The forgiving-base64 decode of the Infra Standard: Buffer.from alone skips
// what is not base64.
const forgiving = text => {
  const packed = text.replace(/[\t\n\f\r ]/g, "");
  const digits = packed.length % 4 ? packed : packed.replace(/={1,2}$/, "");
  if (digits.length % 4 === 1 || /[^+/\dA-Za-z]/.test(digits)) throw failed(broken);
  return Buffer.from(digits, "base64");
};

const dataOf = href => {
  const url = href.replace(/#.*/s, "");
  const comma = url.indexOf(",");
  if (comma < 0) throw failed(broken);
  const media = url.slice("data:".length, comma).trim();
  const type = media.replace(/; *base64$/i, "").replace(/^(?=;)/, "text/plain");
  const content = unescaped(url.slice(comma + 1));
  const headers = new Headers({"content-type": /^[!#-'*+.^`|~\w-]+\/[!#-'*+.^`|~\w-]+ *(;|$)/.test(type) ? type : "text/plain;charset=US-ASCII"});
  const body = {stream: streamed([/; *base64$/i.test(media) ? forgiving(content.toString("latin1")) : content])};
  return make(Response, {type: "basic", url, redirected: false, status: 200, statusText: "OK", headers: fix(headers), body});
};

const fetch = async (input, init) => {
  const request = states.get(new Request(input, init));
  const {signal, redirect} = request;
  if (signal.aborted) request.body?.stream.cancel(signal.reason).catch(() => {}); // The caller gets the reason of the signal.
  signal.throwIfAborted();
  if (request.integrity !== "") throw unsupported("the option integrity of fetch");
  if (!["about:client", ""].includes(request.referrer)) throw unsupported("the option referrer of fetch");
  let address = locate(request.url);
  if (address.protocol === "data:") return dataOf(address.href);
  if (address.protocol === "blob:") throw unsupported("a blob: address in fetch");
  if (!clients[address.protocol]) throw failed("unknown scheme");
  let {method} = request;
  let bytes = request.body && await new Promise((resolve, reject) => {
    const stop = () => reject(signal.reason);
    signal.addEventListener("abort", stop, {once: true});
    readAll(request.body.stream, signal).then(resolve, error => reject(failed(error))).finally(() => signal.removeEventListener("abort", stop));
  });
  signal.throwIfAborted(); // Nobody listens between two steps.
  const headers = new Headers(request.headers);
  let type = "basic";
  for (let hops = 0; ; hops++) {
    const answer = await send(address, {...request, method}, headers, bytes);
    signal.throwIfAborted();
    const {status, statusText} = answer;
    const location = answer.headers.get("location");
    if (redirects.includes(status) && redirect === "error") throw failed("unexpected redirect");
    if (!redirects.includes(status) || redirect === "manual" || location === null) {
      const state = {type, url: address.href, redirected: hops > 0, headers: answer.headers};
      if (type === "opaque") return make(Response, {...state, status: 0, statusText: ""});
      const body = bodiless.includes(status) || method === "HEAD" ? undefined : {stream: received(answer, signal)};
      return make(Response, {...state, status, statusText, body});
    }
    let next;
    try {
      next = locate(readable(location), address.href);
    } catch (error) {
      throw failed(error);
    }
    if (!clients[next.protocol]) throw failed("URL scheme must be a HTTP(S) scheme");
    if (hops === 20) throw failed("redirect count exceeded");
    if (next.secret && request.mode === "cors") throw failed('cross origin not allowed for request mode "cors"');
    if (status !== 303 && request.body && bytes && !request.body.kept) throw failed("");
    if (status === 303 && !["GET", "HEAD"].includes(method) || status < 303 && method === "POST") {
      [method, bytes] = ["GET", undefined];
      for (const name of ["encoding", "language", "location", "type", "length"]) headers.delete(`content-${name}`);
    }
    if (next.origin !== address.origin) {
      if (request.mode === "same-origin") throw failed('request mode cannot be "same-origin"');
      type = request.mode === "no-cors" ? "opaque" : "cors";
      for (const name of ["authorization", "proxy-authorization", "cookie"]) headers.delete(name);
    }
    address = next;
  }
};

for (const Class of [Headers, FormData, Response, Request]) {
  for (const name of Object.getOwnPropertyNames(Class.prototype)) if (name !== "constructor") Object.defineProperty(Class.prototype, name, {enumerable: true});
  Object.defineProperty(Class.prototype, Symbol.toStringTag, {value: Class.name, configurable: true});
  set(globalThis, Class.name, Class);
}
set(globalThis, "fetch", fetch);
