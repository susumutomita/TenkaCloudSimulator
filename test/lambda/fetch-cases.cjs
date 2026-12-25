// Observations of the Fetch API and of ReadableStream, as values that JSON can
// carry. node-fetch.test.mjs compares those of Node.js with those of the layer.
// The file needs nothing else, so that a Lambda function can also run it.
"use strict";

const http = require("node:http");
const zlib = require("node:zlib");
const {Readable, Writable, ...questions} = require("node:stream");

const address = "https://x.example/p?q=1";
const post = (body, headers, more) => new Request(address, {method: "POST", body, headers, ...more});
const bytes = text => new TextEncoder().encode(text);
const plain = chunk => ArrayBuffer.isView(chunk) ? Buffer.from(chunk).toString() : chunk;
const pause = () => new Promise(resolve => setTimeout(resolve, 5));
const failure = error => ["ERR", error?.name ?? String(error), ...(typeof error?.code === "string" ? [error.code] : [])].join(" ");
const outcome = async run => {
  try {
    return (await run()) ?? "nothing";
  } catch (error) {
    return failure(error);
  }
};
const outcomes = async (...runs) => {
  const list = [];
  for (const run of runs) list.push(await outcome(run));
  return list;
};
// A stream of the chunks that ends, or fails with the error.
const stream = (chunks, error) => new ReadableStream({
  start(controller) {
    for (const chunk of chunks) controller.enqueue(chunk);
    if (error) controller.error(error);
    else controller.close();
  },
});
const collect = async source => {
  const list = [];
  for await (const chunk of source) list.push(plain(chunk));
  return list;
};
// What both branches of a source see that enqueues and fails in one turn.
const lastChunk = async split => {
  const read = async branch => {
    const seen = [];
    seen.push(await outcome(async () => { for await (const chunk of branch) seen.push(plain(chunk)); }));
    return seen;
  };
  let controller;
  const late = split(new ReadableStream({start(one) { controller = one; }})).map(read);
  await pause();
  controller.enqueue(bytes("a"));
  controller.error(new RangeError("broken"));
  const early = split(new ReadableStream({async pull(one) {
    one.enqueue(bytes("b"));
    throw new RangeError("broken");
  }}, {highWaterMark: 0})).map(read);
  return Promise.all([...late, ...early]);
};
const form = (...entries) => {
  const result = new FormData();
  for (const entry of entries) result.append(...entry);
  return result;
};
const listed = async data => Promise.all([...data].map(async ([name, value]) => typeof value === "string" ? [name, value] : [name, value.constructor.name, value.name, value.type, await value.text()]));
const multipart = (...lines) => post(lines.join("\r\n"), {"content-type": "multipart/form-data; boundary=B"}).formData().then(listed);
const file = 'Content-Disposition: form-data; name="f"; filename="x.txt"';
const field = 'Content-Disposition: form-data; name="a"';

const headers = {
  "Headers sort and join their entries": () => [...new Headers([["b", "1"], ["A", "2"], ["a", "3"]])],
  "Headers keep cookies apart": () => {
    const list = new Headers({"x-a": "1"});
    list.append("Set-Cookie", "a=1");
    list.append("set-cookie", "b=2");
    return [list.getSetCookie(), list.get("set-cookie"), [...list], new Response("", {headers: list}).headers.getSetCookie(), new Headers(list).getSetCookie()];
  },
  "Headers join request cookies with a semicolon": () => new Headers([["cookie", "a=1"], ["cookie", "b=2"]]).get("cookie"),
  "Headers replace all values with set": () => {
    const list = new Headers([["set-cookie", "a=1"], ["set-cookie", "b=2"], ["a", "1"], ["a", "2"]]);
    list.set("Set-Cookie", "c=3");
    list.set("A", " 4 ");
    return [...list];
  },
  "Headers delete an entry": () => {
    const list = new Headers({a: "1", b: "2"});
    list.delete("A");
    list.delete("none");
    return [list.has("a"), list.get("a"), list.has("B"), [...list]];
  },
  "Headers that change during an iteration": () => {
    const list = new Headers({a: "1", b: "2", c: "3", d: "4"});
    const seen = [];
    for (const [name] of list) {
      seen.push(name);
      if (name === "a") list.delete("a");
      if (name === "c") list.append("e", "5");
    }
    return seen;
  },
  "Headers refuse wrong names": () => outcomes(...["a b", "", "é", "a:b", "a\n"].flatMap(name => [() => new Headers({[name]: "1"}), () => new Headers().get(name), () => new Headers().has(name), () => new Headers().delete(name), () => new Headers().set(name, "1")])),
  "Headers refuse wrong values": () => outcomes(...["1\n2", "a\0", "\r\n a\r b", "日本", Symbol("a")].flatMap(value => [() => new Headers({a: value}), () => new Headers().append("a", value), () => new Headers().set("a", value)])),
  "Headers trim values": () => [" 1 ", "\t1\r\n", "\n", "a  b"].map(value => new Headers({a: value}).get("a")),
  "Headers turn values into text": () => ["é", 1, null, undefined, ["a", "b"], new String("s")].map(value => new Headers({a: value}).get("a")),
  "Headers from iterables": () => [new Map([["a", "1"]]), new URLSearchParams("a=1&b=2"), new Headers({a: "1"}).entries(), new Set([["a", new String("1")]]), [new Set(["a", "1"])]].map(source => [...new Headers(source)]),
  "Headers from an object take its own names": () => [...new Headers(Object.assign(Object.create({x: "1"}), {a: "1", B: "2"}))],
  "Headers refuse other sources": () => outcomes(...[null, 1, "a", [["a"]], [["a", "1", "2"]], ["ab"], [1], {[Symbol("a")]: "1"}].map(source => () => [...new Headers(source)])),
  "Headers list names, values and entries": () => {
    const list = new Headers({b: "1", a: "2"});
    const seen = [];
    list.forEach(function (value, name, owner) { seen.push([value, name, owner === list, this.bound]); }, {bound: 1});
    return [[...list.keys()], [...list.values()], [...list.entries()], [...new Headers()], seen, typeof list.entries().next, list.entries()[Symbol.iterator] !== undefined];
  },
  "Headers methods without their object": () => outcome(() => Headers.prototype.get.call({}, "a")).then(text => text.startsWith("ERR TypeError")),
  "Headers and FormData refuse a visitor that is no function": () => outcomes(() => new Headers({a: "1"}).forEach("x"), () => new Headers().forEach(), () => new FormData().forEach({})),
  "Headers refuse empty text": () => outcome(() => new Headers("")),
};

const responses = {
  "loops see the names of an object": () => [new Response(), new Request(address), new Headers(), new FormData(), new ReadableStream(), new ReadableStream().getReader()].map(object => {
    const names = [];
    for (const name in object) names.push(name);
    return names.filter(name => !["attribute", "textStream"].includes(name)).sort();
  }),
  "Response defaults": () => ["status", "statusText", "ok", "type", "url", "redirected", "bodyUsed"].map(name => new Response("a")[name]),
  "Response status range": () => outcomes(...[199, 200, 599, 600, 101, "201", "x", 204.5].map(status => () => new Response(null, {status}).status)),
  "Response ok range": () => [200, 299, 300, 404].map(status => new Response(null, {status}).ok),
  "Response refuses a body without content": () => outcomes(...[204, 205, 304, 200].flatMap(status => [() => new Response("", {status}).status, () => new Response(null, {status}).status])),
  "Response status text": () => outcomes(...["Fine é", "\n", "a\tb", "日本", 1].map(statusText => () => new Response("", {statusText}).statusText)),
  "Response init": () => outcomes(...[null, undefined, 1, "a", [], {status: undefined, statusText: undefined, headers: undefined}].map(init => () => new Response("a", init).status)),
  "Response from the parts of another": async () => {
    const first = new Response("hello", {status: 201, statusText: "Made", headers: {a: "1"}});
    const second = new Response(first.body, first);
    const text = await second.text();
    return [second.status, second.statusText, second.headers.get("a"), second.headers.get("content-type"), text, first.bodyUsed, second.bodyUsed];
  },
  "Response has its own headers": () => {
    const given = new Headers({a: "1"});
    const response = new Response("", {headers: given});
    given.set("a", "2");
    return [response.headers === response.headers, response.headers.get("a"), response.headers instanceof Headers];
  },
  "Response properties are read only": () => outcomes(...["status", "body", "headers", "bodyUsed", "url"].map(name => () => { new Response("a")[name] = 3; })),
  "Response.json": async () => {
    const [plainJson, typed] = [Response.json({a: 1}, {status: 201}), Response.json([undefined], {headers: {"content-type": "a/b"}})];
    return [plainJson.status, plainJson.headers.get("content-type"), await plainJson.text(), typed.headers.get("content-type"), await typed.text()];
  },
  "Response.json refuses": () => outcomes(() => Response.json(undefined), () => Response.json(1n), () => Response.json(Symbol("a")), () => Response.json({}, {status: 204}), () => Response.json({}, {status: 600})),
  "Response.redirect": () => outcomes(...[["https://x.example/n é"], ["https://u é:p@x.example/n"], ["https://x.example/n", 303], ["https://x.example/n", 200], ["/n"], [new URL(address), 308]].map(input => () => {
    const response = Response.redirect(...input);
    return [response.status, response.headers.get("location"), response.body, response.type];
  })),
  "Response.error": () => {
    const response = Response.error();
    return [response.type, response.status, response.ok, response.statusText, response.body, [...response.headers]];
  },
  "Response headers that cannot change": () => outcomes(...["append", "set", "delete"].flatMap(name => [Response.error(), Response.redirect(address), Response.redirect(address).clone(), Response.json(1)].map(response => () => response.headers[name]("a", "1")))),
  "names of the classes": () => [new Response(""), new Request(address), new Headers(), new FormData(), new ReadableStream(), new ReadableStream().getReader(), Response, Request].map(value => [Object.prototype.toString.call(value), value.name]),
  "no own properties": () => [new Response(""), new Request(address), new Headers({a: "1"}), new ReadableStream()].map(value => [Object.keys(value).length, JSON.stringify(value)]),
  "a method without its object": () => outcomes(() => Response.prototype.text.call({}), () => Response.prototype.body, () => Request.prototype.url, () => ReadableStream.prototype.locked, () => Object.create(ReadableStream.prototype).locked, () => ReadableStream.prototype.tee.call(watched([])[1]), () => Response.prototype.clone.call({}), () => Reflect.apply(Request.prototype.text, new Response("a"), [])),
  "subclasses": async () => {
    class Page extends Response { get mine() { return this.status + 1; } }
    class Call extends Request {}
    const page = new Page("a", {status: 201});
    return [page.mine, page instanceof Response, await page.text(), await new Call(address, {method: "POST", body: "b"}).text(), new Request(new Call(address)).url, page.clone === Response.prototype.clone];
  },
};

const contents = {
  "text of a body": () => outcomes(...["a<b>é", new String("st"), {toString: () => "obj"}, {a: 1}, [1, 2], 12, true, new URLSearchParams({a: "b c&"}), new Uint8Array([65, 66]), new DataView(bytes("ABC").buffer, 1), new Uint16Array([0x4241]), bytes("ab").buffer,
    Buffer.from("buf"), new Blob(["xy"]), null, undefined, "", Symbol("a")].flatMap(body => [() => new Response(body).text(), () => new Response(body).body === null, () => post(body).text()])),
  "Content-Type of a body": () => ["a", new String("a"), 1, new URLSearchParams("a=1"), new Uint8Array(1), new Blob(["a"]), new Blob(["a"], {type: "Text/X"}), stream([]), null, ""].flatMap(body => [new Response(body).headers.get("content-type"), body === null || body instanceof ReadableStream ? "" : post(body).headers.get("content-type")]),
  "Content-Type that code gives": () => [post("a", {"Content-Type": "x/y"}), new Response("a", {headers: {"content-type": "x/y"}}), new Response(new Blob(["a"], {type: "a/b"}), {headers: {"content-type": ""}})].map(({headers}) => headers.get("content-type")),
  "a body is a copy of the bytes": async () => {
    const source = new Uint8Array([65, 66]);
    const response = new Response(source);
    source[0] = 90;
    return response.text();
  },
  "a body is read once": async () => {
    const response = new Response("a");
    const before = response.bodyUsed;
    const first = await response.text();
    return [before, first, response.bodyUsed, response.body.locked, ...await outcomes(...["text", "json", "bytes", "arrayBuffer", "blob", "formData", "clone"].map(name => () => response[name]()), () => new Response(response.body), () => response.body.getReader().read())];
  },
  "a body counts as used at once": () => {
    const response = new Response("a");
    response.text();
    return response.bodyUsed;
  },
  "no body can be read again": async () => {
    const response = new Response(null);
    return [await response.text(), await response.text(), (await response.bytes()).length, response.bodyUsed, await response.clone().text(), ...await outcomes(() => response.json(), () => response.formData())];
  },
  "json of a body": () => outcomes(...['{"a":1}', "{", "", "\ufeff{}", "\ufeff\ufeff{}", "1"].map(text => () => new Response(text).json())),
  "text drops one byte order mark": async () => [(await new Response("\ufeffa").text()).length, (await new Response("\ufeff\ufeffa").text()).length],
  "text of bytes that are no UTF-8": () => Promise.all([[0xff, 65], [0xe3, 0x81], [0xe3, 0x81, 65], [0xf0, 0x9f, 0x98]].map(list => new Response(new Uint8Array(list)).text())),
  "a body as bytes": async () => {
    const [buffer, view, empty] = [await new Response("ab").arrayBuffer(), await new Response("ab").bytes(), await new Response("").arrayBuffer()];
    return [buffer instanceof ArrayBuffer, buffer.byteLength, view.constructor.name, view.length, view.buffer.byteLength, empty.byteLength];
  },
  "a body as a blob": () => Promise.all(["X/Y", "text/plain; Charset=UTF-8", 'a/b;c="d e";c=f', "a/b, c/d", "a/b, wrong", "a/b, c/(d", "a/b, , ", "wrong", "", "a/b;x"].map(async type => {
    const blob = await new Response("ab", {headers: {"content-type": type}}).blob();
    return [blob instanceof Blob, blob.size, blob.type];
  })),
  "the stream of a body": async () => {
    const {body} = new Response("aé");
    const reader = body.getReader();
    const [first, second] = [await reader.read(), await reader.read()];
    return [body instanceof ReadableStream, first.value.constructor.name, plain(first.value), first.done, second, body.locked];
  },
  "the stream of a body, every chunk": async () => [await collect(new Response("ab").body), await collect(new Response("").body), await collect(new Response(new Blob(["xy"])).body), await collect(new Blob(["z"]).stream()), await collect(new Blob([]).stream())],
  "a body with a reader": async () => {
    const response = new Response("a");
    const same = response.body === response.body;
    const reader = response.body.getReader();
    const before = [same, response.bodyUsed, await outcome(() => response.text()), await outcome(() => response.clone()), await outcome(() => new Response(response.body))];
    await reader.read();
    reader.releaseLock();
    return [...before, response.bodyUsed, response.body.locked, await outcome(() => response.text())];
  },
  "a body that a reader gave back": async () => {
    const response = new Response("a");
    response.body.getReader().releaseLock();
    return [response.bodyUsed, await response.text()];
  },
  "a cancelled body": async () => {
    const response = new Response("a");
    await response.body.cancel();
    return [response.bodyUsed, response.body.locked, await outcome(() => response.text())];
  },
  "a stream as a body": async () => {
    const source = stream([bytes("a"), Buffer.from("b")]);
    const response = new Response(source);
    return [response.body === source, await response.text(), source.locked, await outcome(() => new Response(source))];
  },
  "a stream with chunks that are no bytes": () => outcomes(...["a", 1, null, new ArrayBuffer(1), new Uint16Array(1)].map(chunk => () => new Response(stream([chunk])).text())),
  "a stream that fails as a body": async () => {
    const wrong = new RangeError("broken");
    const response = new Response(stream([bytes("a")], wrong));
    const first = await response.text().catch(error => error === wrong);
    return [first, response.bodyUsed, await outcome(() => response.text())];
  },
  "an iterable as a body": () => outcomes(...[["a", Buffer.from("b"), bytes("c")], []].map(list => () => new Response((async function* () { yield* list; })()).text())),
  "a Node.js stream that somebody has read as a body": async () => {
    const ways = {
      none: () => {},
      seen: readable => readable.once("readable", () => {}),
      part: readable => new Promise(resolve => readable.once("data", () => resolve(readable.pause()))),
      all: readable => readable.resume(),
      destroyed: readable => readable.destroy(),
    };
    const make = async way => {
      const readable = Readable.from([Buffer.from("a"), Buffer.from("b")]);
      await way(readable);
      await pause();
      return readable;
    };
    return Promise.all(Object.values(ways).map(async way => {
      const [one, two] = [await make(way), await make(way)];
      return outcomes(() => new Response(one).text(), () => post(two, {}, {duplex: "half"}).text());
    }));
  },
  "an iterable with empty text as a body": async () => new Response((async function* () { yield* ["", "d"]; })()).text(),
  "an iterable with a number as a body": () => outcome(() => new Response((async function* () { yield 1; })()).text()).then(text => text.startsWith("ERR TypeError")),
  "a Node.js stream as a body": async () => [await new Response(Readable.from([Buffer.from("a"), Buffer.from("b")])).text(), new Response(Readable.from([])).headers.get("content-type")],
  "clones have the same body": async () => {
    const response = new Response("a", {status: 201, statusText: "Made", headers: {a: "1"}});
    const copy = response.clone();
    copy.headers.set("a", "2");
    return [copy.status, copy.statusText, response.headers.get("a"), copy.type, await copy.text(), response.bodyUsed, await response.text(), copy.bodyUsed, new Response(null).clone().body];
  },
  "clones of a stream": async () => {
    const response = new Response(stream([bytes("a"), bytes("b")]));
    const copies = [response.clone(), response.clone(), response];
    return Promise.all(copies.map(copy => copy.text()));
  },
  "clones of a stream that fails": async () => {
    const response = new Response(stream([], new RangeError("broken")));
    const copy = response.clone();
    return outcomes(() => copy.text(), () => response.text());
  },
};

const forms = {
  "FormData holds text and files": async () => {
    const data = form(["a", 1], ["a", null], ["b", new Blob(["x"], {type: "t/x"})], ["c", new Blob(["y"]), "n.txt"], ["d", new File(["z"], "own.txt", {type: "t/z"})], ["e", new File(["z"], "own.txt"), "new.txt"]);
    return [await listed(data), data.get("a"), data.getAll("a"), data.get("none"), data.getAll("none"), data.has("a"), data.has("none"), [...data.keys()], [...data.values()].length];
  },
  "FormData changes": async () => {
    const data = form(["a", "1"], ["b", "2"], ["a", "3"], ["c", "4"]);
    data.set("a", "5");
    data.set("d", new Blob(["x"]), "x.txt");
    data.delete("c");
    const seen = [];
    data.forEach((value, name, owner) => seen.push([name, owner === data]));
    const before = await listed(data);
    for (const [name] of data) data.delete(name);
    return [before, seen, [...data.keys()]];
  },
  "FormData refuses": () => outcomes(() => form(["a"]), () => form(["a", "text", "name.txt"]), () => new FormData({}), () => new FormData(undefined)),
  "FormData as a body": async () => {
    const data = form(["a", "1\n2"], ['q"\n', "é"], ["f", new Blob(["hi"], {type: "text/z"}), 'n".txt'], ["g", new Blob(["yo"])]);
    const request = post(data);
    const type = request.headers.get("content-type");
    const [, boundary] = /^multipart\/form-data; boundary=(.+)$/.exec(type);
    return (await request.text()).replaceAll(boundary, "B");
  },
  "FormData round trip": async () => listed(await post(form(["a", "1\n2"], ['q"\n', "é"], ["f", new Blob(["h\0\r\n"], {type: "text/z"}), 'n".txt'], ["g", new Blob([new Uint8Array([255, 0, 13, 10, 45, 45])])], ["", ""])).formData()),
  "FormData without entries": async () => {
    const request = post(new FormData());
    const text = await request.clone().text();
    return [/^--[^\r\n]+--\r\n$/.test(text), await outcome(async () => listed(await request.formData()))];
  },
  "formData of url encoded text": () => outcomes(...["a=1&b=%20x+y&a=2", "", "a&=b&&c=", "%E3%81%82=%zz%", "a=b=c", "\ufeffa=1", "%FF=1"].map(text => async () => [...await post(text, {"content-type": "application/x-www-form-urlencoded; charset=utf-8"}).formData()])),
  "formData of parameters": async () => [...await post(new URLSearchParams([["a", "b c"], ["é", "&="]])).formData()],
  "formData of multipart text": () => outcomes(
    () => multipart("--B", field, "", "1", "--B", file, "Content-Type: text/plain", "", "hi", "--B--", ""),
    () => multipart("--B", file, "", "no type", "--B--"),
    () => multipart("--B", field, "Content-Transfer-Encoding: base64", "", "aGk=", "--B--"),
    () => multipart("--B", field, "", "a\r\nb", "--B--"),
    () => multipart("--B", `${field}; filename=""`, "", "", "--B--")),
  "formData of multipart text with a wrong frame": () => outcomes(
    () => multipart("xx--"), () => multipart("xxx--"), () => multipart(`--Bxx${field}`, "", "1", "--B--"), () => multipart("--Bx", field, "", "1", "--B--"), () => multipart("--B", "broken", field, "", "1", "--B--"), () => multipart("--B", "bro/ken: 1", field, "", "1", "--B--"),
    () => multipart("0123----B", field, "", "1"), () => post("--undefined--", {"content-type": "multipart/form-data"}).formData()),
  "a File without a name in a form": async () => {
    const text = await new Response(form(["a", new File(["x"], "")])).text();
    return text.split("\r\n").slice(1, -2);
  },
  "formData of unusual multipart text": () => outcomes(
    () => multipart("before", "--B", "content-disposition: form-data; name=a", "X-Other: 1", "", "", "--B--"),
    () => multipart("--B", 'Content-Disposition: form-data; filename="%22%0D%0A.txt"; name="a%0D%0Ab%22"', "", "x", "--B--"),
    () => multipart("--B", `${field}; filename*=UTF-8''%E3%81%82.txt; filename="b"`, "", "x", "--B--"),
    () => multipart("--B", `${field}; filename="b"; filename*=UTF-8''c`, "", "x", "--B--"),
    () => multipart("--B", `${field}; filename*=latin1''c`, "", "x", "--B--"),
    () => multipart("--B", field, "", "\ufeffa", "--B--")),
  "formData of wrong multipart text": () => outcomes(
    () => multipart(""), () => multipart("--B"), () => multipart("--B", field, "", "1"), () => multipart("--B", field, "1", "--B--"), () => multipart("--B", "X: 1", "", "1", "--B--"),
    () => multipart("--B", 'Content-Disposition: attachment; name="a"', "", "1", "--B--"), () => multipart("--B", 'Content-Disposition: form-data; filename="a"', "", "1", "--B--"), () => multipart("--C", field, "", "1", "--C--"), () => multipart("--B--")),
  "formData of other types": () => outcomes(...["text/plain", "multipart/form-data", "multipart/mixed; boundary=B", ""].map(type => () => post("--B--", {"content-type": type}).formData()), () => new Response(new Uint8Array(1)).formData()),
  "formData with a quoted boundary": async () => listed(await post(`--a b\r\n${field}\r\n\r\n1\r\n--a b--`, {"content-type": 'Multipart/Form-Data; x=y; Boundary="a b"'}).formData()),
};

const requests = {
  "Request defaults": () => ["method", "url", "redirect", "credentials", "mode", "cache", "referrer", "referrerPolicy", "integrity", "keepalive", "duplex", "destination", "bodyUsed", "isHistoryNavigation", "isReloadNavigation", "body"].map(name => new Request(address)[name]),
  "Request options": () => {
    const options = {redirect: "manual", credentials: "omit", mode: "no-cors", cache: "no-store", referrer: "", referrerPolicy: "origin", integrity: "sha256-x", keepalive: 1, duplex: "half"};
    const request = new Request(address, options);
    const {referrer, referrerPolicy, ...kept} = options;
    return [Object.keys(options).map(name => request[name]), Object.keys(options).map(name => request.clone()[name]), Object.keys(kept).map(name => new Request(request)[name]), Object.keys(kept).map(name => new Request(request, {redirect: "error"})[name])];
  },
  "Request with only-if-cached": () => {
    const cache = "only-if-cached", request = new Request(address, {cache, mode: "same-origin"});
    return outcomes(...[undefined, "cors", "no-cors"].map(mode => () => new Request(address, {cache, mode})), () => new Request(request, {mode: "cors"}), () => new Request(request).cache, () => request.clone().cache, () => new Request(request, {cache: "default", mode: "cors"}).cache);
  },
  "Request copies have the usual referrer": () => {
    const {referrer, referrerPolicy} = new Request(new Request(address, {referrer: "", referrerPolicy: "origin"}));
    return [referrer, referrerPolicy];
  },
  "Request refuses options": () => outcomes(...[{redirect: "x"}, {credentials: "x"}, {mode: "x"}, {mode: "navigate"}, {cache: "x"}, {cache: "only-if-cached"}, {referrerPolicy: "x"}, {duplex: "full"}, {signal: 1}, {signal: {}}, {window: 1}, {headers: 1}, {method: "a b"}, {method: "CONNECT"}, {method: "trace"}, {method: ""}, {referrer: "/x"}]
    .map(init => () => new Request(address, init).method)),
  "Request init": () => outcomes(...[null, undefined, 1, "a", {redirect: undefined, method: undefined, body: undefined, signal: undefined, headers: undefined}].map(init => () => new Request(address, init).method)),
  "Request methods": () => ["get", "post", "Put", "delete", "head", "options", "patch", "PATCH", "purge"].map(method => new Request(address, {method}).method),
  "Request without CORS has a simple method": async () => {
    const mode = "no-cors", hidden = new Request(address, {mode});
    const inits = ["get", "HEAD", "post", "put", "DELETE", "options", "patch", "PURGE"].map(method => ({mode, method}));
    return Promise.all([
      ...[...inits, {mode, method: "PUT", headers: {"a b": "1"}}].map(init => reason(() => new Request(address, init).method)), reason(() => new Request(new Request(address, {method: "PUT"}), {mode})),
      ...[{method: "PUT"}, {method: "PUT", mode: "cors"}].map(init => reason(() => { const {mode, method} = new Request(hidden, init); return [mode, method]; })),
      ...["PUT", "POST"].map(method => reason(async () => (await fetch("data:,x", {mode, method})).text())),
    ]);
  },
  "Request addresses": () => outcomes(...[new URL(address), new String(address), "HTTPS://X.example/a b#c", {toString: () => address}, "/p", "", "https://u:p@x.example/", "https://u@x.example/", "mailto:a@b"].map(input => () => new Request(input).url)),
  "Request with an address that is wrong": () => {
    try {
      return new Request("/p").url;
    } catch (error) {
      return [failure(error), error.message, failure(error.cause)];
    }
  },
  "Request without a body refuses one": () => outcomes(() => new Request(address, {body: "a"}), () => new Request(address, {method: "HEAD", body: ""}), () => new Request(address, {body: null}).method, () => new Request(post("a"), {method: "GET"})),
  "Request takes over a body that fails and nobody reads": async () => {
    const source = post(new ReadableStream({pull(controller) { controller.error(new RangeError("broken")); }}), {}, {duplex: "half"});
    const request = new Request(source);
    await pause();
    return [source.bodyUsed, request.bodyUsed];
  },
  "Request takes over another": async () => {
    const first = post("ab", {a: "1"});
    const second = new Request(first);
    return [first.bodyUsed, second.bodyUsed, second.method, second.headers.get("a"), second.headers.get("content-type"), second.url === first.url, await second.text(), await outcome(() => first.text()), await outcome(() => new Request(first)), new Request(first, {body: "new"}).url === address];
  },
  "Request changes another": async () => {
    const first = post("ab", {a: "1"});
    const second = new Request(first, {headers: {b: "2"}, method: "put"});
    const third = new Request(second, {body: "cd"});
    return [second.method, [...second.headers], [...third.headers], await third.text(), second.bodyUsed, await second.text()];
  },
  "Request from one with a stream": async () => {
    const first = post(stream([bytes("a"), bytes("b")]), {}, {duplex: "half"});
    return new Request(first).text();
  },
  "Request with a stream needs duplex": () => outcomes(() => post(stream([bytes("a")])).text(), () => post(stream([bytes("a")]), {}, {duplex: "half"}).text(), () => post(stream([]), {}, {duplex: "half", keepalive: true}).text(), () => post((async function* () { yield "a"; })(), {}, {duplex: "half"}).text()),
  "Request.clone": async () => {
    const first = post("ab", {a: "1"});
    const second = first.clone();
    second.headers.set("a", "2");
    return [first.headers.get("a"), second.method, second.url, await second.text(), await first.text(), await outcome(() => first.clone())];
  },
  "Request always has a signal": () => {
    const {signal} = new Request(address);
    return [signal instanceof AbortSignal, signal.aborted, new Request(address, {signal: null}).signal.aborted];
  },
  "Request signal follows the given one": () => {
    const controller = new AbortController();
    const request = new Request(address, {signal: controller.signal});
    const [copy, clone, other] = [new Request(request), request.clone(), new Request(request, {signal: null})];
    const seen = [];
    request.signal.addEventListener("abort", () => seen.push("event"));
    controller.abort("why");
    return [request.signal === controller.signal, clone.signal === request.signal, seen, ...[request, copy, clone, other].map(({signal}) => [signal.aborted, signal.reason ?? "none"])];
  },
  "Request with an aborted signal": () => failure(new Request(address, {signal: AbortSignal.abort()}).signal.reason),
};

// Records what a source sees, and gives the controller away.
const watched = (events, more = {}, strategy) => {
  let controller;
  const source = {
    start(given) {
      controller = given;
      events.push(["start", given.desiredSize]);
    },
    pull(given) { events.push(["pull", given.desiredSize]); },
    cancel(reason) { events.push(["cancel", reason ?? "none"]); },
    ...more,
  };
  return [new ReadableStream(source, strategy), controller];
};
const counter = (limit, log = [], strategy) => {
  let count = 0;
  return new ReadableStream({
    pull(controller) {
      log.push(`pull ${++count}`);
      if (count > limit) controller.close();
      else controller.enqueue(count);
    },
    cancel(reason) { log.push(`cancel ${reason}`); },
  }, strategy);
};

const streams = {
  "a stream reads chunks and the end": async () => {
    const reader = stream([1, "b"]).getReader();
    return [await reader.read(), await reader.read(), await reader.read(), await reader.read(), await reader.closed ?? "closed"];
  },
  "a stream is locked by its reader": async () => {
    const source = stream([1]);
    const before = source.locked;
    const reader = source.getReader();
    const during = [source.locked, ...await outcomes(() => source.getReader(), () => source.cancel(), () => source.tee(), () => source[Symbol.asyncIterator](), () => new ReadableStreamDefaultReader(source))];
    reader.releaseLock();
    reader.releaseLock();
    return [before, ...during, source.locked, ...await outcomes(() => reader.read(), () => reader.cancel(), () => reader.closed, () => source.getReader().read())];
  },
  "a reader of its own class": async () => {
    const source = stream([1]);
    const reader = new ReadableStreamDefaultReader(source);
    return [source.locked, await reader.read(), reader instanceof ReadableStreamDefaultReader, ...await outcomes(() => new ReadableStreamDefaultReader(), () => new ReadableStreamDefaultReader({}), () => new ReadableStreamDefaultReader(watched([])[1]), () => new ReadableStreamDefaultController())];
  },
  "release with a read that waits": async () => {
    const [source, controller] = watched([]);
    const reader = source.getReader();
    const [read, closed] = [outcome(() => reader.read()), outcome(() => reader.closed)];
    reader.releaseLock();
    const second = source.getReader();
    controller.enqueue("kept");
    return [await read, await closed, await second.read()];
  },
  "reads that wait get chunks in order": async () => {
    const [source, controller] = watched([]);
    const reader = source.getReader();
    const reads = [reader.read(), reader.read(), reader.read()];
    controller.enqueue(1);
    controller.enqueue(2);
    controller.close();
    return Promise.all(reads);
  },
  "a source is asked up to the high water mark": async () => {
    const results = [];
    for (const strategy of [undefined, {highWaterMark: 0}, {highWaterMark: 3}, {highWaterMark: 5, size: chunk => chunk}]) {
      const log = [];
      const source = counter(9, log, strategy);
      await pause();
      const before = log.length;
      const reader = source.getReader();
      await reader.read();
      await pause();
      results.push([before, log.length]);
    }
    return results;
  },
  "a source sees the room that is left": async () => {
    const events = [];
    const [source, controller] = watched(events, {}, {highWaterMark: 2});
    await pause();
    const sizes = [controller.desiredSize];
    for (const chunk of [1, 2, 3]) {
      controller.enqueue(chunk);
      sizes.push(controller.desiredSize);
    }
    await pause();
    const reader = source.getReader();
    await reader.read();
    await reader.read();
    await pause();
    controller.close();
    sizes.push(controller.desiredSize);
    await reader.read();
    sizes.push(controller.desiredSize);
    return [events, sizes];
  },
  "a source that failed has no room": () => {
    const [, controller] = watched([]);
    controller.error(new Error("x"));
    return [controller.desiredSize];
  },
  "a source that has closed is not asked": async () => {
    const events = [];
    const [source, controller] = watched(events, {}, {highWaterMark: 3});
    controller.enqueue(1);
    controller.close();
    await pause();
    return [events, controller.desiredSize, await collect(source), controller.desiredSize];
  },
  "a source waits for its own pull": async () => {
    const log = [];
    let release;
    const source = new ReadableStream({
      pull(controller) {
        log.push("pull");
        controller.enqueue(log.length);
        return new Promise(resolve => { release = resolve; });
      },
    }, {highWaterMark: 0});
    const reader = source.getReader();
    const reads = [reader.read(), reader.read()];
    await pause();
    const before = log.length;
    release();
    await Promise.all(reads);
    return [before, log.length];
  },
  "a source starts before it is asked": async () => {
    const log = [];
    const source = new ReadableStream({
      async start() { await pause(); log.push("started"); },
      pull(controller) { log.push("pull"); controller.close(); },
    });
    log.push("made");
    await source.getReader().read();
    return log;
  },
  "a source keeps its object": async () => {
    class Source {
      left = 2;
      pull(controller) { this.left-- > 0 ? controller.enqueue(this.left) : controller.close(); }
    }
    return collect(new ReadableStream(new Source()));
  },
  "a source that throws": async () => {
    const wrong = new RangeError("broken");
    const fail = () => { throw wrong; };
    return outcomes(() => new ReadableStream({start: fail}), () => new ReadableStream({start: async () => fail()}).getReader().read(), () => new ReadableStream({pull: fail}).getReader().read(), () => new ReadableStream({pull: async () => fail()}).getReader().closed,
      () => new ReadableStream({cancel: fail}).cancel(), () => new ReadableStream({cancel: async () => fail()}).cancel(), () => new ReadableStream({pull(controller) { controller.enqueue(1); }}, {size: fail}).getReader().read(),
      () => new ReadableStream({start(controller) { controller.enqueue(1); }}, {size: fail}), ...[-1, NaN, Infinity, 0, "2"].map(size => () => {
        const [, controller] = watched([], {}, {highWaterMark: 5, size: () => size});
        controller.enqueue(1);
        return controller.desiredSize;
      }));
  },
  "the questions of node:stream about a web stream": async () => {
    const list = [];
    const ask = one => list.push(["isReadable", "isWritable", "isErrored", "isDisturbed", "isDestroyed"].map(name => questions[name](one)));
    const read = stream(["a", "b"]), reader = read.getReader(), failed = stream(["a"], new Error("x")), cancelled = stream(["a"]), used = post("a");
    ask(read);
    for (let count = 0; count < 3; count++) {
      await reader.read();
      ask(read);
    }
    ask(failed);
    await outcome(() => failed.getReader().read());
    ask(failed);
    ask(cancelled);
    await cancelled.cancel();
    ask(cancelled);
    ask(used.body);
    await used.text();
    ask(used.body);
    return list;
  },
  "a stream that failed": async () => {
    const [source, controller] = watched([]);
    controller.enqueue("lost");
    controller.error(new RangeError("broken"));
    const reader = source.getReader();
    const first = await outcomes(() => reader.read(), () => reader.read(), () => reader.closed, () => reader.cancel(), () => controller.enqueue(1), () => controller.close(), () => controller.error(new Error("later")), () => reader.read());
    reader.releaseLock();
    return [...first, ...await outcomes(() => source.cancel(), () => collect(source), () => source.tee()[0].getReader().read())];
  },
  "a stream that fails with nothing": async () => {
    const [source, controller] = watched([]);
    controller.error();
    return source.getReader().read().then(() => "read", reason => ["failed", reason === undefined]);
  },
  "a stream that is closed": async () => {
    const [source, controller] = watched([]);
    controller.enqueue(1);
    controller.close();
    return [...await outcomes(() => controller.enqueue(2), () => controller.close()), await collect(source), ...await outcomes(() => source.cancel(), () => controller.error(new Error("late")), () => source.getReader().read())];
  },
  "cancel tells the source": async () => {
    const events = [];
    const [source, controller] = watched(events);
    controller.enqueue(1);
    const result = await source.cancel("why");
    const reader = source.getReader();
    return [String(result), events.filter(([name]) => name === "cancel"), await reader.read(), await reader.closed ?? "closed", ...await outcomes(() => controller.enqueue(1), () => source.locked)];
  },
  "cancel reaches the source while its last chunk waits": async () => {
    const reasons = [];
    await new ReadableStream({start(controller) { controller.enqueue("a"); controller.close(); }, cancel(reason) { reasons.push(reason); }}).cancel("why");
    return reasons;
  },
  "cancel ends the reads that wait": async () => {
    const events = [];
    const [source] = watched(events, {}, {highWaterMark: 0});
    const reader = source.getReader();
    const read = reader.read();
    await reader.cancel("enough");
    return [await read, await reader.closed ?? "closed", events, source.locked];
  },
  "tee gives both branches every chunk": async () => {
    const chunk = {a: 1};
    const source = stream([chunk, 2]);
    const [one, two] = source.tee();
    const [first, second] = [one.getReader(), two.getReader()];
    const same = (await first.read()).value === (await second.read()).value;
    return [source.locked, same, await first.read(), await second.read(), await first.read(), await second.read()];
  },
  "tee copies bytes": async () => {
    const [one, two] = new Response("ab").body.tee();
    const [first, second] = [await one.getReader().read(), await two.getReader().read()];
    first.value[0] = 90;
    return [plain(first.value), plain(second.value)];
  },
  "tee asks the source once for both": async () => {
    const log = [];
    const [one, two] = counter(2, log, {highWaterMark: 0}).tee();
    await pause();
    const before = log.length;
    return [before, await collect(one), await collect(two), log];
  },
  "tee cancels when both branches do": async () => {
    const log = [];
    const [one, two] = counter(9, log, {highWaterMark: 0}).tee();
    let settled = false;
    const first = one.cancel("a").then(() => { settled = true; });
    await pause();
    const before = [settled, log.filter(line => line.startsWith("cancel"))];
    const reader = two.getReader();
    const chunk = await reader.read();
    await Promise.all([first, reader.cancel("b")]);
    return [before, chunk, settled, log.filter(line => line.startsWith("cancel"))];
  },
  "a branch that is cancelled waits for the other": async () => {
    const wait = async source => {
      const [one, two] = source.tee();
      let done = false;
      const cancelled = outcome(() => one.cancel()).finally(() => { done = true; });
      await pause();
      return [done, await outcome(() => collect(two)), await cancelled];
    };
    return [await wait(counter(2)), await wait(new ReadableStream({pull(controller) { controller.error(new RangeError("broken")); }}, {highWaterMark: 0}))];
  },
  "a reader that has let go does not matter": async () => {
    const source = stream([1]);
    const first = source.getReader();
    first.releaseLock();
    const second = source.getReader();
    first.releaseLock();
    const locked = source.locked;
    await second.read();
    await second.closed;
    second.releaseLock();
    return [locked, source.locked, await outcome(() => second.closed)];
  },
  "a source that has ended is not cancelled": async () => {
    const events = [];
    const [source, controller] = watched(events);
    await pause();
    controller.close();
    return [await outcome(() => source.cancel()), events];
  },
  "a chunk whose size is wrong breaks the stream": async () => {
    const [source, controller] = watched([], {}, {size: () => -1});
    return outcomes(() => controller.enqueue(1), () => controller.desiredSize, () => collect(source));
  },
  "for await that stops waits for the source": () => outcomes(async () => {
    for await (const chunk of counter(3)) if (chunk === 1) break;
  }, async () => {
    const source = new ReadableStream({pull(controller) { controller.enqueue(1); }, async cancel() {
      await pause();
      throw new RangeError("busy");
    }});
    for await (const chunk of source) if (chunk === 1) break;
  }),
  "tee passes a failure on": async () => {
    const [source, controller] = watched([]);
    const [one, two] = source.tee();
    const reads = [outcome(() => one.getReader().read()), outcome(() => two.getReader().read())];
    controller.error(new RangeError("broken"));
    return Promise.all(reads);
  },
  "tee gives both branches the chunk before a failure": () => lastChunk(source => source.tee()),
  "Response.clone gives both bodies the chunk before a failure": () => lastChunk(source => {
    const response = new Response(source);
    const {body} = response.clone();
    return [response.body, body];
  }),
  "for await reads to the end and lets go": async () => {
    const source = counter(3);
    return [await collect(source), source.locked];
  },
  "for await that stops cancels": async () => {
    const log = [];
    const source = counter(9, log, {highWaterMark: 0});
    for await (const chunk of source) if (chunk === 2) break;
    return [log, source.locked, await source.getReader().read()];
  },
  "for await that keeps the stream": async () => {
    const source = counter(9, [], {highWaterMark: 0});
    for await (const chunk of source.values({preventCancel: true})) if (chunk === 2) break;
    return [source.locked, await source.getReader().read()];
  },
  "for await over a failure": async () => {
    const seen = [];
    const source = new ReadableStream({
      pull(controller) {
        if (seen.length === 0) controller.enqueue(1);
        else controller.error(new RangeError("broken"));
      },
    }, {highWaterMark: 0});
    const result = await outcome(async () => { for await (const chunk of source) seen.push(chunk); });
    return [seen, result, source.locked];
  },
  "an iterator by hand": async () => {
    const source = counter(2);
    const iterator = source.values();
    const locked = source.locked;
    const reads = await Promise.all([iterator.next(), iterator.next(), iterator.next(), iterator.next()]);
    const other = counter(2).values();
    return [locked, reads, await iterator.return("x"), await other.return("early"), await other.next(), iterator[Symbol.asyncIterator]() === iterator, typeof iterator.throw];
  },
  "ReadableStream.from": async () => {
    const log = [];
    const list = (function* () { try { yield 1; yield Promise.resolve(2); yield 3; } finally { log.push("closed"); } })();
    const source = ReadableStream.from(list);
    const reader = source.getReader();
    const reads = [await reader.read(), await reader.read()];
    await reader.cancel("stop");
    return [reads, log, await collect(ReadableStream.from(["a", "b"])), await collect(ReadableStream.from("cd")), await collect(ReadableStream.from(stream([5]))), ...await outcomes(() => ReadableStream.from(1), () => ReadableStream.from(null), () => ReadableStream.from({}),
      () => collect(ReadableStream.from((async function* () { yield 1; throw new RangeError("broken"); })())))];
  },
  "ReadableStream.from waits for the promises of an iterator": async () => {
    const promise = Promise.resolve(1);
    const failed = Promise.reject(new RangeError("broken"));
    failed.catch(() => {});
    const iterable = values => ({[Symbol.asyncIterator]: () => ({next: async () => values.length > 0 ? {value: values.shift(), done: false} : {done: true}})});
    const read = async source => {
      const {value} = await ReadableStream.from(source).getReader().read();
      return value === promise ? "a promise" : value;
    };
    return outcomes(() => read([promise]), () => read(iterable([promise])), () => read(stream([promise])), () => read([failed]), () => read(iterable([failed])));
  },
  "a start that is no function": () => outcome(() => new ReadableStream({start: 1})).then(text => text.startsWith("ERR TypeError")),
  "sources and strategies that are wrong": () => outcomes(() => new ReadableStream(null), () => new ReadableStream(1), () => new ReadableStream({pull: "a"}), () => new ReadableStream({cancel: {}}), () => new ReadableStream({type: "x"}), () => new ReadableStream({}, {highWaterMark: -1}), () => new ReadableStream({}, {highWaterMark: "a"}),
    () => new ReadableStream({}, {highWaterMark: "2"}).locked, () => new ReadableStream({}, {size: 1}), () => new ReadableStream({}, {highWaterMark: Infinity}).locked, () => new ReadableStream({}, null).locked, () => stream([]).getReader({mode: "x"}), () => stream([]).getReader({}).constructor.name, () => new ReadableStream({type: "bytes"}, {size: () => 1})),
  "strategies of the platform": () => {
    const [count, length] = [new CountQueuingStrategy({highWaterMark: 4}), new ByteLengthQueuingStrategy({highWaterMark: 5})];
    const sizes = [count, length].map(strategy => {
      const [, controller] = watched([], {}, strategy);
      controller.enqueue(new Uint8Array(3));
      return [strategy.highWaterMark, strategy.size(new Uint8Array(3)), controller.desiredSize];
    });
    return [sizes];
  },
  "a source of bytes": async () => {
    const events = [];
    const [source, controller] = watched(events, {type: "bytes"});
    const wrong = await outcomes(() => controller.enqueue("a"), () => controller.enqueue(new Uint8Array(0)), () => controller.enqueue());
    const before = controller.desiredSize;
    controller.enqueue(bytes("ab"));
    controller.enqueue(new Uint16Array([0x4443]));
    const after = controller.desiredSize;
    controller.close();
    const reader = source.getReader();
    const chunks = [await reader.read(), await reader.read()].map(({value}) => [value.constructor.name, plain(value)]);
    return [wrong, before, after, chunks, await reader.read(), events];
  },
  "a source of bytes that is asked": async () => {
    let count = 0;
    const source = new ReadableStream({type: "bytes", pull(controller) { count++ < 2 ? controller.enqueue(bytes(`c${count}`)) : controller.close(); }}, {highWaterMark: 0});
    await pause();
    const before = count;
    return [before, await new Response(source).text(), count];
  },
  "Readable.toWeb and Readable.fromWeb": async () => {
    const list = [await collect(Readable.toWeb(Readable.from([Buffer.from("a"), Buffer.from("b")]))), (await collect(Readable.fromWeb(stream([bytes("c"), bytes("d")])))).join("")];
    const chunk = await new Promise((resolve, reject) => Readable.fromWeb(new Response("ef").body).on("data", resolve).on("error", reject));
    const failed = await new Promise(resolve => Readable.fromWeb(new ReadableStream({pull() { throw new RangeError("broken"); }})).on("error", error => resolve(failure(error))).resume());
    return [list, Buffer.isBuffer(chunk), String(chunk), failed];
  },
  "Readable.fromWeb keeps the bytes of every view": async () => {
    const views = [new Uint16Array([0x4443]), new DataView(Uint8Array.of(120, 97, 98, 120).buffer, 1, 2), Uint8Array.of(120, 99, 100).subarray(1)];
    return (await collect(Readable.fromWeb(stream(views)))).join("");
  },
  "Readable.fromWeb with options": async () => {
    const list = [{a: 1}, "b", 2, new Uint16Array([3])];
    const objects = await collect(Readable.fromWeb(stream(list), {objectMode: true}).map(chunk => list.indexOf(chunk)));
    const parts = [bytes("é").subarray(0, 1), bytes("é").subarray(1)];
    const text = await collect(Readable.fromWeb(stream(parts), {encoding: "utf8"}));
    const {readableHighWaterMark, readableObjectMode} = Readable.fromWeb(stream([]), {highWaterMark: 5});
    const controller = new AbortController();
    const stopped = outcome(() => collect(Readable.fromWeb(new ReadableStream(), {signal: controller.signal})));
    controller.abort();
    const source = stream([]);
    const wrong = await outcomes(...[null, 1, [], {objectMode: 1}, {encoding: "x"}].map(options => () => Readable.fromWeb(source, options)));
    return [objects, text, readableHighWaterMark, readableObjectMode, await stopped, wrong, source.locked, await outcome(() => collect(Readable.fromWeb(stream([{a: 1}]))))];
  },
  "Readable.toWeb that is cancelled": async () => {
    const readable = Readable.from([Buffer.from("a"), Buffer.from("b"), Buffer.from("c")]);
    readable.on("error", () => {});
    const web = Readable.toWeb(readable);
    const reader = web.getReader();
    const first = plain((await reader.read()).value);
    await reader.cancel();
    await pause();
    return [first, readable.destroyed, (await reader.read()).done];
  },
  "Readable.toWeb of a source that breaks off": async () => {
    const make = end => {
      const readable = new Readable({read() {}});
      const result = outcome(() => collect(Readable.toWeb(readable)));
      readable.push(Buffer.from("a"));
      setTimeout(() => end(readable), 5);
      return result;
    };
    return [await make(readable => readable.destroy()), await make(readable => readable.destroy(new RangeError("broken"))), await make(readable => readable.push(null))];
  },
  "Readable.toWeb of a source that is over": async () => {
    const make = async (end, options) => {
      const readable = new Readable({read() {}, ...options}).on("error", () => {}).resume();
      end(readable);
      await pause();
      const reader = Readable.toWeb(readable).getReader();
      return Promise.race([Promise.all([reader.read(), reader.closed]), pause().then(() => "waits")]);
    };
    const last = readable => readable.push(null);
    const ended = Readable.from([]).resume();
    await new Promise(resolve => ended.on("close", resolve));
    const [unread, destroyed] = [Readable.toWeb(ended), new Readable({read() {}}).destroy()];
    return [await make(last), await make(last, {autoDestroy: false}), await make(readable => readable.destroy()), await make(readable => readable.destroy(new RangeError("broken"))), await collect(Readable.toWeb(destroyed)), await outcome(() => new Response(unread)), String(await unread.cancel())];
  },
  "Readable.toWeb of other values": () => outcomes(...[stream(["a"]), new Response("a").body, new Writable(), {}, "a", undefined, null].map(value => () => Readable.toWeb(value))),
  "Readable.toWeb that is read late": async () => {
    const readable = new Readable({read() {}});
    const reader = Readable.toWeb(readable).getReader();
    for (const chunk of [Buffer.from("a"), Buffer.from("b"), null]) readable.push(chunk);
    const chunks = [];
    for (let count = 0; count < 3; count++) {
      await pause();
      chunks.push(plain((await reader.read()).value) ?? "end");
    }
    return chunks;
  },
  "Readable.fromWeb tells its source why it stops": async () => {
    const seen = [];
    const make = options => Readable.fromWeb(new ReadableStream({
      pull(controller) { controller.enqueue(bytes("a")); },
      cancel(reason) { seen.push(reason?.message ?? reason); },
    }), options).on("error", () => {});
    const controller = new AbortController();
    make({signal: controller.signal});
    controller.abort();
    await pause();
    make().destroy(new RangeError("why"));
    await pause();
    for await (const chunk of make()) if (chunk.length > 0) break;
    make().destroy();
    await pause();
    return seen;
  },
  "Readable.fromWeb that is destroyed": async () => {
    const log = [];
    const readable = Readable.fromWeb(new ReadableStream({
      pull(controller) { if (log.push("pull") === 1) controller.enqueue(bytes("a")); },
      cancel() { log.push("cancel"); },
    }, {highWaterMark: 0}));
    const first = await new Promise(resolve => readable.once("data", resolve));
    readable.destroy();
    await pause();
    return [String(first), log.at(-1), readable.destroyed];
  },
};

const serve = (request, response) => {
  const chunks = [];
  request.on("data", chunk => chunks.push(chunk));
  request.on("end", () => {
    const {pathname, searchParams} = new URL(`http://server${request.url}`);
    const body = Buffer.concat(chunks);
    const encoded = new Map(Object.entries({gzip: zlib.gzipSync, "X-GZip": zlib.gzipSync, deflate: zlib.deflateSync, raw: zlib.deflateRawSync, br: zlib.brotliCompressSync, "deflate, gzip": text => zlib.gzipSync(zlib.deflateSync(text))}));
    response.setHeader("content-type", "text/plain");
    if (searchParams.has("status")) {
      const [status, location] = [searchParams.get("status"), searchParams.get("to")];
      response.statusCode = Number(status);
      if (location !== null) response.setHeader("location", location);
      response.setHeader("content-encoding", "gzip");
      return response.end(Buffer.from("moved")); // With text, Node.js would write the headers in UTF-8.
    }
    if (pathname === "/encoded") {
      const name = searchParams.get("as");
      response.setHeader("content-encoding", name === "raw" ? "deflate" : name);
      const text = searchParams.get("text");
      const encode = text === null ? encoded.get(name) : text => text;
      if (typeof encode !== "function") throw new Error(`unknown encoding ${name}`);
      return response.end(encode(text ?? "packed text"));
    }
    if (pathname === "/status") {
      response.statusCode = Number(searchParams.get("code"));
      response.setHeader("content-encoding", "gzip");
      return response.end();
    }
    if (pathname === "/slow") return setTimeout(() => response.end("late"), 100);
    response.setHeader("set-cookie", ["a=1", "b=2"]);
    response.setHeader("x-name", "caf\u00e9");
    const {host, connection, ...headers} = request.headers;
    response.end(Buffer.from(JSON.stringify({method: request.method, url: request.url, headers, body: body.toString(), known: `http://${host}` === origin})));
  });
};
let origin;
const told = async (path, init) => {
  const {method, url, headers, body} = await (await fetch(typeof path === "string" ? origin + path : path, init)).json();
  return [method, url, body, headers["content-type"]?.replace(/boundary=.*/, "boundary") ?? "none"];
};
const redirect = (status, to) => `${origin}/redirect?status=${status}${to === undefined ? "" : `&to=${encodeURIComponent(to)}`}`;
const reason = async run => {
  try {
    return (await run()) ?? "nothing";
  } catch (error) {
    return [failure(error), error.message, ...(error.cause ? [error.cause.message] : [])];
  }
};

// Goes to the same origin, to another one, and to another one and back, also
// with credentials in the address.
const crossing = mode => {
  const other = origin.replace("127.0.0.1", "localhost");
  const [own, foreign] = [origin, other].map(address => address.replace("//", "//u:p@"));
  return ["/next", `${other}/next`, redirect(302, `${origin}/next`).replace(origin, other), `${own}/next`, `${foreign}/next`, redirect(302, "/next").replace(origin, own), redirect(302, `${own}/next`).replace(origin, other)].map(to => reason(async () => {
    const response = await fetch(redirect(302, to), {mode});
    const {type, status, statusText, ok, url, redirected, body} = response;
    const [clone, text] = [response.clone().type, await response.text()];
    return [type, clone, status, statusText, ok, url.replace(other.slice(7), "OTHER").replace(origin.slice(7), "OWN"), redirected, body === null, text.length > 0, text.includes("authorization")];
  }));
};

const fetches = {
  "fetch sends its body with a type": async () => [await told("/a?b=1"), await told("/", {method: "POST", body: "é"}), await told("/", {method: "POST", body: new URLSearchParams({a: "b c"})}), await told("/", {method: "PUT", body: new Uint8Array([65])}), await told("/", {method: "POST", body: new Blob(["q"], {type: "a/b"})}),
    await told("/", {method: "POST", body: "x", headers: {"Content-Type": "own/type"}}), await told("/", {method: "POST"}), await told("/", {method: "DELETE"}), await told("/", {method: "PATCH"})],
  "fetch sends a form": async () => {
    const [, , body, type] = await told("/", {method: "POST", body: form(["a", "1"])});
    return [type, body.replaceAll(/-{2,}[^\r\n]*/g, "B")];
  },
  "fetch sends a stream": async () => [await told("/", {method: "POST", body: stream([bytes("a"), bytes("b")]), duplex: "half"}), await told("/", {method: "POST", body: Readable.from([Buffer.from("n")]), duplex: "half"}), await reason(() => fetch(origin, {method: "POST", body: stream([])}))],
  "fetch sends headers": async () => {
    const {headers, known} = await (await fetch(origin, {headers: [["X-A", "1"], ["x-a", "2"], ["Accept", "a/b"], ["Cookie", "c=1"], ["User-Agent", "mine"], ["Host", "x.example"]]})).json();
    const {headers: usual} = await (await fetch(origin)).json();
    return [headers["x-a"], headers.accept, headers.cookie, headers["user-agent"], usual.accept, usual["user-agent"], usual["accept-language"], usual["accept-encoding"], usual["sec-fetch-mode"], known];
  },
  "fetch sends a Request": async () => {
    const request = new Request(origin, {method: "PUT", body: "z", headers: {a: "1"}});
    const first = await told(request);
    return [first, request.bodyUsed, await outcome(() => fetch(request)), await told(new Request(origin, {method: "PUT", body: "z"}), {method: "POST", body: "y"}), await told(new URL(`${origin}/url`)), await told({toString: () => `${origin}/text`})];
  },
  "fetch keeps the Request as it is": async () => {
    const request = new Request(origin);
    await fetch(request);
    return [[...request.headers], request.bodyUsed];
  },
  "fetch returns the answer": async () => {
    const response = await fetch(`${origin}/a b?c#part`);
    const {body} = response;
    return [response.status, response.statusText, response.ok, response.type, response.redirected, response.url.slice(origin.length), response.bodyUsed, response.headers.getSetCookie(), response.headers.get("x-name"), response.headers.has("undefined"), response instanceof Response, body instanceof ReadableStream, JSON.parse(await response.text()).url, response.bodyUsed];
  },
  "fetch returns headers that cannot change": async () => {
    const response = await fetch(origin);
    const fixed = await outcomes(() => response.headers.set("a", "1"), () => response.clone().headers.set("a", "1"));
    const copy = new Response(response.body, response);
    copy.headers.set("x-own", "1");
    return [fixed, copy.headers.get("x-own"), copy.headers.getSetCookie(), copy.status, copy.url, JSON.parse(await copy.text()).method];
  },
  "fetch returns a body once": async () => {
    const response = await fetch(origin);
    const clone = response.clone();
    return [await clone.text() === await response.text(), clone.url === response.url, clone.type, await outcome(() => response.text())];
  },
  "fetch returns no body": () => Promise.all([204, 205, 304].map(async code => {
    const response = await fetch(`${origin}/status?code=${code}`);
    return [response.status, response.body, await response.text()];
  })),
  "fetch with HEAD": async () => {
    const response = await fetch(`${origin}/encoded?as=gzip`, {method: "HEAD"});
    return [response.status, response.body, await response.text(), response.headers.get("content-encoding")];
  },
  "fetch follows redirects": async () => {
    const results = [];
    for (const [status, method] of [[301, "POST"], [302, "POST"], [303, "PUT"], [303, "GET"], [303, "HEAD"], [302, "PUT"], [307, "POST"], [308, "POST"]]) {
      const response = await fetch(redirect(status, "/next?x#y"), {method, ...(["GET", "HEAD"].includes(method) ? {} : {body: "b"}), headers: {authorization: "t", "content-language": "en"}});
      const text = await response.text();
      const {method: sent, body, headers} = text ? JSON.parse(text) : {headers: {}};
      results.push([status, method, sent ?? "none", body ?? "none", headers["content-type"] ?? "none", headers["content-language"] ?? "none", headers.authorization ?? "none", response.redirected, response.url.slice(origin.length)]);
    }
    return results;
  },
  "fetch joins the address of a redirect": async () => {
    const seen = [];
    for (const to of ["next", "?a=b=c&d", "../up", "./a/./b/..", "http:/end", "HTTP:end", "http:?q", "http:ftp://x", `${origin.replace("http:", "")}/other`, `${origin}/a b?c d`, "#part"]) {
      const response = await fetch(`${origin}/redirect/../redirect?status=302&to=${encodeURIComponent(to)}`, {redirect: to.startsWith("#") ? "manual" : "follow"});
      seen.push(response.url.slice(origin.length), response.status === 200 ? (await response.text()).slice(0, 40) : response.headers.get("location"));
    }
    return seen;
  },
  "fetch reads a backslash in an address as a slash": async () => {
    const other = origin.replace("http://127.0.0.1", "localhost"), secret = `u:p@${other}`;
    const seen = [];
    for (const to of ["\\n", "a\\b\\..\\c?d\\e", "?a=b\\c", "http:\\n", "\\", "/\\", "ftp:\\n", ...["/\\", "\\/", "\\\\", "http:\\\\", "http:/\\"].map(start => `${start}${other}\\n?a\\b#c\\d`), `/\\${secret}/n`, `\\\\${secret}/n`]) {
      seen.push(await reason(async () => {
        const {type, url, status} = await fetch(redirect(302, to));
        return [type, url.replace(other, "OTHER"), status];
      }));
    }
    const answer = await fetch(`${origin.replaceAll("/", "\\")}\\a\\b?c\\d`);
    return [seen, answer.url, (await answer.json()).url, await (await fetch("data:,a\\b")).text(), Response.redirect("https:\\\\x.example\\a#\\").headers.get("location")];
  },
  "an address with space around it": () => Promise.all(["\0 \t\nhttp://x.example/a\u001f \r", "http://x.example/a\u00a0 ", "http://x.example/a?b\u3000", "http://x.example/a#\ufeff", "\u3000http://x.example/a", "\ufeffhttp://x.example/a"].map(to => reason(() => new Request(to).url))),
  "fetch reads the address of a redirect as UTF-8": () => Promise.all(["/\u65e5\u672c", "\u3042/..//\u00fc?q=\u00e9&r=\ud83d\ude00#\u3042", `//u\u00e9@${origin.slice(7)}/Z\u00fcrich/\u3042`, "/\ufeffa", "\ufeffa", "/\u65e5\u3000", "/a\u00a0", "/%E6%97%A5"].map(to => reason(async () => {
    const response = await fetch(redirect(302, Buffer.from(to).toString("latin1")), {mode: "same-origin"});
    return [response.url.replace(origin.slice(7), "OWN"), (await response.json()).url];
  }))),
  "fetch drops credentials for another origin": async () => {
    const other = redirect(302, "/next").replace("127.0.0.1", "localhost");
    const response = await fetch(redirect(302, other), {headers: {authorization: "t", cookie: "c", "proxy-authorization": "p", "x-kept": "1"}});
    const {headers} = await response.json();
    return ["authorization", "cookie", "proxy-authorization", "x-kept"].map(name => headers[name] ?? "none");
  },
  "fetch tells that an answer comes from another origin": () => Promise.all(["cors", "same-origin"].flatMap(crossing)),
  "fetch hides an answer from another origin without CORS": () => Promise.all(crossing("no-cors")),
  "fetch and other redirects": () => Promise.all([
    [redirect(302, "/next"), {redirect: "manual"}], [redirect(302, "/next"), {redirect: "error"}], [redirect(302)], [redirect(302), {redirect: "error"}], [redirect(302, "http://")], [redirect(302, "ftp://x/")], [redirect(300, "/next")], [redirect(304, "/next")], [redirect(302, `${origin.replace("//", "//u:p@")}/next`)], [redirect(302, `${origin.replace("//127.0.0.1", "//u:p@localhost")}/next`)],
    [redirect(307, "/next"), {method: "POST", body: stream([bytes("a")]), duplex: "half"}], [redirect(307, "/next"), {method: "POST", body: Readable.from([Buffer.from("n")]), duplex: "half"}], [redirect(303, "/next"), {method: "POST", body: stream([bytes("a")]), duplex: "half"}],
  ].map(input => reason(async () => {
    const response = await fetch(...input);
    return [response.status, response.type, response.redirected, response.headers.get("location")];
  }))),
  "fetch gives up after twenty redirects to the scheme alone": () => Promise.all(["http:", "http:#part"].map(to => reason(() => fetch(redirect(302, to))))),
  "fetch gives up after twenty redirects": async () => {
    let path = "/end";
    const steps = [];
    for (let count = 1; count <= 21; count++) {
      path = redirect(302, path).slice(origin.length);
      if (count >= 20) steps.push(await reason(async () => (await fetch(origin + path)).status));
      if (path.length > 60_000) return [count, steps];
    }
    return steps;
  },
  "fetch unpacks the body": () => Promise.all(["gzip", "X-GZip", "deflate", "raw", "br", "deflate, gzip", "identity", "other"].map(async (name, at) => {
    const response = await fetch(`${origin}/encoded?as=${encodeURIComponent(name)}${at < 6 ? "" : "&text=plain"}`);
    return [await response.text(), response.headers.get("content-encoding")];
  })),
  "fetch with a packed body that is wrong": async () => {
    const response = await fetch(`${origin}/encoded?as=gzip&text=wrong-text`);
    return [response.status, await reason(() => response.text())];
  },
  "fetch with a packed body that is empty": async () => [await (await fetch(`${origin}/encoded?as=gzip&text=`)).text(), await (await fetch(`${origin}/encoded?as=${encodeURIComponent("other, gzip")}&text=a`)).text()],
  "fetch and a signal": async () => {
    const wrong = new RangeError("why");
    const during = new AbortController();
    const [after, later] = [new AbortController(), new AbortController()];
    setTimeout(() => during.abort(wrong), 20);
    setTimeout(() => later.abort(wrong), 50);
    const open = {method: "POST", duplex: "half", body: new ReadableStream()};
    const results = await outcomes(() => fetch(origin, {signal: AbortSignal.abort()}), () => fetch(origin, {...open, signal: during.signal}), () => fetch(origin, {signal: AbortSignal.abort(wrong)}), () => fetch(new Request(origin, {signal: AbortSignal.abort(wrong)})), () => fetch(`${origin}/slow`, {signal: later.signal}), () => fetch(`${origin}/slow`, {signal: AbortSignal.timeout(10)}));
    const response = await fetch(origin, {signal: after.signal});
    const read = await fetch(origin, {signal: after.signal});
    await read.text();
    const copied = read.bodyUsed;
    after.abort();
    return [...results, await outcome(() => response.text()), copied];
  },
  "fetch cancels the request body if its signal aborted before": () => outcomes(...[false, true].map(made => async () => {
    const seen = [];
    const init = {method: "POST", body: new ReadableStream({cancel(reason) { seen.push(reason.message); }}), duplex: "half", signal: AbortSignal.abort(new RangeError("why"))};
    const result = await outcome(() => made ? fetch(new Request(origin, init)) : fetch(origin, init));
    await new Promise(resolve => setTimeout(resolve, 5));
    return [result, seen];
  })),
  // The signal aborts some steps of promises after the end of the body.
  "fetch and a signal that aborted before": () => outcomes(...["data:,x", origin].flatMap(url => [{}, {method: "POST", body: new ReadableStream(), duplex: "half"}].map(init => async () => (await fetch(url, {...init, signal: AbortSignal.abort(new RangeError("why"))})).status))),
  "fetch and a signal that aborts as the request body ends": () => outcomes(...Array.from({length: 16}, (_, steps) => async () => {
    const controller = new AbortController();
    const body = new ReadableStream({async pull(source) {
      source.close();
      for (let step = 0; step < steps; step++) await undefined;
      controller.abort(new RangeError("why"));
    }}, {highWaterMark: 0});
    return (await fetch(origin, {method: "POST", duplex: "half", body, signal: controller.signal})).status;
  })),
  "fetch and a signal that aborts between two reads": async () => {
    const seen = [];
    for (const time of [0, 20]) {
      const controller = new AbortController();
      const reader = (await fetch(origin, {signal: controller.signal})).body.getReader();
      seen.push(plain((await reader.read()).value).slice(0, 9));
      if (time) await new Promise(resolve => setTimeout(resolve, time));
      controller.abort(new RangeError("why"));
      seen.push(await outcome(() => reader.read()), await outcome(() => reader.closed));
    }
    const late = new AbortController();
    const reader = (await fetch(origin, {signal: late.signal})).body.getReader();
    const ends = [await reader.read(), await reader.read()].map(({done}) => done);
    late.abort();
    return [...seen, ends, await reader.read(), await outcome(() => reader.closed)];
  },
  "fetch and a signal with a reason after the answer": async () => {
    const controller = new AbortController();
    const response = await fetch(origin, {signal: controller.signal});
    controller.abort(new RangeError("why"));
    return outcome(() => response.text());
  },
  "fetch rejects and never throws": () => outcomes(...[["/relative"], [], [""], ["https://u:p@x.example/"], [origin, {method: "a b"}], [origin, {body: "a"}], ["mailto:a@b"], ["ftp://x.example/"]].map(input => async () => {
    const result = fetch(...input);
    return result.then(() => "answered", failure);
  })),
  "fetch reports its cause": async () => {
    const closed = http.createServer();
    await new Promise(resolve => closed.listen(0, "127.0.0.1", resolve));
    const {port} = closed.address();
    await new Promise(resolve => closed.close(resolve));
    const error = await fetch(`http://127.0.0.1:${port}/`).catch(error => error);
    return [failure(error), error.message, error.cause.code];
  },
  "fetch of data addresses": () => outcomes(...["data:text/x;base64,aGk=", "data:,a%20b%C3%A9#c", "data:text/html;charset=utf-8,<p>", "data:,a,b", "data:;charset=utf-8,x", "data:;BASE64,WWE=", "data:text/plain;base64=1,WWE=", "DATA:text/x,a b #c d", "data:text/x?x;base64 ,<W W>", "data:/x y;base64 ,WWE="].map(input => async () => {
    const response = await fetch(input);
    return [response.status, response.statusText, response.headers.get("content-type"), response.type, response.redirected, response.url, await response.text(), await outcome(() => response.text())];
  })),
  "fetch of data addresses with other base64": () => outcomes(...[",YWI=", ",YWI", ",Y Q%0A", ",YQ%09%0C%0D", ",YQ%3D%3D", ",+/+/", " ,YWI=", "#a,YWI=", ",YQ=", ",YQ===", ",====", ",Y", ",=", ",%%%", ",-_-_", ",YQ==YQ==", ",YQ%0B", ",YQ%A0", ",YWI%E3%81%82"].map(rest => async () => {
    const response = await fetch(`data:;base64${rest}`).catch(error => error);
    return response instanceof Error ? [failure(response), response.cause.message] : [response.headers.get("content-type"), Buffer.from(await response.arrayBuffer()).toString("hex")];
  })),
  "fetch of data addresses with other text than ASCII": () => outcomes(...["data:text/plain,こんにちは", "data:,é%C3%A9%ffÿ\x01\x7f#é", "data:text/x;a=あ,b", "data:,😀\ud800"].map(input => async () => {
    const response = await fetch(input);
    return [response.url, new Request(input).url, response.headers.get("content-type"), Buffer.from(await response.arrayBuffer()).toString("hex")];
  })),
  "addresses lose their tabs and line ends": async () => {
    const texts = ["data:text/plain,a\nb\tc\rd%0Ae", "data:text/plain;\n base64,aG\r\nk=", "da\nta:,x\n"];
    const answers = await Promise.all(texts.map(async text => {
      const response = await fetch(text);
      return [response.url, response.headers.get("content-type"), await response.text()];
    }));
    return [answers, new Request("http://x.ex\nample/a\tb?c\r\nd#e\nf").url, Response.redirect("https://x.example/a\nb").headers.get("location")];
  },
  "fetch sends what the options of a cache need": () => Promise.all([{cache: "no-store"}, {cache: "reload"}, {cache: "no-cache"}, {cache: "force-cache"}, {cache: "only-if-cached", mode: "same-origin"}, {headers: {range: "bytes=0-1"}}, {method: "POST", body: "é"}, {method: "POST"}, {method: "DELETE"}, {method: "DELETE", body: "é"}].map(async init => {
    const {headers} = await (await fetch(origin, init)).json();
    return ["pragma", "cache-control", "accept-encoding", "content-length"].map(name => headers[name] ?? "none");
  })),
  "fetch and a content-length of the caller": async () => {
    const seen = [];
    for (const [method, body] of [["GET"], ["POST"], ["POST", "abc"], ["POST", ""], ["DELETE"], ["DELETE", "abc"], ["PUT", () => stream([bytes("a"), bytes("bc")])]]) {
      for (const length of ["3", "5", "text", ""]) seen.push(await reason(async () => {
        const response = await fetch(origin, {method, body: typeof body === "function" ? body() : body, duplex: "half", headers: {"content-length": length}});
        const {headers, body: sent} = await response.json();
        return [method, sent, headers["content-length"] ?? "none"];
      }));
    }
    return [...seen, await told("/", {method: "DELETE", body: "abc", headers: {"content-length": "0"}})];
  },
  "fetch sends a body that fails": async () => {
    const wrong = new RangeError("broken");
    return reason(() => fetch(origin, {method: "POST", body: stream([bytes("a")], wrong), duplex: "half"}));
  },
  "fetch refuses other addresses": () => Promise.all(["about:blank", "ftp://x.example", "data:wrong"].map(async address => (await reason(() => fetch(address))).slice(0, 2))),
};

const groups = {headers, responses, contents, forms, requests, streams, fetches};

module.exports = async () => {
  const server = http.createServer(serve);
  await new Promise((resolve, reject) => server.on("error", reject).listen(0, "127.0.0.1", resolve));
  origin = `http://127.0.0.1:${server.address().port}`;
  const seen = await Promise.all(Object.values(groups).flatMap(Object.entries).map(async ([name, run]) => {
    let timer;
    const late = new Promise(resolve => { timer = setTimeout(resolve, 3_000, "no answer"); });
    const value = await Promise.race([outcome(run), late]);
    clearTimeout(timer);
    return [name, JSON.parse(JSON.stringify(value).replaceAll(origin, "ORIGIN"))];
  }));
  server.close();
  server.closeAllConnections?.();
  return Object.fromEntries(seen);
};
