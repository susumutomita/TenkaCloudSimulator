#![cfg(all(feature = "gcp-datastudio", not(target_family = "wasm")))]
//! The assets of the operator's file, each step after a new start.
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema, schema::AssetsFile};

const ANA: &str = "ana@example.com";
const BEN: &str = "ben@example.com";

fn asset(name: &str, title: &str, owner: &str) -> Value {
    json!({
        "name": name, "assetType": "REPORT", "title": title, "owner": owner, "creator": BEN,
        "createTime": "2026-11-01T09:00:00+09:00", "updateTime": "2026-11-02T00:00:00Z",
    })
}

fn file() -> Value {
    let mut budget = asset("budget", "Budget", BEN);
    budget["permissions"] = json!({"VIEWER": {"members": ["domain:example.com"]}});
    json!({"user": "Ana@Example.com", "assets": [
        asset("sales", "Sales by region", ANA), budget, asset("private", "Private plan", BEN),
    ]})
}

fn parse(file: &Value) -> Result<AssetsFile, String> {
    AssetsFile::parse(file.to_string().as_bytes())
}

struct Team(tempfile::TempDir);

impl Team {
    fn send(
        &self,
        assets: Option<&AssetsFile>,
        method: &str,
        url: &str,
        body: Value,
    ) -> (u16, Value) {
        let host = NativeHost::default();
        let options = schema::Options {
            data_studio: assets,
            ..Default::default()
        };
        let db = schema::open(&self.0.path().join("studio.db"), &options, &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let reply = sim.handle(
            Request::builder()
                .method(method)
                .uri(format!("/_simulator/{url}"))
                .header(header::HOST, "127.0.0.1:9000")
                .body(if body.is_null() {
                    vec![]
                } else {
                    body.to_string().into_bytes()
                })
                .unwrap(),
        );
        let value = serde_json::from_slice(reply.body()).unwrap();
        (reply.status().as_u16(), value)
    }
    fn call(&self, method: &str, path: &str, body: Value) -> (u16, Value) {
        let assets = parse(&file()).unwrap();
        let url = format!("providers/gcp/datastudio/v1/{path}");
        self.send(Some(&assets), method, &url, body)
    }
    fn ok(&self, method: &str, path: &str, body: Value) -> Value {
        let (status, value) = self.call(method, path, body);
        assert_eq!(status, 200, "{method} {path}: {value}");
        value
    }
    fn names(&self, query: &str) -> Vec<String> {
        let path = format!("assets:search?assetTypes=REPORT{query}");
        self.ok("GET", &path, Value::Null)["assets"]
            .as_array()
            .unwrap()
            .iter()
            .map(|asset| asset["name"].as_str().unwrap().into())
            .collect()
    }
}

#[test]
fn a_start_with_the_file_keeps_what_the_user_changed() {
    let team = Team(tempfile::tempdir().unwrap());
    let search = "providers/gcp/datastudio/v1/assets:search?assetTypes=REPORT";
    let about = |assets| {
        let caps = team.send(assets, "GET", "v1/capabilities", Value::Null);
        caps.1["gcpDataStudio"].is_object()
    };
    assert!(!about(None));
    assert_eq!(team.send(None, "GET", search, Value::Null).0, 403);

    assert_eq!(team.names(""), ["budget", "sales"]);
    assert_eq!(team.names("&title=region+owner:me"), ["sales"]);
    assert_eq!(team.call("DELETE", "assets/budget", Value::Null).0, 403);
    assert_eq!(team.call("DELETE", "assets/private", Value::Null).0, 404);
    let trashed = team.ok("DELETE", "assets/sales", Value::Null);
    assert_eq!(
        (&trashed["trashed"], &trashed["createTime"]),
        (&json!(true), &json!("2026-11-01T00:00:00Z"))
    );
    assert_eq!(team.names("&includeTrashed=true"), ["sales"]);

    let shared = team.ok(
        "POST",
        "assets/sales/permissions:addMembers",
        json!({"role": "EDITOR", "members": ["user:cy@example.com"]}),
    );
    let members = json!({"members": ["user:cy@example.com"]});
    assert_eq!(shared["permissions"]["EDITOR"], members);
    team.ok(
        "POST",
        "assets/sales/permissions:revokeAllPermissions",
        members,
    );
    let stale = json!({"permissions": {"permissions": {}, "etag": shared["etag"]}});
    assert_eq!(team.call("PATCH", "assets/sales/permissions", stale).0, 409);

    let purge = json!({"filter": "name = \"assets/sales\"", "force": true});
    team.ok("POST", "assets:purge", purge);
    assert_eq!(team.names("&includeTrashed=true"), [""; 0]);
    assert!(about(None));
    let (_, kept) = team.send(None, "GET", search, Value::Null);
    assert_eq!(kept["assets"][0]["name"], "budget");
}

#[test]
fn a_file_with_anything_wrong_is_refused_whole() {
    for (place, value, reason) in [
        (
            "/user",
            json!("ana"),
            "user must be the email address of a Data Studio user",
        ),
        (
            "/assets/2/name",
            json!("sales"),
            "asset 3: the name sales is used twice",
        ),
        (
            "/assets/0/assetType",
            json!("DASHBOARD"),
            "asset 1: assetType must be REPORT or DATA_SOURCE",
        ),
        (
            "/assets/0/createTime",
            json!("yesterday"),
            "asset 1: times must be RFC 3339 timestamps",
        ),
        (
            "/assets/1/permissions",
            json!({"OWNER": {"members": []}}),
            "asset 2: The OWNER role cannot be updated.",
        ),
        (
            "/assets/1/permissions",
            json!({"LINK_VIEWER": {"members": ["user:\"x\""]}}),
            "asset 2: Member \"user:\\\"x\\\"\" of role LINK_VIEWER must be allUsers or domain:.",
        ),
        (
            "/assets/0",
            json!({"url": "x"}),
            "one JSON object without repeated or unknown members is required",
        ),
    ] {
        let mut file = file();
        *file.pointer_mut(place).unwrap() = value;
        assert_eq!(parse(&file).unwrap_err(), reason);
    }
}
