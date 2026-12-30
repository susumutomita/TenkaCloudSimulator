use super::*;
use base64::{Engine, engine::general_purpose::STANDARD};
use serde_json::{Value, json};
use std::cell::Cell;
use tenka_sim_core::Task;

#[derive(Default)]
struct Clock {
    nanos: Cell<i64>,
    nonce: Cell<u8>,
}
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.nanos.get() / 1_000_000
    }
    fn unix_nanos(&self) -> i128 {
        self.nanos.get().into()
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
        self.nonce.set(self.nonce.get() + 1);
        buf.fill(self.nonce.get());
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
fn request() -> Request {
    Request {
        reference: Ref {
            stack_id: "arn:aws:cloudformation:us-east-1:000000000000:stack/Tower/57f2".into(),
            request_id: "r1".into(),
            invocation_id: "invocation-r1".into(),
        },
        logical_id: "Seed".into(),
        physical_id: String::new(),
        request_type: "Create".into(),
        deadline: 100,
    }
}
fn pending(db: &mut Connection, host: &Clock, req: Request) -> Sink {
    let tx = db.transaction().unwrap();
    let sink = issue(&tx, host, req).unwrap();
    tx.commit().unwrap();
    sink
}
fn inspect_one(db: &mut Connection, host: &Clock, r: &Ref) -> Record {
    let tx = db.transaction().unwrap();
    let record = inspect(&tx, host, r).unwrap();
    tx.commit().unwrap();
    record
}
fn response() -> Value {
    json!({"StackId":request().reference.stack_id,"RequestId":"r1","LogicalResourceId":"Seed",
        "Status":"SUCCESS","PhysicalResourceId":"new","Reason":null,"NoEcho":true,"Data":{"city":"京都"}})
}
fn send(sink: &Sink, db: &Connection, host: &Clock, raw: &str) -> Value {
    let body = format!(
        r#"{{"service":"cfnresponse","operation":"Send","responseURL":"{}","response":{raw}}}"#,
        sink.response_url()
    );
    let reply = sink.exchange(db, host, body.as_bytes()).unwrap().unwrap();
    serde_json::from_slice(&reply).unwrap()
}

#[test]
fn exact_private_response_survives_reopen_and_atomic_retirement() {
    let path = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(path.path()).unwrap();
    db.execute_batch(include_str!("../../../../../generated/schema/default.sql"))
        .unwrap();
    let host = Clock::default();
    let mut req = request();
    req.request_type = "Update".into();
    req.physical_id = "old".into();
    let r = &req.reference;
    let sink = pending(&mut db, &host, req.clone());
    let mut raw = serde_json::to_string_pretty(&response()).unwrap();
    raw = raw.replace("京都", &format!("京都{}", "x".repeat(4096 - raw.len())));
    assert_eq!(raw.len(), 4096);
    assert_eq!(
        send(&sink, &db, &host, &raw.replace("京都", "京都x"))["error"]["code"],
        "InvalidCallback"
    );
    assert_eq!(send(&sink, &db, &host, &raw), json!({"result":{}}));
    assert_eq!(
        send(&sink, &db, &host, &raw)["error"]["code"],
        "CallbackClosed"
    );
    drop(db);
    let mut db = Connection::open(path.path()).unwrap();
    let tx = db.transaction().unwrap();
    assert!(matches!(cancel(&tx, &host, r), Err(Error::NotPending)));
    retire(&tx, r).unwrap();
    tx.rollback().unwrap();
    let record = inspect_one(&mut db, &host, r);
    assert_eq!(record.request, req);
    assert_eq!(record.state, SUCCEEDED);
    assert_eq!(record.response.unwrap(), raw.as_bytes());
    let tx = db.transaction().unwrap();
    retire(&tx, r).unwrap();
    let next = issue(&tx, &host, req.clone()).unwrap();
    tx.commit().unwrap();
    assert_eq!(
        send(&sink, &db, &host, &raw)["error"]["code"],
        "CallbackClosed"
    );
    assert_eq!(send(&next, &db, &host, &raw), json!({"result":{}}));
}

#[test]
fn start_and_expiry_are_exact_at_nanosecond_boundary() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Clock::default();
    let r = request().reference;
    let sink = pending(&mut db, &host, request());
    host.nanos.set(99);
    assert!(matches!(
        start(&db, &host, &r, Duration::ZERO),
        Err(Error::Invalid)
    ));
    start(&db, &host, &r, Duration::from_nanos(50)).unwrap();
    host.nanos.set(148);
    let stored = inspect_one(&mut db, &host, &r);
    assert_eq!(stored.state, PENDING);
    assert_eq!(stored.request.deadline, 149);
    host.nanos.set(149);
    assert!(matches!(
        start(&db, &host, &r, HOUR),
        Err(Error::NotPending)
    ));
    assert_eq!(
        send(&sink, &db, &host, &response().to_string())["error"]["code"],
        "CallbackClosed"
    );
    host.nanos.set(0);
    let expired = inspect_one(&mut db, &host, &r);
    assert_eq!(expired.state, EXPIRED);
    assert!(expired.response.is_none());
}

#[test]
fn validate_before_consuming_and_forward_unrelated_frames() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Clock::default();
    let sink = pending(&mut db, &host, request());
    assert!(
        sink.exchange(&db, &host, br#"{"service":"ssm"}"#)
            .unwrap()
            .is_none()
    );
    let raw = response().to_string();
    for bad in [
        raw.replace("SUCCESS", "FAILED"),
        raw.replace("京都", r"\ud800"),
        raw.replace("new", r"bad\u0000id"),
        raw.replace("r1", "other"),
        raw.replace("true", "null"),
        raw.replacen('{', r#"{"St\u0061tus":"SUCCESS","#, 1),
        raw.replacen('{', r#"{"Extra":1,"#, 1),
    ] {
        assert_eq!(
            send(&sink, &db, &host, &bad)["error"]["code"],
            "InvalidCallback"
        );
    }
    let mut failed = response();
    failed["Status"] = json!(FAILED);
    failed["Reason"] = json!("failure");
    failed["Data"] = Value::Null;
    assert_eq!(
        send(&sink, &db, &host, &failed.to_string()),
        json!({"result":{}})
    );
    assert_eq!(
        inspect_one(&mut db, &host, &request().reference).state,
        FAILED
    );
}

#[test]
fn atomic_issue_cancel_and_team_limit() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Clock::default();
    let tx = db.transaction().unwrap();
    let r = request().reference;
    let mut bad = request();
    bad.reference.stack_id = bad.reference.stack_id.replace("us-east-1", "US");
    assert!(matches!(issue(&tx, &host, bad), Err(Error::Invalid)));
    issue(&tx, &host, request()).unwrap();
    assert!(matches!(
        issue(&tx, &host, request()),
        Err(Error::CannotIssue)
    ));
    assert!(matches!(retire(&tx, &r), Err(Error::NotTerminal)));
    tx.rollback().unwrap();
    let sink = pending(&mut db, &host, request());
    let tx = db.transaction().unwrap();
    cancel(&tx, &host, &r).unwrap();
    tx.commit().unwrap();
    assert_eq!(
        send(&sink, &db, &host, &response().to_string())["error"]["code"],
        "CallbackClosed"
    );
    assert_eq!(inspect_one(&mut db, &host, &r).state, CANCELLED);
    let tx = db.transaction().unwrap();
    tx.execute_batch("WITH RECURSIVE ids(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM ids WHERE n<1023)
        INSERT INTO aws_cfn_custom_callbacks SELECT stack_id,n,invocation_id,request_type,logical_id,
        physical_id,deadline,nonce_hash,state,response FROM aws_cfn_custom_callbacks,ids").unwrap();
    let mut next = request();
    next.reference.request_id = "next".into();
    assert!(matches!(issue(&tx, &host, next), Err(Error::CannotIssue)));
}

#[test]
fn https_put_is_local_scoped_and_one_shot() {
    let mut db = crate::schema::test_db().unwrap();
    let host = Clock::default();
    let sink = pending(&mut db, &host, request());
    let mut message = json!({"service":"http","scheme":"https","operation":"Connect","host":sink.host,"port":443});
    let call = |m: &Value| {
        sink.exchange(&db, &host, m.to_string().as_bytes())
            .unwrap()
            .unwrap()
    };
    assert_eq!(call(&message), br#"{"result":{}}"#);
    message["operation"] = json!("Send");
    let path = sink
        .response_url()
        .strip_prefix(&format!("https://{}", sink.host))
        .unwrap();
    let send = |path: &str, body: &str| {
        let mut frame = message.clone();
        let wire = format!(
            "PUT {path} HTTP/1.1\r\nHost: {}\r\nContent-Length: {}\r\n\r\n{body}",
            sink.host,
            body.len()
        );
        frame["request"] = json!(STANDARD.encode(wire));
        let result: Value = serde_json::from_slice(&call(&frame)).unwrap();
        String::from_utf8(
            STANDARD
                .decode(result["result"]["response"].as_str().unwrap())
                .unwrap(),
        )
        .unwrap()
    };
    let raw = response().to_string();
    assert!(send("/other", &raw).starts_with("HTTP/1.1 403 "));
    assert!(send(path, "{}").starts_with("HTTP/1.1 400 "));
    assert_eq!(
        send(path, &raw),
        "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 0\r\nContent-Type: text/plain\r\n\r\n"
    );
    assert!(send(path, &raw).starts_with("HTTP/1.1 403 "));
}
