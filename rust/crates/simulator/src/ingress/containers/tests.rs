//! Container builds through the API of one simulator, without an AWS Emulator.
use super::*;
use crate::schema;
use http::Request;
use serde_json::{Value, json};
use std::{os::unix::fs::PermissionsExt, path::Path, time::Duration};
use tenka_sim_workload::{
    certificate,
    routes::{Doubt, Registry, Session, Sites},
    service::Handler,
};

const ROLE: &str = "arn:aws:iam::000000000000:role/tides";

/// An account without the services that a build can reach.
struct Shore;
impl Routes for Shore {
    fn trusts<'a>(
        &'a self,
        role: &'a str,
        _: &'a str,
        _: &'a str,
    ) -> Later<'a, Result<(), String>> {
        assert_eq!(role, ROLE);
        Box::pin(async { Ok(()) })
    }
    fn assume<'a>(
        &'a self,
        _: &'a str,
        _: &'a str,
        _: &'a str,
        lifetime: Duration,
    ) -> Later<'a, Result<Session, String>> {
        let session = Session {
            key: "ASIATIDE".into(),
            secret: "synthetic-key".into(),
            token: "tide-session".into(),
            expires: Office::default().now() + lifetime,
        };
        Box::pin(async { Ok(session) })
    }
    fn refusal<'a>(
        &'a self,
        _: &'a str,
        _: &'a str,
        _: &'a str,
        _: &'a str,
        _: &'a str,
    ) -> Later<'a, Result<Option<String>, Doubt>> {
        Box::pin(async { Ok(None) })
    }
    fn registry<'a>(&'a self, _: &'a str) -> Later<'a, Result<Option<Registry>, String>> {
        Box::pin(async { Ok(None) })
    }
    fn entra(&self) -> Option<Arc<dyn Handler>> {
        None
    }
    fn zones(&self) -> Vec<String> {
        Vec::new()
    }
    fn distributions(&self) -> Later<'_, Option<Sites>> {
        Box::pin(async { None })
    }
    fn entries(&self) -> Later<'_, Option<Sites>> {
        Box::pin(async { None })
    }
    fn progress(&self, _: &str, _: &str, _: bool) {}
}

async fn simulator(state: Database, engine: &str, image: &str) -> Simulator<NativeHost> {
    let options = Options {
        engine: engine.into(),
        images: vec![format!("aws/codebuild/*={image}")],
        ..Options::default()
    };
    let checked = options.check(true).await.unwrap().unwrap();
    let setup = setup(checked, Arc::new(Shore));
    let host = NativeHost::default();
    let (ca, _) = certificate::create(&["127.0.0.1".into()], host.unix_nanos()).unwrap();
    setup.attach("127.0.0.1:9", &ca).unwrap();
    Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), state)
        .unwrap()
        .with_container_builds(Some(setup), None)
}

fn send(
    sim: &Simulator<NativeHost>,
    service: &str,
    kind: &str,
    target: &str,
    body: String,
) -> Value {
    let reply = sim.handle(
        Request::post("/")
            .header("host", "127.0.0.1:9000")
            .header("content-type", kind)
            .header("x-amz-target", target)
            .header("x-simulator-region", "us-east-1")
            .header("x-simulator-service", service)
            .body(body.into_bytes())
            .unwrap(),
    );
    let text = String::from_utf8_lossy(reply.body()).into_owned();
    assert_eq!(reply.status(), 200, "{target}: {text}");
    serde_json::from_str(&text).unwrap_or(Value::String(text))
}

fn codebuild(sim: &Simulator<NativeHost>, operation: &str, input: &Value) -> Value {
    let target = format!("CodeBuild_20161006.{operation}");
    let kind = "application/x-amz-json-1.1";
    send(sim, "codebuild", kind, &target, input.to_string())
}

/// Start a build with these commands, and return its ID.
fn start(sim: &Simulator<NativeHost>, command: &str) -> String {
    let trust = r#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"codebuild.amazonaws.com"},"Action":"sts:AssumeRole"}]}"#;
    let role = form_urlencoded::Serializer::new(String::new())
        .append_pair("Version", "2010-05-08")
        .append_pair("Action", "CreateRole")
        .append_pair("RoleName", "tides")
        .append_pair("AssumeRolePolicyDocument", trust)
        .finish();
    send(sim, "iam", "application/x-www-form-urlencoded", "", role);
    let spec = format!("version: 0.2\nphases: {{build: {{commands: [\"{command}\"]}}}}");
    codebuild(
        sim,
        "CreateProject",
        &json!({
            "name": "tides", "serviceRole": ROLE,
            "source": {"type": "NO_SOURCE", "buildspec": spec},
            "artifacts": {"type": "NO_ARTIFACTS"},
            "environment": {"type": "LINUX_CONTAINER", "image": "aws/codebuild/standard:7.0", "computeType": "BUILD_GENERAL1_SMALL"},
            "logsConfig": {"cloudWatchLogs": {"status": "DISABLED"}},
        }),
    );
    let build = codebuild(sim, "StartBuild", &json!({"projectName": "tides"}));
    build["build"]["id"].as_str().unwrap().to_owned()
}

fn show(sim: &Simulator<NativeHost>, id: &str) -> Value {
    codebuild(sim, "BatchGetBuilds", &json!({"ids": [id]}))["builds"][0].take()
}

async fn until(sim: &Simulator<NativeHost>, id: &str, done: impl Fn(&Value) -> bool) -> Value {
    for _ in 0..600 {
        let build = show(sim, id);
        if done(&build) {
            return build;
        }
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    panic!("{}", show(sim, id));
}

/// An engine with an image, whose containers do what `run` says.
fn engine(dir: &Path, run: &str) -> String {
    let path = dir.join("engine");
    let (id, pid) = ("ab".repeat(32), dir.join("pid"));
    let pid = pid.display();
    let script = format!(
        "#!/bin/sh\ncase \"$1\" in\nimage) echo sha256:{id} ;;\nrun) echo $$ > '{pid}'; {run} ;;\nrm) kill -9 $(cat '{pid}') ;;\nesac\n"
    );
    std::fs::write(&path, script).unwrap();
    std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o700)).unwrap();
    path.to_str().unwrap().into()
}

#[tokio::test]
async fn the_api_shows_how_a_container_build_goes() {
    let dir = tempfile::tempdir().unwrap();
    let file = dir.path().join("state.db");
    let open = || schema::open(&file, &Default::default(), &NativeHost::default()).unwrap();
    let broken = engine(dir.path(), "echo no room in the harbour >&2; exit 125");
    let sim = simulator(open(), &broken, "tides:1").await;
    let id = start(&sim, "echo high");
    let build = until(&sim, &id, |build| build["buildComplete"] == true).await;
    assert_eq!(build["buildStatus"], "FAILED", "{build}");
    assert!(
        build.to_string().contains("no room in the harbour"),
        "{build}"
    );
    sim.close_builds().await;
    drop(sim);

    // No process can take over the container of an earlier one.
    std::fs::remove_file(&file).unwrap();
    let sim = simulator(open(), &engine(dir.path(), "exec sleep 60"), "tides:1").await;
    let id = start(&sim, "echo high");
    until(&sim, &id, |build| build["currentPhase"] == "PROVISIONING").await;
    let next = Simulator::development(
        NativeHost::default(),
        "127.0.0.1:9000".parse().unwrap(),
        open(),
    )
    .unwrap();
    assert_eq!(show(&next, &id)["buildStatus"], "FAULT");
    sim.close_builds().await;
}

#[tokio::test]
#[ignore = "set TENKACLOUD_BUILD_ENGINE and TENKACLOUD_BUILD_IMAGE"]
async fn a_real_engine_runs_a_build_of_the_api() {
    let set = |name: &str| std::env::var(name).expect(name);
    let (engine, image) = (
        set("TENKACLOUD_BUILD_ENGINE"),
        set("TENKACLOUD_BUILD_IMAGE"),
    );
    let state = schema::memory(&Default::default(), &NativeHost::default()).unwrap();
    let sim = simulator(state, &engine, &image).await;
    let id = start(
        &sim,
        "test $CODEBUILD_BUILD_NUMBER = 1 && test -n $AWS_REGION",
    );
    let build = until(&sim, &id, |build| build["buildComplete"] == true).await;
    assert_eq!(build["buildStatus"], "SUCCEEDED", "{build}");
    sim.close_builds().await;
}
