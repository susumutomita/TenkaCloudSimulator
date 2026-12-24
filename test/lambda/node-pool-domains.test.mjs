// Loads the compatibility file over a runtime that answers as the emulator's
// does: it refuses the host of a user pool domain, and serves the domain's token
// endpoints under the host of the Cognito API.
import assert from "node:assert/strict";
import {createRequire} from "node:module";
import test, {beforeEach} from "node:test";

const require = createRequire(import.meta.url);
const path = "../../internal/aws/provision/node_compat.cjs";
const api = "https://cognito-idp.us-east-1.amazonaws.com";
const domain = "https://readers.auth.us-east-1.amazoncognito.com";
const encode = text => Buffer.from(text).toString("base64");
const refused = JSON.stringify({refused: "unknown_service", detail: "no service"});
const granted = JSON.stringify({status: 400, reason: "Bad Request", headers: [], body: encode('{"error":"invalid_grant"}')});
const unknown = JSON.stringify({status: 400, reason: "Bad Request", headers: [], body: encode('{"__type":"SerializationException","message":"missing required header `x-amz-target`"}')});

let sent, answers;
beforeEach(() => {
  sent = [];
  answers = url => url.startsWith(`${api}/readers/`) ? granted : url.startsWith(`${api}/`) ? unknown : refused;
  globalThis.__lambdaRuntime = Object.freeze({other: "kept", httpSend: (...request) => { sent.push(request); return answers(request[1]); }});
  delete require.cache[require.resolve(path)];
  require(path);
});
const send = (url, headers = [], method = "POST", body = encode("grant_type=authorization_code&code=a%20b")) =>
  globalThis.__lambdaRuntime.httpSend(method, url, JSON.stringify(headers), body);

test("a refused token or revoke request of a domain goes to the Cognito API with its method and body", () => {
  for (const [sentAs, url, target] of [
    ["POST", `${domain}/oauth2/token`, `${api}/readers/oauth2/token`],
    ["PUT", `${domain}:443/oauth2/revoke`, `${api}/readers/oauth2/revoke`],
    ["GET", `${domain}/oauth2/token?a=%20b`, `${api}/readers/oauth2/token?a=%20b`],
  ]) {
    sent = [];
    const headers = [["content-type", "application/x-www-form-urlencoded"], ["authorization", "Basic eDp5"], ["Host", "readers.auth.us-east-1.amazoncognito.com"], ["X-Amz-Target", "a.b"]];
    assert.equal(send(url, headers, sentAs), granted);
    assert.deepEqual(sent.map(([, address]) => address), [url, target]);
    const [method, , kept, body] = sent[1];
    assert.deepEqual([method, JSON.parse(kept), body], [sentAs, headers.slice(0, 2), sent[0][3]]);
  }
  assert.equal(globalThis.__lambdaRuntime.other, "kept");
});

test("the region of the Cognito API is the region of the domain", () => {
  send("https://readers.auth.ap-northeast-1.amazoncognito.com/oauth2/token");
  assert.equal(sent[1][1], "https://cognito-idp.ap-northeast-1.amazonaws.com/readers/oauth2/token");
});

test("an unknown domain or a refused second request gives the first refusal", () => {
  assert.equal(send("https://writers.auth.us-east-1.amazoncognito.com/oauth2/token"), refused);
  answers = url => url.startsWith(`${api}/`) ? JSON.stringify({refused: "unknown_service", detail: "rewritten address"}) : refused;
  assert.equal(send(`${domain}/oauth2/token`), refused);
  assert.equal(sent.length, 4);
});

test("another error of the token endpoint is the answer", () => {
  for (const [status, body] of [[400, '{"error":"invalid_request"}'], [400, '{"__type":"SerializationException","message":"bad body"}'], [400, '{"error":"invalid_request","error_description":"x-amz-target"}'], [500, "x-amz-target SerializationException"]]) {
    const answer = JSON.stringify({status, headers: [], body: encode(body)});
    answers = url => url.startsWith(`${api}/`) ? answer : refused;
    assert.equal(send(`${domain}/oauth2/token`), answer);
  }
});

test("any other address stays as the function wrote it", () => {
  for (const url of [
    `${domain}/oauth2/userInfo`, `${domain}/oauth2/authorize`, `${domain}/login`, `${domain}/oauth2/token/`, `${domain}//oauth2/token`,
    `${domain}/oauth2/%74oken`, `${domain}/x/../oauth2/token`, `${domain}/oauth2/tokens`, `${domain}:8443/oauth2/token`,
    "http://readers.auth.us-east-1.amazoncognito.com/oauth2/token", "https://u:p@readers.auth.us-east-1.amazoncognito.com/oauth2/token",
    "https://Readers.auth.us-east-1.amazoncognito.com/oauth2/token", "https://a.readers.auth.us-east-1.amazoncognito.com/oauth2/token",
    `${domain}.example.com/oauth2/token`, "https://example.com/?u=https://readers.auth.us-east-1.amazoncognito.com/oauth2/token",
    "https://readers.auth.evil.example/oauth2/token",
  ]) {
    sent = [];
    assert.equal(send(url), refused, url);
    assert.deepEqual(sent.map(([, address]) => address), [url]);
  }
});

test("a runtime that serves the domain itself gets one request", () => {
  answers = () => granted;
  assert.equal(send(`${domain}/oauth2/token`), granted);
  assert.equal(sent.length, 1);
});
