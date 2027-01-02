use super::*;
use std::sync::atomic::{AtomicU64, Ordering};
use tenka_sim_core::{Task, policy::ADMINISTRATOR};

#[derive(Default)]
struct Clock(AtomicU64);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        1_700_000_000_000 + self.0.load(Ordering::Relaxed) as i64
    }
    fn elapsed(&self) -> Duration {
        Duration::from_millis(self.0.load(Ordering::Relaxed))
    }
    fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
        buf.fill(7);
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
}

#[test]
fn invocation_owns_the_admitted_revision_but_reads_live_role_permissions() -> Result<()> {
    let host = Clock::default();
    let mut db = crate::schema::test_db().unwrap();
    let mut f = source::compile(
        &host,
        "us-east-1",
        "stack",
        "stack-id",
        "Task",
        &json!({
            "FunctionName":"Job","Runtime":"python3.12","Handler":"index.handler",
            "Role":"arn:aws:iam::000000000000:role/executor",
            "Code":{"ZipFile":"def handler(event, context): return event"}
        }),
    )?;
    let tx = db.transaction()?;
    tx.execute("INSERT INTO identity_policies VALUES('executor',?)",[r#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ssm:GetParameter","Resource":"arn:aws:ssm:us-east-1:000000000000:parameter/own/*"}]}"#])?;
    tx.execute("INSERT INTO aws_ssm_parameters VALUES('us-east-1','/own/message','String','local','',1,1.234)",[])?;
    store::save(&tx, &host, &mut f, true, "")?;
    tx.commit()?;
    let state = Mutex::new(db);
    let mut ctx = Context {
        runtime: &Runtime::default(),
        sequence: &AtomicU64::new(0),
        state: &state,
        host: &host,
        principal: ADMINISTRATOR,
        bound: true,
        key: None,
    };
    let mut request = Request::post("/2015-03-31/functions/Job/invocations")
        .header("x-amz-invocation-type", "DryRun")
        .body(b"18446744073709551617".to_vec())
        .unwrap();
    let Start::Ready(denied) = ctx.begin(&request) else {
        panic!("bound invocation")
    };
    assert_eq!(denied.status(), 403);
    ctx.bound = false;
    let Start::Ready(dry) = ctx.begin(&request) else {
        panic!("DryRun executed")
    };
    assert_eq!(dry.status(), 204);
    request.headers_mut().remove("x-amz-invocation-type");
    request
        .headers_mut()
        .insert("x-amz-log-type", "Tail".parse().unwrap());
    let Start::Run(job) = ctx.begin(&request) else {
        panic!("expected invocation")
    };
    let Start::Run(late) = ctx.begin(&request) else {
        panic!("expected invocation")
    };
    assert_eq!(job.principal(), ADMINISTRATOR);
    assert_eq!(job.revision(), f.revision);
    assert_eq!(job.timeout_ms(), 3000);
    let encoded = std::str::from_utf8(job.frame()).unwrap();
    assert!(encoded.contains("18446744073709551617"));
    assert!(!encoded.contains(&f.role));
    state
        .try_lock()
        .unwrap()
        .execute("DELETE FROM aws_lambda_functions", [])?;
    let get =
        br#"{"service":"ssm","operation":"GetParameter","parameters":{"Name":"/own/message"}}"#;
    let sdk = || {
        serde_json::from_slice::<Value>(&job.exchange(&state, &host, None, get).unwrap()).unwrap()
    };
    assert_eq!(sdk()["result"]["Parameter"]["Value"], "local");
    state
        .try_lock()
        .unwrap()
        .execute("DELETE FROM identity_policies WHERE name='executor'", [])?;
    assert_eq!(sdk()["error"]["status"], 403);
    let reply=job.finish(&state,&host,br#"{"payload":"NDI=","function_error":false,"logs":"","log_end":"","log_tail":"bG9n","stopped":null}"#);
    assert_eq!(reply.body(), b"42");
    assert_eq!(reply.headers()["x-amz-log-result"], "bG9n");
    assert_eq!(reply.headers()["x-simulator-iam-decision"], "allowed");
    host.0.store(3000, Ordering::Relaxed);
    assert!(late.exchange(&state, &host, None, get).is_none());
    let cancelled = late.cancel(&state, &host);
    assert_eq!(cancelled.headers()["x-amz-function-error"], "Unhandled");
    let Start::Ready(missing) = ctx.begin_visit(
        &Request::get("/_lambda-url/us-east-1/00000000000000000000000000000000/")
            .body(Vec::new())
            .unwrap(),
    ) else {
        panic!("unknown URL")
    };
    assert_eq!(missing.status(), 404);
    Ok(())
}
