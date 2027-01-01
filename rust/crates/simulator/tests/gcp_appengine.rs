#![cfg(all(feature = "gcp-appengine", not(target_family = "wasm")))]
//! An application from its sources in Cloud Storage to its replies.
use http::{Request, Response, header};
use serde_json::{Value, json};
use std::net::SocketAddr;
use tenka_simulator::{NativeHost, Simulator, schema};

const APP: &str = "appengine/v1/apps/tenkacloud-local";
const SOURCE: &[u8] = br#"
import os
def app(environ, start_response):
    start_response("201 Made", [("Content-Type", "text/plain"), ("Set-Cookie", "a=b")])
    names = ["REQUEST_METHOD", "SCRIPT_NAME", "PATH_INFO", "QUERY_STRING", "HTTP_X_ASKED"]
    seen = [environ.get(name, "-") for name in names]
    return [" ".join([os.environ["GAE_VERSION"], os.environ["GREETING"], *seen]).encode()]
"#;

struct Team {
    sim: Simulator<NativeHost>,
}

impl Team {
    fn new() -> Self {
        let host = NativeHost::default();
        let db = schema::memory(&Default::default(), &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        Self { sim }
    }
    fn send(&self, method: &str, path: &str, body: Vec<u8>) -> Response<Vec<u8>> {
        let client: SocketAddr = "127.0.0.1:4000".parse().unwrap();
        self.sim.handle(
            Request::builder()
                .method(method)
                .uri(format!("/_simulator/providers/gcp/{path}"))
                .header(header::HOST, "127.0.0.1:9000")
                .header("x-asked", "yes")
                .header("x-appengine-queuename", "forged")
                .extension(client)
                .body(body)
                .unwrap(),
        )
    }
    fn call(&self, method: &str, path: &str, body: Value) -> (u16, Value) {
        let body = match body {
            Value::Null => vec![],
            body => body.to_string().into_bytes(),
        };
        let reply = self.send(method, path, body);
        let value = serde_json::from_slice(reply.body()).unwrap();
        (reply.status().as_u16(), value)
    }
    /// The answer of a call that must work.
    fn ok(&self, method: &str, path: &str, body: Value) -> Value {
        let (status, value) = self.call(method, path, body);
        assert_eq!(status, 200, "{method} {path}: {value}");
        value
    }
    /// What a refused call says.
    fn refused(&self, method: &str, path: &str, body: Value) -> String {
        let (_, value) = self.call(method, path, body);
        let error = &value["error"];
        format!("{} {}", error["status"], error["message"]).replace('"', "")
    }
    fn visit(&self, host: &str, path: &str) -> Response<Vec<u8>> {
        self.send("GET", &format!("appspot/{host}{path}"), vec![])
    }
    fn create(&self) {
        let made = json!({"id":"tenkacloud-local","locationId":"us-central"});
        self.ok("POST", "appengine/v1/apps", made);
    }
}

fn text(reply: &Response<Vec<u8>>) -> &str {
    std::str::from_utf8(reply.body()).unwrap()
}

#[test]
fn a_version_answers_with_the_code_of_its_deployment() {
    let team = Team::new();
    team.create();
    team.ok(
        "POST",
        "storage/v1/b?project=tenkacloud-local",
        json!({"name":"src"}),
    );
    let upload = "upload/storage/v1/b/src/o?uploadType=media&name=main.py";
    let put = |source: &[u8]| {
        let reply = team.send("POST", upload, source.to_vec());
        assert_eq!(reply.status(), 200, "{}", text(&reply));
    };
    put(SOURCE);
    let version = |id: &str| {
        json!({"id":id,"runtime":"python312","envVariables":{"GREETING":"hello"},"deployment":
            {"files":{"main.py":{"sourceUrl":"https://storage.googleapis.com/src/main.py"}}}})
    };
    let versions = format!("{APP}/services/default/versions");
    let made = team.ok("POST", &versions, version("v1"));
    assert_eq!(made["done"], true);
    assert_eq!(
        team.ok("GET", &format!("{APP}/operations"), Value::Null)["operations"][1],
        made
    );
    // The version keeps the code that it was deployed with.
    put(b"app = None");
    let host = "tenkacloud-local.uc.r.appspot.com";
    let reply = team.visit(host, "/a%20b?q=1");
    assert_eq!(reply.status(), 201);
    assert_eq!(
        text(&reply),
        format!("v1 hello GET /_simulator/providers/gcp/appspot/{host} /a b q=1 yes")
    );
    let header = |name: &str| reply.headers().get(name).and_then(|v| v.to_str().ok());
    assert_eq!(header("x-simulator-appengine-version"), Some("default/v1"));
    assert_eq!(
        (header("set-cookie"), header("cache-control")),
        (None, Some("no-store"))
    );

    team.ok("POST", &versions, version("v2"));
    assert!(
        team.refused("DELETE", &format!("{versions}/v1"), Value::Null)
            .contains("FAILED_PRECONDITION Version v1 of service default receives traffic")
    );
    let split = json!({"split":{"shardBy":"COOKIE","allocations":{"v2":1.0}}});
    let service = format!("{APP}/services/default");
    team.ok("PATCH", &format!("{service}?updateMask=split"), split);
    let reply = team.visit(host, "/");
    assert!(text(&reply).starts_with("Internal Server Error: the application raised TypeError"));
    let cookie = reply.headers()["set-cookie"].to_str().unwrap();
    assert!(cookie.starts_with("GOOGAPPUID="), "{cookie}");
    team.ok("DELETE", &format!("{versions}/v1"), Value::Null);
    let old = team.visit("v1-dot-default-dot-tenkacloud-local.appspot.com", "/");
    assert_eq!(old.status(), 404);

    let rules = format!("{APP}/firewall/ingressRules");
    let deny = json!({"ingressRules":[{"priority":1,"action":"DENY","sourceRange":"127.0.0.0/8"}]});
    let kept = team.ok("POST", &format!("{rules}:batchUpdate"), deny);
    assert_eq!(kept["ingressRules"][1]["priority"], i32::MAX);
    assert_eq!(team.visit(host, "/").status(), 403);
}

#[test]
fn a_call_is_checked_before_the_application_is_read() {
    let team = Team::new();
    for (method, path, body, expected) in [
        ("GET", APP, json!(null), "NOT_FOUND Apps instance not found"),
        (
            "GET",
            "appengine/v1/apps/other",
            json!(null),
            "PERMISSION_DENIED The caller",
        ),
        (
            "GET",
            "appengine/v1/apps/other/domainMappings",
            json!(null),
            "UNIMPLEMENTED Method appengine.apps.domainMappings.list",
        ),
        (
            "POST",
            "appengine/v1/apps",
            json!({"id":"tenkacloud-local","iap":{}}),
            "INVALID_ARGUMENT Field iap of Application is not supported",
        ),
        (
            "GET",
            "appengine/v1/apps/tenkacloud-local/services?pageSize=x",
            json!(null),
            "INVALID_ARGUMENT pageSize must",
        ),
    ] {
        let said = team.refused(method, path, body);
        assert!(said.starts_with(expected), "{method} {path}: {said}");
    }
}

#[test]
fn locations_are_listed_in_pages_without_an_application() {
    let team = Team::new();
    let list = |query: &str| team.ok("GET", &format!("{APP}/locations{query}"), Value::Null);
    let all = list("?alt=json&prettyPrint=false")["locations"].clone();
    assert_eq!(all.as_array().unwrap().len(), 4);
    let first = list("?pageSize=3");
    assert_eq!(first["locations"][2], all[2]);
    let token = first["nextPageToken"].as_str().unwrap();
    assert_eq!(
        list(&format!("?pageToken={token}")),
        json!({"locations":[all[3]]})
    );
    let one = team.ok("GET", &format!("{APP}/locations/us%2Dcentral"), Value::Null);
    assert_eq!(
        one,
        json!({"name":"apps/tenkacloud-local/locations/us-central","locationId":"us-central",
            "displayName":"Iowa","labels":{"cloud.googleapis.com/region":"us-central1"},
            "metadata":{"@type":"type.googleapis.com/google.appengine.v1.LocationMetadata",
                "standardEnvironmentAvailable":true,"flexibleEnvironmentAvailable":false,
                "searchApiAvailable":false}})
    );
}
