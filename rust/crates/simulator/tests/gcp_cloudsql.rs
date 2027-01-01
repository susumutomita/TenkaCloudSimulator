#![cfg(all(
    feature = "gcp-cloudsql",
    feature = "gcp-catalog",
    not(target_family = "wasm")
))]
//! Cloud SQL of a project that the operator chose, each request after a new
//! start. The project belongs to the process, so this file chooses only one.
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

const INSTANCES: &str = "sqladmin/v1/projects/shop-team-a/instances";

struct Team(tempfile::TempDir);

impl Team {
    fn new() -> Self {
        Self(tempfile::tempdir().unwrap())
    }
    fn call(&self, method: &str, path: &str, body: Value) -> (u16, Value) {
        let host = NativeHost::default();
        let options = schema::Options {
            gcp_project: Some(("shop-team-a", "200000000002")),
            ..Default::default()
        };
        let db = schema::open(&self.0.path().join("state.db"), &options, &host).unwrap();
        let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
        let reply = sim.handle(
            Request::builder()
                .method(method)
                .uri(format!("/_simulator/providers/gcp/{path}"))
                .header(header::HOST, "127.0.0.1:9000")
                .header(header::CONTENT_TYPE, "application/json")
                .body(if body.is_null() {
                    vec![]
                } else {
                    body.to_string().into_bytes()
                })
                .unwrap(),
        );
        let value = serde_json::from_slice(reply.body()).unwrap_or_default();
        (reply.status().as_u16(), value)
    }
    /// The answer of a call that must work.
    fn ok(&self, method: &str, path: &str, body: Value) -> Value {
        let (status, value) = self.call(method, path, body);
        assert_eq!(status, 200, "{method} {path}: {value}");
        value
    }
    fn get(&self, path: &str) -> Value {
        self.ok("GET", path, Value::Null)
    }
    /// The code and the reason of a call that must be refused.
    fn refused(&self, method: &str, path: &str, body: Value) -> (u16, String) {
        let (status, value) = self.call(method, path, body);
        assert_eq!(value["error"]["code"], status, "{value}");
        let reason = value["error"]["errors"][0]["reason"].as_str();
        (status, reason.unwrap().to_owned())
    }
    /// All that the state directory holds.
    #[allow(clippy::disallowed_methods)] // A password must not be in the files either.
    fn files(&self) -> Vec<u8> {
        let files = std::fs::read_dir(self.0.path()).unwrap();
        files
            .flat_map(|file| std::fs::read(file.unwrap().path()).unwrap())
            .collect()
    }
    fn operation(&self, reply: &Value) -> Value {
        let id = reply["name"].as_str().unwrap();
        self.get(&format!("sqladmin/v1/projects/shop-team-a/operations/{id}"))
    }
}

fn orders() -> Value {
    json!({"name": "orders", "databaseVersion": "POSTGRES_15", "rootPassword": "root-secret",
        "settings": {"tier": "db-custom-1-3840", "userLabels": {"team": "red", "stage": "test"}}})
}

#[test]
fn an_instance_and_what_it_holds_wait_for_a_server() {
    let team = Team::new();
    let orders_path = format!("{INSTANCES}/orders");
    let created = team.ok("POST", INSTANCES, orders());
    assert_eq!(team.operation(&created)["status"], "PENDING");
    let (databases, users) = (
        format!("{orders_path}/databases"),
        format!("{orders_path}/users"),
    );
    let database = team.ok("POST", &databases, json!({"name": "app/one"}));
    team.ok(
        "POST",
        &users,
        json!({"name": "web", "password": "user-secret"}),
    );
    let run = team.ok("POST", &format!("{orders_path}/backupRuns"), json!({}));
    assert_eq!(run["operationType"], "BACKUP_VOLUME");
    assert_eq!(
        team.get(&format!("{orders_path}/backupRuns"))["items"][0]["status"],
        "ENQUEUED"
    );
    assert_eq!(
        team.get(&format!("{databases}/app%2Fone"))["collation"],
        "en_US.UTF8"
    );
    assert!(team.get(&format!("{users}/web")).get("password").is_none());
    assert!(!team.files().windows(7).any(|part| part == b"-secret"));

    // A deletion ends what waited for it, and the one of the instance the rest.
    team.ok("DELETE", &format!("{databases}/app%2Fone"), Value::Null);
    let withdrawn = team.operation(&database);
    assert_eq!(withdrawn["error"]["errors"][0]["code"], "WITHDRAWN");
    assert_eq!(team.operation(&run)["status"], "PENDING");
    team.ok("DELETE", &orders_path, Value::Null);
    let operations = "sqladmin/v1/projects/shop-team-a/operations?instance=orders";
    for operation in team.get(operations)["items"].as_array().unwrap() {
        assert_eq!(operation["status"], "DONE", "{operation}");
    }
    let gone = team.refused("GET", &orders_path, Value::Null);
    assert_eq!(gone, (404, "instanceDoesNotExist".into()));
}

#[test]
fn a_patch_merges_checks_the_version_and_needs_its_network() {
    let team = Team::new();
    let path = format!("{INSTANCES}/orders");
    team.ok("POST", INSTANCES, orders());
    let network = json!({"settings": {"settingsVersion": "1", "deletionProtectionEnabled": true,
        "userLabels": {"stage": null}, "ipConfiguration": {"ipv4Enabled": false,
        "privateNetwork": "projects/shop-team-a/global/networks/shop"}}});
    let refused = team.refused("PATCH", &path, network.clone());
    assert_eq!(refused, (400, "invalid".into()));
    team.ok(
        "POST",
        "compute/compute/v1/projects/shop-team-a/global/networks",
        json!({"name": "shop", "autoCreateSubnetworks": false}),
    );
    team.ok("PATCH", &path, network.clone());
    let settings = team.get(&path)["settings"].clone();
    assert_eq!(settings["settingsVersion"], "2");
    assert_eq!(settings["userLabels"], json!({"team": "red"}));
    assert_eq!(
        team.refused("PATCH", &path, network),
        (412, "conditionNotMet".into())
    );
    let protected = team.refused("DELETE", &path, Value::Null);
    assert_eq!(protected, (400, "invalid".into()));
    let other = team.refused(
        "GET",
        "sqladmin/v1/projects/other/instances/orders",
        Value::Null,
    );
    assert_eq!(other, (403, "notAuthorized".into()));
}
