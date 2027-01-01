use super::{
    EXPIRE, Failure,
    keys::{Source, Turn},
    serve,
};
use crate::OWNER;
use http::Request;
use rusqlite::Connection;
use serde_json::{Value, json};
use std::{
    sync::{
        Mutex,
        atomic::{AtomicI64, AtomicU64, Ordering::Relaxed},
    },
    time::Duration,
};
use tenka_sim_core::{Host, Task};
use tenka_sim_rules::azure::{
    SUBSCRIPTION,
    keyvault::{
        Refusal,
        keys::{Curve, Spec},
    },
};

struct Fixture {
    db: Mutex<Connection>,
    now: AtomicI64,
    random: AtomicU64,
}

impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        self.now.load(Relaxed) * 1000
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        bytes.fill(0);
        bytes[..8].copy_from_slice(&self.random.fetch_add(1, Relaxed).to_be_bytes());
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
    fn log(&self, line: &str) {
        panic!("nothing is logged: {line}")
    }
}

impl Fixture {
    /// The vaults "open", "kept" with purge protection, and "closed".
    fn new() -> Self {
        let db = Connection::open_in_memory().unwrap();
        db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
            .unwrap();
        for (seq, (name, properties)) in [
            ("open", json!({"tenantId": "tenant"})),
            (
                "kept",
                json!({"EnablePurgeProtection": true, "softDeleteRetentionInDays": 7}),
            ),
            ("closed", json!({"publicNetworkAccess": "Disabled"})),
        ]
        .into_iter()
        .enumerate()
        {
            db.execute(
                "INSERT INTO azure_arm_resources VALUES(?1,?1,?4,'p','microsoft.keyvault/vaults',?2,?3,1)",
                (
                    format!("/vaults/{name}"),
                    json!({"name": name, "properties": properties}).to_string(),
                    seq as i64,
                    SUBSCRIPTION,
                ),
            )
            .unwrap();
        }
        Self {
            db: Mutex::new(db),
            now: AtomicI64::new(1000),
            random: AtomicU64::new(0),
        }
    }

    fn try_send(&self, method: &str, path: &str, body: &Value) -> super::Result<Value> {
        let empty = body.is_null();
        let request = Request::builder()
            .method(method)
            .uri(format!("/{path}?api-version=7.6"))
            .header("Content-Type", "application/json");
        let body = if empty {
            Vec::new()
        } else {
            body.to_string().into_bytes()
        };
        serve(&self.db, self, &OWNER, &request.body(body).unwrap())
            .map(|(_, body)| body.unwrap_or_default())
    }

    fn send(&self, method: &str, path: &str, body: Value) -> Value {
        self.try_send(method, path, &body)
            .unwrap_or_else(|failure| panic!("{method} {path}: {}", text(&failure)))
    }

    fn refused(&self, method: &str, path: &str, body: Value) -> (u16, String) {
        match self.try_send(method, path, &body) {
            Err(Failure::Refused(Refusal {
                status,
                code,
                inner,
                ..
            })) => (
                status,
                if inner.is_empty() { code } else { inner }.to_string(),
            ),
            Err(failure) => panic!("{method} {path}: {}", text(&failure)),
            Ok(body) => panic!("{method} {path}: {body}"),
        }
    }

    fn count(&self, table: &str) -> i64 {
        let query = format!("SELECT count(*) FROM azure_keyvault_{table}");
        let db = self.db.lock().unwrap();
        db.query_row(&query, [], |row| row.get(0)).unwrap()
    }
}

fn text(failure: &Failure) -> String {
    match failure {
        Failure::Refused(refusal) => format!("{} {}", refusal.status, refusal.message),
        Failure::Challenge(tenant) => format!("challenge {tenant}"),
        Failure::Internal => "internal".into(),
    }
}

fn is(status: u16, code: &str) -> (u16, String) {
    (status, code.into())
}

/// The key whose secret number is seven.
fn seven() -> Value {
    json!({"kty": "EC", "crv": "P-256", "d": "Bw",
        "x": "jlM7b6C_e0YluzBmfAH7YH75-LioD-9bMAYocDGHsqM",
        "y": "c-sdveAzGDZtBp-DpvWQAFPHNjPLBBshxV4ahsH0ALQ"})
}

#[test]
fn only_the_owner_reaches_an_open_vault_and_a_bare_first_request_is_challenged() {
    let at = Fixture::new();
    let bare = |owner, path: &str| {
        let request = Request::put(format!("{path}?api-version=7.6"));
        serve(&at.db, &at, owner, &request.body(Vec::new()).unwrap()).err()
    };
    assert!(
        matches!(bare(&OWNER, "/open/secrets/a"), Some(Failure::Challenge(t)) if t == "tenant")
    );
    for (owner, path, status) in [
        ("other", "/open/secrets/a", 403),
        (OWNER.get(), "/closed/secrets/a", 403),
        (OWNER.get(), "/none/secrets/a", 404),
        (OWNER.get(), "/open/secrets/a_b", 400),
    ] {
        let failure = bare(owner, path).unwrap();
        assert!(matches!(failure, Failure::Refused(r) if r.status == status));
    }
}

#[test]
fn a_secret_has_versions_and_survives_its_deletion() {
    let at = Fixture::new();
    let first = at.send(
        "PUT",
        "open/secrets/Name",
        json!({"value": "one", "tags": {"a": "b"}}),
    );
    let second = at.send("PUT", "open/secrets/name", json!({"value": "two"}));
    assert_eq!(first["tags"], json!({"a": "b"}));
    assert!(second.get("tags").is_none());
    assert_eq!(
        at.send("GET", "open/secrets/NAME", Value::Null)["value"],
        "two"
    );
    let version = first["id"].as_str().unwrap().rsplit('/').next().unwrap();
    let path = format!("open/secrets/Name/{version}");
    let changed = at.send("PATCH", &path, json!({"attributes": {"enabled": false}}));
    assert!(changed.get("value").is_none() && changed["tags"] == json!({"a": "b"}));
    assert_eq!(
        at.refused("GET", &path, Value::Null),
        is(403, "SecretDisabled")
    );
    let listed = at.send("GET", "open/secrets/name/versions", Value::Null);
    assert_eq!(listed["value"].as_array().unwrap().len(), 2);
    assert!(!listed.to_string().contains("two"));

    let gone = at.send("DELETE", "open/secrets/name", Value::Null);
    assert_eq!(
        (&gone["deletedDate"], &gone["scheduledPurgeDate"]),
        (&json!(1000), &json!(1000 + 90 * 86400))
    );
    assert_eq!(at.refused("GET", "open/secrets/name", Value::Null).0, 404);
    assert_eq!(
        at.refused("PUT", "open/secrets/name", json!({"value": "x"}))
            .0,
        409
    );
    at.send("POST", "open/deletedsecrets/name/recover", Value::Null);
    assert_eq!(
        at.send("GET", "open/secrets/name", Value::Null)["value"],
        "two"
    );
    at.send("DELETE", "open/secrets/name", Value::Null);
    at.send("DELETE", "open/deletedsecrets/name", Value::Null);
    assert_eq!((at.count("objects"), at.count("versions")), (0, 0));
}

#[test]
fn a_protected_vault_purges_only_when_the_time_is_over() {
    let at = Fixture::new();
    at.send("PUT", "kept/secrets/a", json!({"value": "x"}));
    let gone = at.send("DELETE", "kept/secrets/a", Value::Null);
    assert_eq!(gone["attributes"]["recoverableDays"], 7);
    assert_eq!(
        at.refused("DELETE", "kept/deletedsecrets/a", Value::Null).0,
        403
    );
    at.now.fetch_add(7 * 86400 - 1, Relaxed);
    at.send("GET", "kept/deletedsecrets/a", Value::Null);
    at.now.fetch_add(1, Relaxed);
    // Any request does it, whatever its own end is.
    assert_eq!(at.refused("GET", "none/secrets", Value::Null).0, 404);
    assert_eq!(at.count("objects"), 0);
    assert_eq!(at.db.lock().unwrap().execute(EXPIRE, [0]), Ok(0));
}

#[test]
fn new_keys_sign_encrypt_and_rotate() {
    let at = Fixture::new();
    let digest = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA";
    for (name, wish, algorithms) in [
        (
            "rsa",
            json!({"kty": "RSA", "key_size": 2048}),
            &["RS256", "PS256"][..],
        ),
        ("ec", json!({"kty": "EC", "crv": "P-256"}), &["ES256"]),
    ] {
        let path = format!("open/keys/{name}");
        let made = at.send("POST", &format!("{path}/create"), wish);
        for alg in algorithms {
            let signed = at.send(
                "POST",
                &format!("{path}/sign"),
                json!({"alg": alg, "value": digest}),
            );
            let verify = |digest: &str| {
                let body = json!({"alg": alg, "digest": digest, "value": signed["value"]});
                at.send("POST", &format!("{path}/verify"), body)["value"].clone()
            };
            assert_eq!(signed["kid"], made["key"]["kid"]);
            assert_eq!(
                (verify(digest), verify(&digest.replace('A', "I"))),
                (json!(true), json!(false))
            );
        }
        let rotated = at.send("POST", &format!("{path}/rotate"), Value::Null);
        assert_eq!(rotated["key"]["kty"], made["key"]["kty"]);
        assert_ne!(rotated["key"]["kid"], made["key"]["kid"]);
    }
    for alg in ["RSA1_5", "RSA-OAEP", "RSA-OAEP-256"] {
        let sealed = at.send(
            "POST",
            "open/keys/rsa/encrypt",
            json!({"alg": alg, "value": "Zm9v"}),
        );
        let open = |value: &Value| json!({"alg": alg, "value": value});
        assert_eq!(
            at.send("POST", "open/keys/rsa/decrypt", open(&sealed["value"]))["value"],
            "Zm9v"
        );
        assert_eq!(
            at.refused("POST", "open/keys/rsa/decrypt", open(&json!("Zm9v")))
                .0,
            400
        );
    }
    at.send("PATCH", "open/keys/ec", json!({"key_ops": ["verify"]}));
    let sign = json!({"alg": "ES256", "value": digest});
    assert_eq!(at.refused("POST", "open/keys/ec/sign", sign).0, 403);
}

#[test]
fn an_imported_key_is_stored_in_the_form_of_every_other_key() {
    let at = Fixture::new();
    at.send("PUT", "open/keys/seven", json!({"key": seven()}));
    let stored: String = at
        .db
        .lock()
        .unwrap()
        .query_row(
            "SELECT hex(material) FROM azure_keyvault_versions",
            [],
            |row| row.get(0),
        )
        .unwrap();
    // PKCS #8 with the curve in the algorithm only, and with the public point.
    // Every program that opens a state file expects this form.
    let form = "308187020100301306072A8648CE3D020106082A8648CE3D030107046D306B0201010420\
        0000000000000000000000000000000000000000000000000000000000000007A144034200048E533B6FA0BF7B46\
        25BB30667C01FB607EF9F8B8A80FEF5B300628703187B2A373EB1DBDE03318366D069F83A6F5900053C73633CB04\
        1B21C55E1A86C1F400B4";
    assert_eq!(stored, form);
    for (name, value) in [
        ("d", "CA"),
        ("x", "AQ"),
        ("crv", "P-384"),
        ("n", "AQ"),
        ("k", "AQ"),
    ] {
        let mut key = seven();
        key[name] = json!(value);
        assert_eq!(
            at.refused("PUT", "open/keys/seven", json!({"key": key})).0,
            400,
            "{name}"
        );
    }
    assert_eq!(at.count("versions"), 1);
}

#[test]
fn one_key_is_made_at_a_time() {
    let turn = Turn::new();
    let quick = Source::New(Spec::Ec(Curve::P256));
    *turn.taken.lock().unwrap() = true;
    let busy = turn.make(&quick, Duration::ZERO);
    assert!(matches!(busy, Err(Failure::Refused(r)) if r.status == 429));
    *turn.taken.lock().unwrap() = false;
    for _ in 0..2 {
        assert!(turn.make(&quick, Duration::ZERO).is_ok());
    }
}
