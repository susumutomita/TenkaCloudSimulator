use super::{
    config,
    invoke::{Answer, report},
    sessions,
    state::{Change, Version},
    tags,
};
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_aws_catalog::attach::document;

fn runnable(change: impl FnOnce(&mut Value)) -> Option<&'static str> {
    let mut config = json!({
        "agentRuntimeArtifact": {"codeConfiguration": {
            "runtime": "PYTHON_3_12", "entryPoint": ["app/main.py"],
            "code": {"s3": {"bucket": "b", "prefix": "k"}},
        }},
        "networkConfiguration": {"networkMode": "PUBLIC"},
    });
    change(&mut config);
    config::unrunnable(&document(&config).unwrap())
}

#[test]
fn only_one_python_file_within_the_limits_runs() {
    assert_eq!(runnable(|_| {}), None);
    for path in [
        "../main.py",
        "app//main.py",
        "/main.py",
        "./main.py",
        "main",
    ] {
        let entry = |config: &mut Value| {
            config["agentRuntimeArtifact"]["codeConfiguration"]["entryPoint"] = json!([path]);
        };
        assert!(runnable(entry).unwrap().contains("entryPoint"), "{path}");
    }
    let environment = |bytes: usize| {
        runnable(move |config| {
            config["environmentVariables"] = json!({"NAME": "v".repeat(bytes - 4)});
        })
    };
    assert_eq!(environment(4096), None);
    assert!(environment(4097).unwrap().contains("4 KiB"));
}

#[test]
fn a_change_ends_after_its_time_as_its_code_allows() {
    let change = |pending: &str, problem: &str| Change {
        pending: pending.into(),
        problem: problem.into(),
        at: 1000,
    };
    assert_eq!(change("CREATING", "x").status(2999), "CREATING");
    assert_eq!(change("CREATING", "").status(3000), "READY");
    assert_eq!(change("CREATING", "x").status(3000), "CREATE_FAILED");
    assert_eq!(change("UPDATING", "x").status(3000), "UPDATE_FAILED");
}

#[test]
fn a_tagged_arn_names_a_runtime_or_its_endpoint() {
    let arn = "arn:aws:bedrock-agentcore:us-east-1:000000000000:runtime/a-1";
    assert!(tags::parse(arn).is_some());
    assert!(tags::parse(&format!("{arn}/runtime-endpoint/DEFAULT")).is_some());
    for end in [
        "/",
        "/runtime-endpoint/",
        "/endpoint/x",
        "/runtime-endpoint/x/y",
    ] {
        assert!(tags::parse(&format!("{arn}{end}")).is_none(), "{end}");
    }
    assert!(tags::parse(&arn.replace("000000000000", "1")).is_none());
}

#[test]
fn a_report_that_the_adapter_cannot_make_is_refused() {
    assert_eq!(report(b"null"), Some(Answer::default()));
    assert_eq!(
        report(br#"{"ended":null,"other":1}"#),
        Some(Answer::default())
    );
    assert!(report(br#"{"body":"{}","ping":"Healthy"}"#).is_some());
    for data in [&b"[]"[..], br#"{"body":{}}"#, br#"{"ping":1}"#, b"", b"{"] {
        assert_eq!(report(data), None, "{data:?}");
    }
}

fn table() -> Connection {
    let db = Connection::open_in_memory().unwrap();
    db.execute_batch(
        "CREATE TABLE aws_agentcore_sessions(
          region TEXT NOT NULL, runtime TEXT NOT NULL, endpoint TEXT NOT NULL, id TEXT NOT NULL,
          version INTEGER NOT NULL, generation TEXT NOT NULL UNIQUE, idle_ms INTEGER NOT NULL,
          until_ms INTEGER NOT NULL, ends_ms INTEGER NOT NULL CHECK(until_ms <= ends_ms),
          PRIMARY KEY(region, runtime, endpoint, id));",
    )
    .unwrap();
    db
}

#[test]
fn a_session_ends_when_idle_or_old_and_keeps_its_version() {
    let mut db = table();
    let tx = db.transaction().unwrap();
    let place = sessions::Place {
        region: "eu-west-1",
        runtime: "r",
        endpoint: "DEFAULT",
        id: "s",
    };
    let version = |number| Version {
        number,
        change: Change::default(),
        config: document(&json!({"lifecycleConfiguration":
            {"idleRuntimeSessionTimeout": 60, "maxLifetime": 100}}))
        .unwrap(),
    };
    let open = |number, generation: &str, now| {
        sessions::open(&tx, &place, &version(number), generation.into(), now)
    };
    assert_eq!(open(1, "a", 0).unwrap().ends, 100_000);
    // Each use starts the idle time again, up to the end of the lifetime.
    assert_eq!(open(1, "b", 59_999).unwrap().generation, "a");
    assert!(sessions::find(&tx, &place, 99_999).unwrap().is_some());
    assert!(sessions::find(&tx, &place, 100_000).unwrap().is_none());
    assert!(open(2, "b", 99_999).is_err());
    assert_eq!(open(2, "b", 100_000).unwrap().version, 2);
    assert!(!sessions::used(&tx, "a", false, 100_000).unwrap());
    // A busy agent keeps its session although no request comes.
    assert!(sessions::used(&tx, "b", true, 100_001).unwrap());
    assert!(sessions::find(&tx, &place, 199_999).unwrap().is_some());

    tx.execute_batch(
        "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<2499)
         INSERT INTO aws_agentcore_sessions SELECT 'eu-west-1','r','DEFAULT',i,1,i,1,200000,200000 FROM n;",
    )
    .unwrap();
    let other = sessions::Place { id: "t", ..place };
    let full = sessions::open(&tx, &other, &version(1), "t".into(), 100_001);
    assert!(full.is_err());
    sessions::end(&tx, "b").unwrap();
    assert!(sessions::open(&tx, &other, &version(1), "t".into(), 100_001).is_ok());
}
