use super::*;
use crate::ec2::lease::Owner;
use rusqlite::{Connection, params};
use serde_json::{Value, json};
use std::sync::{
    Arc, Mutex,
    atomic::{AtomicBool, AtomicU8, Ordering::SeqCst},
};
use tenka_sim_core::{
    Task,
    policy::{Identities, Policy},
};
use tenka_sim_guest::{
    command::{DurableIntent, DurableObservation, DurableState},
    lease::{Action, Intent},
};

const ID: &str = "i-00000000000000001";
const REGION: &str = "us-east-1";
const ROLE: &str = "AROA0000000000000001";
const USER: &str = "AROA0000000000000001:local";

struct Clock(AtomicU8);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        100
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
        b.fill(self.0.fetch_add(1, SeqCst));
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
    fn log(&self, _: &str) {}
}

struct Local {
    db: lease::Database,
    held: Lease,
    resolved: AtomicU8,
    dispatched: AtomicU8,
    fail: AtomicBool,
}
impl DurableBackend for Local {
    type Error = anyhow::Error;
    async fn dispatch(&self, _: &Context, i: &DurableIntent) -> anyhow::Result<()> {
        let db = self.db.try_lock().unwrap();
        assert!(db.is_autocommit());
        assert!(
            db.prepare("SELECT 1 FROM aws_ssm_command_tokens WHERE token=?")?
                .exists([&i.token])?
        );
        self.dispatched.fetch_add(1, SeqCst);
        anyhow::ensure!(!self.fail.load(SeqCst), "lost acknowledgement");
        Ok(())
    }
    async fn observe(&self, _: &Context, i: &DurableIntent) -> anyhow::Result<DurableObservation> {
        assert!(self.db.try_lock().unwrap().is_autocommit());
        Ok(DurableObservation {
            intent: i.clone(),
            state: DurableState::Success,
            started_at: 100,
            finished_at: 100,
            ..Default::default()
        })
    }
}
impl Targets for Local {
    async fn resolve(&self, _: &Context, region: &str, id: &str) -> anyhow::Result<Lease> {
        assert_eq!(region, REGION);
        assert_eq!(id, ID);
        assert!(self.db.try_lock().unwrap().is_autocommit());
        self.resolved.fetch_add(1, SeqCst);
        Ok(self.held.clone())
    }
    fn tags(
        &self,
        _: &Context,
        tx: &Transaction<'_>,
        l: &Lease,
    ) -> anyhow::Result<BTreeMap<String, String>> {
        assert!(!tx.is_autocommit());
        assert!(l == &self.held);
        Ok([("Class".into(), "practice".into())].into())
    }
}
fn fixture() -> anyhow::Result<Api<Local>> {
    let db = Connection::open_in_memory()?;
    db.execute_batch(include_str!(
        "../../../../../generated/schema/source-aws_ec2_guest_leases.sql"
    ))?;
    let held = Lease {
        owner: Owner {
            account: ACCOUNT.into(),
            region: REGION.into(),
            instance: ID.into(),
            deployment: "stack".into(),
            ..Default::default()
        },
        intent: Intent {
            fence: "a".repeat(64),
            operation: 1,
            action: Action::Acquire,
            lease: "held".into(),
        },
        state: lease::State::Held,
    };
    db.execute(
        "INSERT INTO aws_ec2_guest_leases VALUES(?,?,?,?,?)",
        params![
            ACCOUNT,
            REGION,
            ID,
            crate::parameters::wire::encode(&held),
            held.intent.lease
        ],
    )?;
    let db = Arc::new(Mutex::new(db));
    let backend = Arc::new(Local {
        db: db.clone(),
        held,
        resolved: 0.into(),
        dispatched: 0.into(),
        fail: false.into(),
    });
    Api::new(Store::new(db, backend)?)
}
fn snapshot(policy: Value) -> Option<Snapshot> {
    let mut db = Connection::open_in_memory().unwrap();
    db.execute_batch("CREATE TABLE identity_policies(name TEXT PRIMARY KEY,document TEXT)")
        .unwrap();
    let mut identities = Identities::new(&mut db);
    identities
        .set(
            "local",
            &Policy::parse(&serde_json::to_vec(&policy).unwrap()).unwrap(),
        )
        .unwrap();
    Some(identities.snapshot("local").unwrap())
}
fn allow() -> Option<Snapshot> {
    snapshot(
        json!({"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ssm:*","Resource":"*"}]}),
    )
}
fn caller(f: &(dyn Fn() -> Option<Snapshot> + Sync)) -> Caller<'_> {
    Caller {
        principal: ROLE,
        user_id: USER,
        region: REGION,
        snapshot: f,
    }
}
fn send() -> wire::Input {
    wire::decode("SendCommand",json!({"DocumentName":"AWS-RunShellScript","InstanceIds":[ID],"Parameters":{"commands":["inert sample"]}}).to_string().as_bytes()).unwrap()
}
fn list() -> wire::Input {
    wire::Input::List {
        invoked_after: "1970-01-01T00:00:00Z".into(),
        max_results: 50,
        next_token: String::new(),
    }
}

#[tokio::test]
async fn local_principal_never_qualifies_even_with_valid_input() -> anyhow::Result<()> {
    let api = fixture()?;
    let r = Request::post("/")
        .header("x-amz-target", "AmazonSSM.SendCommand")
        .header("content-type", "application/x-amz-json-1.1")
        .body(vec![])?;
    let out = api
        .handle(
            &Context::default(),
            &Clock(1.into()),
            Principal::Local("simulator-admin"),
            false,
            &r,
        )
        .await;
    assert_eq!(out.status(), 403);
    assert_eq!(out.body(),br#"{"__type":"AccessDeniedException","message":"A verified assumed-role request is required."}
"#);
    assert_eq!(api.store.backend().resolved.load(SeqCst), 0);
    Ok(())
}

#[tokio::test]
async fn separate_policy_snapshots_do_not_combine_into_one_grant() -> anyhow::Result<()> {
    let api = fixture()?;
    let calls = AtomicU8::new(0);
    let current = || {
        let mut permission = json!({"Effect":"Allow","Action":"ssm:SendCommand","Resource":"arn:aws:ssm:us-east-1::document/AWS-RunShellScript"});
        if calls.fetch_add(1, SeqCst) > 0 {
            permission["Resource"] = json!(format!("arn:aws:ec2:{REGION}:{ACCOUNT}:instance/{ID}"));
            permission["Condition"] = json!({"StringEquals":{"aws:ResourceTag/Class":"practice","ssm:resourceTag/Class":"practice","aws:userid":USER}});
        }
        snapshot(json!({"Version":"2012-10-17","Statement":[permission]}))
    };
    let err = api
        .execute(
            &Context::default(),
            &Clock(1.into()),
            caller(&current),
            send(),
        )
        .await
        .unwrap_err();
    assert_eq!(err.code, "AccessDeniedException");
    assert_eq!(calls.load(SeqCst), 3);
    let b = api.store.backend();
    assert_eq!(b.dispatched.load(SeqCst), 0);
    assert!(
        !b.db
            .lock()
            .unwrap()
            .prepare("SELECT 1 FROM aws_ssm_commands")?
            .exists([])?
    );
    Ok(())
}

#[tokio::test]
async fn list_and_invocation_are_reauthorized_before_returning() -> anyhow::Result<()> {
    let api = fixture()?;
    let ctx = Context::default();
    let host = Clock(1.into());
    let created = api
        .execute(&ctx, &host, caller(&allow), send())
        .await
        .unwrap();
    let response: Value = serde_json::from_slice(created.body())?;
    let id = response["Command"]["CommandId"].as_str().unwrap();
    assert_eq!(response["Command"]["TimeoutSeconds"], 3600);
    let get = || wire::Input::Get {
        command_id: id.into(),
        instance_id: ID.into(),
    };
    for input in [list(), get()] {
        let calls = AtomicU8::new(0);
        let current = || {
            if calls.fetch_add(1, SeqCst) == 0 {
                allow()
            } else {
                snapshot(
                    json!({"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"*","Resource":"*"}]}),
                )
            }
        };
        let err = api
            .execute(&ctx, &host, caller(&current), input)
            .await
            .unwrap_err();
        assert_eq!(err.code, "AccessDeniedException");
        assert_eq!(calls.load(SeqCst), 2);
    }
    let result = api
        .execute(&ctx, &host, caller(&allow), get())
        .await
        .unwrap();
    assert_eq!(
        serde_json::from_slice::<Value>(result.body())?["Status"],
        "Success"
    );
    let result = api
        .execute(&ctx, &host, caller(&allow), list())
        .await
        .unwrap();
    let listed: Value = serde_json::from_slice(result.body())?;
    assert_eq!(listed["Commands"][0], response["Command"]);
    assert_eq!(listed["NextToken"], "");
    assert_eq!(api.store.backend().dispatched.load(SeqCst), 1);
    Ok(())
}

#[tokio::test]
async fn lost_acknowledgement_never_retries_and_stale_lease_never_dispatches() -> anyhow::Result<()>
{
    let api = fixture()?;
    let b = api.store.backend();
    b.fail.store(true, SeqCst);
    let ctx = Context::default();
    let host = Clock(1.into());
    let err = api
        .execute(&ctx, &host, caller(&allow), send())
        .await
        .unwrap_err();
    assert_eq!(err.code, "InternalServerError");
    assert!(err.message.contains("do not resubmit"));
    assert_eq!(b.dispatched.load(SeqCst), 1);
    b.db.lock()
        .unwrap()
        .execute("DELETE FROM aws_ec2_guest_leases", [])?;
    let err = api
        .execute(&ctx, &host, caller(&allow), send())
        .await
        .unwrap_err();
    assert_eq!(err.code, "InvalidCommandId");
    assert_eq!(b.dispatched.load(SeqCst), 1);
    Ok(())
}

#[test]
fn exact_ssm_transport_before_request_parsing() {
    // Parse only the scope of this synthetic header. It never goes to
    // the verifier and cannot authenticate a caller.
    let fixture = || {
        Request::post("/").header("content-type","application/x-amz-json-1.1")
      .header("x-amz-target","AmazonSSM.ListCommands")
      .header("authorization",format!("AWS4-HMAC-SHA256 Credential=TCSIMFIXTURE/20260101/us-east-1/ssm/aws4_request,SignedHeaders=host;x-amz-date,Signature={}","0".repeat(64)))
      .body(br#"{"Filters":[{"key":"InvokedAfter","value":"2020-01-01T00:00:00Z"}]}"#.to_vec()).unwrap()
    };
    let scope = Some(sdk::Service::Ssm);
    let request = fixture();
    assert!(matches!(
        decode(&request, scope),
        Ok((REGION, wire::Input::List { .. }))
    ));
    assert_eq!(
        decode(&request, None).err().unwrap().code,
        "AccessDeniedException"
    );
    for name in ["content-type", "x-amz-target"] {
        let mut r = fixture();
        let value = r.headers()[name].clone();
        r.headers_mut().append(name, value);
        assert_eq!(decode(&r, scope).err().unwrap().code, "ValidationException");
    }
    for path in ["/x", "/?x=y", "/%2F"] {
        let mut r = fixture();
        *r.uri_mut() = path.parse().unwrap();
        assert_eq!(decode(&r, scope).err().unwrap().code, "ValidationException");
    }
    let mut r = fixture();
    r.headers_mut()
        .insert("x-simulator-region", "eu-west-1".parse().unwrap());
    assert_eq!(
        decode(&r, scope).err().unwrap().message,
        "Signed region and region header disagree."
    );
    let mut r = fixture();
    r.body_mut().resize((48 << 10) + 1, b' ');
    assert_eq!(
        decode(&r, scope).err().unwrap().message,
        "Command requests are limited to 48 KiB."
    );
    r.headers_mut().remove("authorization");
    assert_eq!(
        decode(&r, scope).err().unwrap().code,
        "AccessDeniedException"
    );
}

#[test]
fn wrapped_uncertainty_takes_priority_and_scope_release_cancels_children() {
    let e = anyhow::anyhow!(command_journal::UNKNOWN).context(command_journal::INVALID);
    assert!(failure(e).message.contains("do not resubmit"));
    let parent = Context::default();
    let call = parent.child(Instant::now() + Duration::from_secs(30));
    let child = call.child(Instant::now() + Duration::from_secs(10));
    drop(Cancel(call));
    assert!(child.is_cancelled());
    assert!(!parent.is_cancelled());
}

mod replay;
