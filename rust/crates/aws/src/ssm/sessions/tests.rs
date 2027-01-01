use super::*;
use serde_json::json;
use std::sync::atomic::{AtomicU8, Ordering::SeqCst};
use tenka_sim_core::Task;
use tenka_sim_guest::{
    battle::instance::sessions::{Dial, Entry, Slot},
    session::{Codec, Frame, Kind},
};
use tokio::io::{DuplexStream, duplex};

const REGION: &str = "us-east-1";
const ID: &str = "i-00000000000000001";
const UUID: &str = "a1234567-b123-c123-d123-0123456789ab";

struct Clock(AtomicU8);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        1000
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

/// The relay of one machine. Its shell repeats what is typed, and leaves
/// without a word after `exit`.
struct Machine(Arc<Entry>);
impl Provider for Machine {
    type Stream = DuplexStream;
    fn configured(&self) -> bool {
        true
    }
    fn retained(&self, region: &str, id: &str) -> Option<Arc<Entry>> {
        (region == REGION && id == ID).then(|| self.0.clone())
    }
    fn current(&self, e: &Arc<Entry>) -> bool {
        Arc::ptr_eq(e, &self.0)
    }
    fn ready(&self, _: &Context, _: &Entry) -> bool {
        true
    }
    async fn dial(&self, _: &Context, _: &Entry) -> Dial<DuplexStream> {
        let (host, guest) = duplex(1 << 16);
        tokio::spawn(shell(guest));
        (Some(host), None)
    }
}
async fn shell(stream: DuplexStream) {
    let mut codec = Codec::new(stream);
    let mut say = (Kind::Hello, [0; 16], UUID.as_bytes().to_vec());
    loop {
        let (kind, session, payload) = say;
        let last = kind == Kind::Exit;
        let frame = Frame {
            kind,
            session,
            payload,
        };
        if codec.write(&frame).await.is_err() || last {
            return;
        }
        let Ok(frame) = codec.read().await else {
            return;
        };
        let exit = frame.kind == Kind::Close || frame.payload == b"exit";
        say = match frame.kind {
            Kind::Start => (Kind::Ready, frame.session, vec![]),
            _ if exit => (Kind::Exit, frame.session, vec![0; 4]),
            _ => (Kind::Output, frame.session, frame.payload),
        };
    }
}

struct Bench {
    sessions: Arc<Sessions<Machine>>,
    db: Database,
    ctx: Context,
}
impl Bench {
    fn new() -> Self {
        let db = crate::schema::test_db().unwrap();
        let role = |name: &str| {
            json!({"LogicalID":name,"PhysicalID":name,"Type":"AWS::IAM::Role","Properties":{
            "AssumeRolePolicyDocument":{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::999999999999:root"},"Action":"sts:AssumeRole"}]}}})
        };
        let record = json!({"ID":"stack","Resources":[role("Ann"),role("Ben")]});
        db.execute(
            "INSERT INTO aws_cfn_stacks VALUES (?,'Demo','stack',?)",
            [REGION, &record.to_string()],
        )
        .unwrap();
        for name in ["Ann", "Ben"] {
            db.execute(
                "INSERT INTO aws_cfn_ownership VALUES ('','AWS::IAM::Role',?,'stack')",
                [name],
            )
            .unwrap();
            db.execute("INSERT INTO identity_policies VALUES (?,'')", [name])
                .unwrap();
        }
        let ctx = Context::until(Instant::now() + Duration::from_secs(3000));
        let machine = Arc::new(Machine(Arc::new(Entry {
            target: Target {
                region: REGION.into(),
                stack_id: "stack".into(),
                instance_id: ID.into(),
            },
            canonical: "plan".into(),
            session_socket: "socket".into(),
            uuid: UUID.into(),
            image_sha256: "a".repeat(64),
            lifetime: ctx.clone(),
            resource_closed: Context::default(),
            shell: false,
        })));
        let backend = Slot::default().get(machine, "a".repeat(64)).unwrap();
        let db = Arc::new(Mutex::new(db));
        let host = Arc::new(Clock(AtomicU8::new(1)));
        let sessions = Sessions::new(db.clone(), host, backend, ctx.clone()).unwrap();
        let bench = Self {
            sessions: Arc::new(sessions),
            db,
            ctx,
        };
        bench.allow("Ann", json!(["ssm:*", "ssmmessages:*"]));
        bench.allow("Ben", json!(["ssm:*", "ssmmessages:*"]));
        bench
    }
    fn allow(&self, role: &str, actions: serde_json::Value) {
        let policy = json!({"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":actions,"Resource":"*"}]});
        let db = self.db.lock().unwrap();
        let sql = "UPDATE identity_policies SET document=? WHERE name=?";
        assert_eq!(db.execute(sql, [&policy.to_string(), role]).unwrap(), 1);
    }
    fn caller(&self, role: &str) -> Caller {
        let session = Session::fixture(&self.db.lock().unwrap(), role, "team", 3_601_000);
        Caller {
            session,
            bound: Some((REGION.into(), ID.into())),
        }
    }
    async fn start(&self, caller: &Caller) -> Result<Ticket> {
        self.sessions.start(&self.ctx, caller, REGION, ID, "").await
    }
    async fn open(&self, caller: &Caller, ticket: &Ticket) -> Result<Channel<Machine>> {
        self.sessions
            .channel(caller, &ticket.session, &ticket.token)
            .await
    }
    fn states(&self) -> Vec<String> {
        let db = self.db.lock().unwrap();
        let sql = "SELECT state FROM aws_ssm_sessions ORDER BY rowid";
        let mut rows = db.prepare(sql).unwrap();
        let states = rows.query_map([], |r| r.get(0)).unwrap();
        states.map(|s| s.unwrap()).collect()
    }
}

#[tokio::test(start_paused = true)]
async fn a_shell_outlives_its_connection_and_gives_way_when_it_is_abandoned() {
    let b = Bench::new();
    let (ann, ben) = (b.caller("Ann"), b.caller("Ben"));
    assert!(b.sessions.connectable(&b.ctx, REGION, ID).await);
    let ticket = b.start(&ann).await.unwrap();
    let channel = b.open(&ann, &ticket).await.unwrap();
    channel.input(b"ls").await.unwrap();
    assert_eq!(channel.next().await.unwrap().unwrap(), b"ls");
    // The token was for one connection of its owner.
    assert!(b.open(&ann, &ticket).await.is_err());
    assert!(matches!(b.start(&ben).await, Err(Error::Busy)));

    // A new page of the same user gets the shell, and the old one lost it.
    let next = b.sessions.resume(&ann, REGION, &ticket.session).await;
    let next = next.unwrap();
    assert!(channel.context().is_cancelled());
    assert!(channel.input(b"x").await.is_err());
    assert!(b.open(&ben, &next).await.is_err());
    let newer = b.open(&ann, &next).await.unwrap();
    drop(channel);
    newer.input(b"pwd").await.unwrap();
    assert_eq!(newer.next().await.unwrap().unwrap(), b"pwd");

    // Somebody else waits a moment for the user who left.
    drop(newer);
    assert!(matches!(b.start(&ben).await, Err(Error::Busy)));
    tokio::time::advance(Duration::from_millis(rules::RETURN_MS)).await;
    let other = b.start(&ben).await.unwrap();
    assert!(
        b.sessions
            .resume(&ann, REGION, &ticket.session)
            .await
            .is_err()
    );
    let ended = b.sessions.terminate(&b.ctx, &ben, REGION, &other.session);
    ended.await.unwrap();
    assert_eq!(b.states(), ["terminated", "terminated"]);

    // A shell that ended by itself does not keep the instance.
    let ticket = b.start(&ann).await.unwrap();
    let channel = b.open(&ann, &ticket).await.unwrap();
    channel.input(b"exit").await.unwrap();
    assert!(channel.next().await.unwrap().is_none());
    b.start(&ben).await.unwrap();
    b.sessions.shutdown(&b.ctx).await.unwrap();
    assert!(b.start(&ann).await.is_err());
    assert_eq!(b.states()[3], "terminated");
}

#[tokio::test(start_paused = true)]
async fn every_use_asks_the_current_policy_and_the_bound_instance() {
    let b = Bench::new();
    let ann = b.caller("Ann");
    let mut elsewhere = ann.clone();
    elsewhere.bound = Some((REGION.into(), "i-other".into()));
    assert!(b.start(&elsewhere).await.is_err());
    let ticket = b.start(&ann).await.unwrap();
    assert!(b.open(&elsewhere, &ticket).await.is_err());
    let channel = b.open(&ann, &ticket).await.unwrap();
    channel.input(b"ls").await.unwrap();
    b.allow("Ann", json!(["ssm:StartSession"]));
    assert!(matches!(channel.input(b"rm").await, Err(Error::Refused(_))));
    assert!(matches!(channel.next().await, Err(Error::Refused(_))));
    drop(channel);
    b.allow("Ann", json!(["ssmmessages:*"]));
    assert!(matches!(b.start(&ann).await, Err(Error::Refused(_))));
    assert_eq!(b.states(), ["connected"]);
    b.sessions.shutdown(&b.ctx).await.unwrap();
}
