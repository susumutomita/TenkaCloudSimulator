// Loads the compatibility file over a runtime that answers as the emulator's
// does: it refuses a request to a function URL whose first Sec-Fetch-Site value
// names another site, or which has only an Origin.
import assert from "node:assert/strict";
import {createRequire} from "node:module";
import test, {beforeEach} from "node:test";

const require = createRequire(import.meta.url);
const path = "../../internal/aws/provision/node_compat.cjs";
const local = "https://0123456789abcdef.lambda-url.us-east-1.localhost:33825/items?a=1";

let sent;
beforeEach(() => {
  sent = [];
  globalThis.__lambdaRuntime = Object.freeze({httpSend: (method, url, headers, body) => {
    const list = JSON.parse(headers), values = name => list.filter(([key]) => key.toLowerCase() === name).map(([, value]) => value);
    sent.push([method, url, list, body]);
    const [site] = values("sec-fetch-site"), browser = site === undefined ? values("origin").length > 0 : !["same-origin", "none"].includes(site);
    return JSON.stringify({status: browser ? 403 : 200, reason: "", headers: [], body: Buffer.from(values("sec-fetch-site").join(",")).toString("base64")});
  }});
  delete require.cache[require.resolve(path)];
  require(path);
});
const send = (headers, url = local) => {
  const {status, body} = JSON.parse(globalThis.__lambdaRuntime.httpSend("POST", url, JSON.stringify(headers), "eA=="));
  return [status, Buffer.from(body, "base64").toString()];
};

test("a function URL accepts forwarded headers of another site, and its function reads the site", () => {
  for (const [headers, received] of [
    [[["sec-fetch-site", "cross-site"]], "none,cross-site"],
    [[["Sec-Fetch-Site", "same-site"]], "none,same-site"],
    [[["sec-fetch-site", ""]], "none,"],
    [[["sec-fetch-site", "none, cross-site"]], "none,cross-site"],
    [[["sec-fetch-site", "same-origin,cross-site"]], "same-origin,cross-site"],
    [[["sec-fetch-site", "cross-site"], ["sec-fetch-site", "none"]], "none,cross-site,none"],
    [[["origin", "https://a.example"]], "none,cross-site"],
    [[["Origin", "null"], ["sec-fetch-site", "cross-site"]], "none,cross-site"],
  ]) assert.deepEqual(send(headers), [200, received], JSON.stringify(headers));
});

test("the other headers, the method, the address and the body of such a request stay", () => {
  send([["accept", "text/html"], ["sec-fetch-site", "cross-site"], ["origin", "https://a.example"], ["x-a", "1"], ["x-a", "2"]]);
  assert.deepEqual(sent, [["POST", local, [["accept", "text/html"], ["origin", "https://a.example"], ["x-a", "1"], ["x-a", "2"], ["sec-fetch-site", "none"], ["sec-fetch-site", "cross-site"]], "eA=="]]);
});

test("a request that a function URL accepts stays as it is", () => {
  for (const headers of [[], [["accept", "*/*"]], [["Sec-Fetch-Site", "same-origin"], ["x-a", "1"]], [["sec-fetch-site", "none"], ["origin", "https://a.example"]], [["sec-fetch-site", "none"], ["sec-fetch-site", "cross-site"], ["x-a", "1"]]]) {
    sent = [];
    assert.equal(send(headers)[0], 200);
    assert.deepEqual(sent[0][2], headers);
  }
});

test("only the address of a function URL changes the headers", () => {
  const headers = [["sec-fetch-site", "cross-site"]];
  for (const url of ["https://0123456789abcdef.lambda-url.eu-west-1.on.aws", "https://0123456789abcdef.lambda-url.us-east-1.localhost:33825?a=1", "https://127.0.0.1:44959/_aws/lambda-url/0123456789abcdef/items", "https://127.0.0.1:44959/items", "https://localhost:44959"]) assert.equal(send(headers, url)[0], 200, url);
  for (const url of ["http://0123456789abcdef.lambda-url.us-east-1.on.aws/", "https://lambda-url.us-east-1.on.aws/", "https://a.b.lambda-url.us-east-1.on.aws/", "https://a.lambda-url.us-east-1.on.aws.example/", "https://a.lambda-url.us-east-1.example/", "https://a.example/?next=https://a.lambda-url.us-east-1.on.aws/", "https://127.0.0.1/", "http://127.0.0.1:3000/", "https://127.0.0.1:3000.example/", "https://127.0.0.1:x@a.example/", "https://a.execute-api.us-east-1.amazonaws.com/x.lambda-url.us-east-1.on.aws/"]) {
    sent = [];
    assert.equal(send(headers, url)[0], 403, url);
    assert.deepEqual(sent[0][2], headers);
  }
});
