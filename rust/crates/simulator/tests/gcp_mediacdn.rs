#![cfg(all(
    feature = "gcp-catalog",
    feature = "gcp-mediacdn",
    feature = "gcp-storage",
    not(target_family = "wasm")
))]
//! Media CDN over the HTTP interface: its resources, the delivery of the objects
//! of a bucket, the cache and signed requests.
use http::{Request, Response, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

const ROOT: &str = "networkservices/v1/projects/tenkacloud-local/locations/global";
const PLAYER: &str = "edgecache/svc/media.example.com";

struct Edge {
    dir: tempfile::TempDir,
    sim: Simulator<NativeHost>,
}

fn open(dir: &tempfile::TempDir) -> Simulator<NativeHost> {
    let host = NativeHost::default();
    let state = dir.path().join("state.db");
    let db = schema::open(&state, &schema::Options::default(), &host).unwrap();
    Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap()
}

impl Edge {
    /// A bucket with an object, an origin for it and a service with these rules.
    fn new(rules: Value) -> Self {
        let dir = tempfile::tempdir().unwrap();
        let edge = Self {
            sim: open(&dir),
            dir,
        };
        let bucket = json!({"name": "films"});
        edge.ok("POST", "storage/v1/b?project=tenkacloud-local", bucket);
        edge.upload("first");
        let origin = json!({"originAddress": "gs://films"});
        edge.create("edgeCacheOrigin", "films", origin);
        let keys = json!({"publicKeys": [{"id": "k", "value": "A6EHv_POEL4dcN0Y50vAmWfk1jCbpQ1fHdyGZBJVMbg"}]});
        edge.create("edgeCacheKeyset", "keys", keys);
        edge.create("edgeCacheService", "svc", service(rules));
        edge
    }
    fn restart(self) -> Self {
        let Self { dir, sim } = self;
        drop(sim);
        Self {
            sim: open(&dir),
            dir,
        }
    }
    fn send(
        &self,
        method: &str,
        path: &str,
        headers: &[(&str, &str)],
        body: &[u8],
    ) -> Response<Vec<u8>> {
        let mut request = Request::builder()
            .method(method)
            .uri(format!("/_simulator/providers/gcp/{path}"))
            .header(header::HOST, "127.0.0.1:9000");
        if !body.is_empty() {
            request = request.header(header::CONTENT_TYPE, "application/json");
        }
        for (name, value) in headers {
            request = request.header(*name, *value);
        }
        self.sim.handle(request.body(body.to_vec()).unwrap())
    }
    fn call(&self, method: &str, path: &str, body: Value) -> (u16, Value) {
        let body = if body.is_null() {
            String::new()
        } else {
            body.to_string()
        };
        let reply = self.send(method, path, &[], body.as_bytes());
        let value = serde_json::from_slice(reply.body()).unwrap_or_default();
        (reply.status().as_u16(), value)
    }
    fn ok(&self, method: &str, path: &str, body: Value) -> Value {
        let (status, value) = self.call(method, path, body);
        assert_eq!(status, 200, "{method} {path}: {value}");
        value
    }
    fn create(&self, kind: &str, id: &str, body: Value) -> Value {
        self.ok("POST", &format!("{ROOT}/{kind}s?{kind}Id={id}"), body)
    }
    fn upload(&self, data: &str) {
        let path = "upload/storage/v1/b/films/o?uploadType=media&name=en%2Fa.ts";
        let reply = self.send("POST", path, &[], data.as_bytes());
        assert_eq!(reply.status(), 200);
    }
    /// The status, what the cache did and the body.
    fn get(&self, path: &str, headers: &[(&str, &str)]) -> (u16, String, String) {
        let reply = self.send("GET", &format!("{PLAYER}{path}"), headers, b"");
        let body = String::from_utf8_lossy(reply.body()).into_owned();
        (reply.status().as_u16(), text(&reply, "cache"), body)
    }
}

/// A header of the report about the delivery.
fn text(reply: &Response<Vec<u8>>, name: &str) -> String {
    let value = reply.headers().get(format!("x-simulator-media-cdn-{name}"));
    value.map_or("", |v| v.to_str().unwrap()).into()
}

fn service(rules: Value) -> Value {
    json!({"routing": {
        "hostRules": [{"hosts": ["*.example.com"], "pathMatcher": "m"}],
        "pathMatchers": [{"name": "m", "routeRules": rules}],
    }})
}

fn rule(priority: i64, prefix: &str, rest: Value) -> Value {
    let mut rule = json!({"priority": priority, "matchRules": [{"prefixMatch": prefix}]});
    rule.as_object_mut()
        .unwrap()
        .extend(rest.as_object().unwrap().clone());
    rule
}

fn to(origin: &str, policy: Value) -> Value {
    let rewrite = json!({"pathPrefixRewrite": "/en/"});
    json!({"origin": origin, "routeAction": {"urlRewrite": rewrite, "cdnPolicy": policy}})
}

#[test]
fn resources_keep_their_references_and_operations() {
    let edge = Edge::new(json!([rule(1, "/", json!({"origin": "films"}))]));
    let origins = format!("{ROOT}/edgeCacheOrigins");
    let update = format!("{origins}/films?updateMask=description");
    let operation = edge.ok(
        "PATCH",
        &update,
        json!({"description": "d", "maxAttempts": 9}),
    );
    assert_eq!(operation["metadata"]["verb"], "update");
    let edge = edge.restart();
    let name = operation["name"].as_str().unwrap();
    let read = edge.ok("GET", &format!("networkservices/v1/{name}"), Value::Null);
    assert_eq!(read, operation);
    let listed = edge.ok("GET", &origins, Value::Null);
    let origin = &listed["edgeCacheOrigins"][0];
    assert_eq!(origin["description"], "d");
    assert_eq!(origin.get("maxAttempts"), None, "the mask did not name it");
    for (code, method, path, body, why) in [
        (
            400,
            "DELETE",
            "edgeCacheOrigins/films",
            Value::Null,
            "/edgeCacheServices/svc.",
        ),
        (
            400,
            "DELETE",
            "edgeCacheServices/svc",
            json!({}),
            "must be empty",
        ),
        (
            404,
            "PATCH",
            "edgeCacheServices/svc",
            service(json!([rule(1, "/", json!({"origin": "none"}))])),
            "edgeCacheOrigins/none",
        ),
        (
            400,
            "PATCH",
            "edgeCacheServices/svc",
            json!({"requireTls": true}),
            "EdgeCacheService.requireTls is not supported",
        ),
        (
            409,
            "POST",
            "edgeCacheOrigins?edgeCacheOriginId=films",
            json!({"originAddress": "gs://films"}),
            "already exists",
        ),
        (
            501,
            "POST",
            "edgeCacheOrigins/films:invalidateCache",
            json!({}),
            "does not serve",
        ),
    ] {
        let (status, reply) = edge.call(method, &format!("{ROOT}/{path}"), body);
        let message = reply["error"]["message"].as_str().unwrap_or_default();
        assert!(status == code && message.contains(why), "{path}: {reply}");
    }
    for path in ["edgeCacheServices/svc", "edgeCacheOrigins/films"] {
        edge.ok("DELETE", &format!("{ROOT}/{path}"), Value::Null);
    }
}

#[test]
fn a_cached_answer_stays_until_it_is_invalidated() {
    let keep = json!({"cacheMode": "FORCE_CACHE_ALL", "defaultTtl": "60s"});
    let edge = Edge::new(json!([
        rule(1, "/keep/", to("films", keep)),
        rule(
            2,
            "/old/",
            json!({"urlRedirect": {"prefixRedirect": "/new/"}})
        ),
        rule(3, "/", to("films", json!({}))),
    ]));
    let answer = |status, cache: &str, body: &str| (status, cache.to_owned(), body.to_owned());
    assert_eq!(
        edge.get("/keep/a.ts", &[]),
        answer(200, "fetch, miss", "first")
    );
    edge.upload("second");
    assert_eq!(
        edge.get("/keep/x/../a.ts", &[]),
        answer(200, "hit", "first")
    );
    let range = [("range", "bytes=1-2")];
    assert_eq!(edge.get("/keep/a.ts", &range), answer(206, "hit", "ir"));
    assert_eq!(
        edge.get("/a.ts", &[]),
        answer(200, "fetch, uncacheable", "second")
    );
    let all = format!("{ROOT}/edgeCacheServices/svc:invalidateCache");
    edge.ok(
        "POST",
        &all,
        json!({"path": "/keep/*", "cacheTags": ["origin=films"]}),
    );
    assert_eq!(
        edge.get("/keep/a.ts", &[]),
        answer(200, "fetch, miss", "second")
    );

    let moved = edge.send("GET", &format!("{PLAYER}/old/x?q=1"), &[], b"");
    assert_eq!(moved.status(), 301);
    assert_eq!(
        text(&moved, "location"),
        "http://media.example.com/new/x?q=1"
    );
    let policy = &moved.headers()["content-security-policy"];
    assert!(policy.to_str().unwrap().ends_with("sandbox"));
    assert_eq!(edge.get("/none", &[]).0, 404);

    let edge = edge.restart();
    assert_eq!(
        edge.get("/keep/a.ts", &[]),
        answer(200, "fetch, miss", "second")
    );
}

#[test]
fn a_signature_covers_one_url() {
    let signed = json!({"signedRequestMode": "REQUIRE_SIGNATURES", "signedRequestKeyset": "keys"});
    let edge = Edge::new(json!([rule(1, "/vip/", to("films", signed))]));
    // Signed with the private key whose bytes are the numbers from 0 to 31.
    let query = "Expires=4102444800&KeyName=keys&Signature=Nao_1J6K01298RrhGDiaE5h1s1uFcOmIDdX8K8CpPSffBYRabx6fwL_aCHNtMsx-IXy1WVnJLQo1ZqYySMIxCA";
    for (path, status, why) in [
        (format!("/vip/a.ts?{query}"), 200, "first"),
        (
            format!("/vip/b.ts?{query}"),
            403,
            "No public key of the keyset verifies",
        ),
        ("/vip/a.ts".into(), 403, "has no signature"),
    ] {
        let (code, _, body) = edge.get(&path, &[]);
        assert!(
            code == status && body.contains(why),
            "{path}: {code} {body}"
        );
    }
}
