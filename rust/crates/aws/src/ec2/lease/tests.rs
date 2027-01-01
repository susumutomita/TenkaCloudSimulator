use super::*;
use std::{
    io,
    sync::atomic::{AtomicUsize, Ordering::SeqCst},
};
use tenka_sim_guest::lease::{Observation, Pending, State as Observed};

fn owner(name: &str) -> Owner {
    Owner {
        account: ACCOUNT.into(),
        region: "us-east-1".into(),
        instance: name.into(),
        deployment: "stack:s1".into(),
        ..Default::default()
    }
}
fn token() -> Result<[u8; 32]> {
    Ok([0xab; 32])
}

struct Memory {
    db: Database,
    dispatches: AtomicUsize,
    reply: Disposition,
    observed: Mutex<Option<Observation>>,
}
impl Backend for Memory {
    type Error = io::Error;
    fn dispatch<'a>(
        &'a self,
        ctx: &'a Context,
        intent: Intent,
    ) -> Pending<'a, (Disposition, Option<io::Error>)> {
        Box::pin(async move {
            assert!(ctx.deadline().is_some());
            let raw: String = self
                .db
                .try_lock()
                .unwrap()
                .query_row(
                    "SELECT record FROM aws_ec2_guest_leases ORDER BY rowid DESC LIMIT 1",
                    [],
                    |r| r.get(0),
                )
                .unwrap();
            let saved: Lease = serde_json::from_str(&raw).unwrap();
            assert_eq!(saved.intent, intent);
            self.dispatches.fetch_add(1, SeqCst);
            (self.reply, None)
        })
    }
    fn observe<'a>(
        &'a self,
        ctx: &'a Context,
        _: Intent,
    ) -> Pending<'a, std::result::Result<Observation, io::Error>> {
        Box::pin(async move {
            assert!(ctx.deadline().is_some());
            assert!(self.db.try_lock().is_ok());
            self.observed
                .lock()
                .unwrap()
                .clone()
                .ok_or_else(|| io::Error::other("unknown"))
        })
    }
}
fn fixture(reply: Disposition) -> Store<Memory> {
    let db = Arc::new(Mutex::new(Connection::open_in_memory().unwrap()));
    let backend = Arc::new(Memory {
        db: db.clone(),
        dispatches: 0.into(),
        reply,
        observed: Mutex::new(None),
    });
    Store::new(db, backend).unwrap()
}
impl Store<Memory> {
    fn observe(&self, record: &Lease, state: Observed) {
        *self.backend.observed.lock().unwrap() = Some(Observation {
            intent: record.intent.clone(),
            lease: "issued-1".into(),
            state,
        });
    }
    fn sql(&self, sql: &str) {
        self.db.lock().unwrap().execute_batch(sql).unwrap()
    }
}

#[tokio::test]
async fn durable_quarantine_and_observation_across_reconstruction() {
    let mut s = fixture(Disposition::Accepted);
    let ctx = Context::default();
    let owner = owner("i-1");
    let mut record = s.acquire(&ctx, &owner, token).await.unwrap();
    let raw: String =
        s.db.lock()
            .unwrap()
            .query_row("SELECT record FROM aws_ec2_guest_leases", [], |r| r.get(0))
            .unwrap();
    assert_eq!(
        raw,
        format!(
            r#"{{"Owner":{{"Account":"000000000000","Region":"us-east-1","Instance":"i-1","Deployment":"stack:s1","ProfileName":"","ProfileID":""}},"Intent":{{"Fence":"{}","Operation":1,"Action":"acquire","Lease":""}},"State":"acquire_pending"}}"#,
            "ab".repeat(32)
        )
    );
    for (observation, next) in [
        (Observed::Acquired, State::Held),
        (Observed::Contained, State::Contained),
        (Observed::Released, State::Released),
    ] {
        s = Store::new(s.db.clone(), s.backend.clone()).unwrap();
        assert_eq!(s.get(&ctx, &owner).unwrap(), record);
        assert!(s.advance(&ctx, &record).await.is_err());
        s.observe(&record, Observed::Unknown);
        assert!(s.reconcile(&ctx, &record).await.is_err());
        s.observe(&record, observation);
        let committed = s.reconcile(&ctx, &record).await.unwrap();
        assert_eq!(committed.state, next);
        assert!(s.reconcile(&ctx, &record).await.is_err());
        record = committed;
        if next != State::Released {
            record = s.advance(&ctx, &record).await.unwrap();
        }
    }
    assert!(s.advance(&ctx, &record).await.is_err());
    assert!(s.acquire(&ctx, &owner, token).await.is_err());
    assert_eq!(s.backend.dispatches.load(SeqCst), 3);
}

#[tokio::test]
async fn uncertain_and_failed_acknowledgements_are_never_replayed() {
    let ctx = Context::default();
    let owner = owner("i-1");
    for disposition in [Disposition::Uncertain, Disposition::Rejected] {
        let s = fixture(disposition);
        s.sql("CREATE TRIGGER fail BEFORE UPDATE ON aws_ec2_guest_leases BEGIN SELECT RAISE(IGNORE); END");
        let err = s.acquire(&ctx, &owner, token).await.unwrap_err();
        assert!(err.is_reconciliation_required());
        let pending = s.get(&ctx, &owner).unwrap();
        assert_eq!(err.candidate(), Some(&pending));
        assert!(s.acquire(&ctx, &owner, token).await.is_err());
        assert!(s.reconcile(&ctx, &pending).await.is_err());
        s.observe(&pending, Observed::Acquired);
        assert!(s.reconcile(&ctx, &pending).await.is_err());
        assert_eq!(s.get(&ctx, &owner).unwrap(), pending);
        assert_eq!(s.backend.dispatches.load(SeqCst), 1);
    }
}
#[tokio::test]
async fn ignore_and_corruption_roll_back_before_dispatch() {
    let ctx = Context::default();
    for fault in [
        "BEFORE INSERT ON aws_ec2_guest_leases BEGIN SELECT RAISE(IGNORE); END",
        "AFTER INSERT ON aws_ec2_guest_leases BEGIN UPDATE aws_ec2_guest_leases SET record='{}'; END",
    ] {
        let s = fixture(Disposition::Accepted);
        s.sql(&format!("CREATE TRIGGER fault {fault}"));
        let err = s.acquire(&ctx, &owner("i"), token).await.unwrap_err();
        assert!(!err.is_reconciliation_required());
        assert_eq!(s.backend.dispatches.load(SeqCst), 0);
        assert!(
            s.list(&ctx, ACCOUNT, "us-east-1", "", 1)
                .unwrap()
                .is_empty()
        );
    }
}

#[tokio::test]
async fn retained_quota_pages_and_noncanonical_state() {
    let ctx = Context::default();
    let s = fixture(Disposition::Rejected);
    for i in 0..LIMIT {
        assert_eq!(
            s.acquire(&ctx, &owner(&format!("i-{i:04}")), token)
                .await
                .unwrap()
                .state,
            State::Rejected
        );
    }
    assert!(s.acquire(&ctx, &owner("extra"), token).await.is_err());
    assert_eq!(s.backend.dispatches.load(SeqCst), LIMIT);
    assert_eq!(
        s.list(&ctx, ACCOUNT, "us-east-1", "i-0001", 2).unwrap()[0]
            .owner
            .instance,
        "i-0002"
    );
    assert!(s.list(&ctx, ACCOUNT, "us-east-1", "", 101).is_err());
    s.sql("UPDATE aws_ec2_guest_leases SET record=record||' ' WHERE instance='i-0000'");
    assert!(s.get(&ctx, &owner("i-0000")).is_err());
    assert!(s.list(&ctx, ACCOUNT, "us-east-1", "", 10).is_err());
}

#[tokio::test]
async fn canonical_profile_is_only_checked_on_acquisition() {
    let ctx = Context::default();
    let s = fixture(Disposition::Accepted);
    s.sql("CREATE TABLE aws_iam_instance_profiles(name TEXT PRIMARY KEY COLLATE NOCASE,profile_id TEXT,created TEXT,deleted INTEGER);
    CREATE TABLE aws_iam_instance_profile_roles(profile_name TEXT,profile_id TEXT,role_name TEXT,role_id TEXT);
    INSERT INTO aws_iam_instance_profiles VALUES('Profile','AIPA0123456789ABCDEF','2026-01-01T00:00:00Z',0)");
    let mut o = owner("i");
    o.profile_name = "profile".into();
    o.profile_id = "AIPA0123456789ABCDEF".into();
    assert!(s.acquire(&ctx, &o, token).await.is_err());
    o.profile_name = "Profile".into();
    let r = s.acquire(&ctx, &o, token).await.unwrap();
    s.sql("UPDATE aws_iam_instance_profiles SET deleted=1");
    s.observe(&r, Observed::Acquired);
    let held = s.reconcile(&ctx, &r).await.unwrap();
    assert_eq!(
        s.advance(&ctx, &held).await.unwrap().state,
        State::ContainPending
    );
}

struct Permit(String, bool);
impl attachment::Permit for Permit {
    fn raw(&self) -> &str {
        &self.0
    }
    fn sealed(&self) -> bool {
        self.1
    }
}

#[tokio::test]
async fn attachment_and_nic_fences_need_live_exact_permit() {
    let ctx = Context::default();
    let s = fixture(Disposition::Accepted);
    let r = s.acquire(&ctx, &owner("i"), token).await.unwrap();
    s.observe(&r, Observed::Acquired);
    let held = s.reconcile(&ctx, &r).await.unwrap();
    s.sql(include_str!(
        "../../../../../generated/schema/source-aws_ec2_guest_attachments.sql"
    ));
    s.sql(include_str!(
        "../../../../../generated/schema/source-aws_ec2_vm_nic_launches.sql"
    ));
    s.sql("INSERT INTO aws_ec2_vm_nic_launches VALUES('000000000000','us-east-1','i','{}','','')");
    assert!(
        s.advance(&ctx, &held)
            .await
            .unwrap_err()
            .is_attachment_pending()
    );
    let generation = "a".repeat(64);
    let peer = [2; 32];
    let raw = serde_json::json!({
        "Issuance":{"Lease":held,"BackendIncarnation":peer,"PolicyGeneration":generation},
        "Supervisor":generation,"Deadline":"2026-01-01T00:00:00Z","OriginalLifetime":"2026-01-01T00:00:01Z",
        "Descriptor":{
            "Config":{"NIC":{"LocalIP":"10.0.0.1","PeerIP":"10.0.0.2","LocalMAC":[2,0,0,0,0,1],"PeerMAC":[2,0,0,0,0,2],"ServicePorts":[80]},"Paths":["/"],"EvidenceLimit":3},
            "Binding":{"Owner":peer,"Deployment":peer,"Lease":peer,"BackendIncarnation":peer},
            "Services":[{"Name":"web","Port":80,"Path":"/"}],
            "Passive":{"LocalIP":"10.0.0.1","PeerIP":"10.0.0.2","LocalMAC":[2,0,0,0,0,1],"PeerMAC":[2,0,0,0,0,2],"LocalPort":8080,"PeerPort":0,"AnyPeerPort":true},
            "ARP":null
        }
    });
    let record: attachment::Record = serde_json::from_value(raw).unwrap();
    let raw = database::canonical(&record).unwrap();
    assert_eq!(attachment::decode(&raw).unwrap(), record);
    for bad in [
        raw.replace("00:00:00Z", "00:00:02Z"),
        raw.replace("10.0.0.1", "invalid"),
        format!("{raw} "),
    ] {
        assert!(attachment::decode(&bad).is_err());
    }
    s.db.lock().unwrap().execute("INSERT INTO aws_ec2_guest_attachments VALUES('000000000000','us-east-1','i','','','issued-1',?,'seal_pending',1)",[&raw]).unwrap();
    for permit in [Permit(raw.clone(), false), Permit(String::new(), true)] {
        assert!(
            s.advance_attachment(&ctx, &held, Some(&permit))
                .await
                .unwrap_err()
                .is_attachment_pending()
        );
    }
    assert!(
        s.advance(&ctx, &held)
            .await
            .unwrap_err()
            .is_attachment_pending()
    );
    let pending = s
        .advance_attachment(&ctx, &held, Some(&Permit(raw, true)))
        .await
        .unwrap();
    s.observe(&pending, Observed::Contained);
    let contained = s.reconcile(&ctx, &pending).await.unwrap();
    assert!(s.advance(&ctx, &contained).await.is_err());
    s.sql("UPDATE aws_ec2_guest_attachments SET state='locally_drained'");
    assert_eq!(
        s.advance(&ctx, &contained).await.unwrap().state,
        State::ReleasePending
    );
}

#[tokio::test]
async fn profile_diagnostics_precede_lease_write() {
    let ctx = Context::default();
    let s = fixture(Disposition::Accepted);
    let mut o = owner("i-missing");
    o.profile_name = "Profile".into();
    o.profile_id = "AIPA0123456789ABCDEF".into();
    let err = s.acquire(&ctx, &o, token).await.unwrap_err();
    assert!(err.to_string().contains("no such table"));
    s.sql("CREATE TABLE aws_iam_instance_profiles(name TEXT PRIMARY KEY COLLATE NOCASE,profile_id TEXT,created TEXT,deleted INTEGER);
 CREATE TABLE aws_iam_instance_profile_roles(profile_name TEXT,profile_id TEXT,role_name TEXT,role_id TEXT)");
    for sql in [
        "SELECT 1",
        "INSERT INTO aws_iam_instance_profiles VALUES('Profile','AIPA0123456789ABCDEF','2026-01-01T00:00:00Z',1)",
    ] {
        s.sql(sql);
        assert_eq!(
            s.acquire(&ctx, &o, token).await.unwrap_err().to_string(),
            "The instance profile does not exist."
        );
    }
    s.sql("UPDATE aws_iam_instance_profiles SET deleted=2");
    assert_eq!(
        s.acquire(&ctx, &o, token).await.unwrap_err().to_string(),
        "invalid persisted local IAM instance profile state"
    );
    assert_eq!(s.backend.dispatches.load(SeqCst), 0);
}

// Go 0044818b, leaseFixture with the same Owner and observed lease.
// The only random field in both the response and record is the fence.
// The fixture substitutes token() for that 32-byte value in both places.
#[tokio::test]
async fn go_lease_responses_and_sqlite_rows() {
    use sha2::{Digest, Sha256};
    let mut s = fixture(Disposition::Accepted);
    let ctx = Context::default();
    let owner = owner("i-1");
    let mut lease = s.acquire(&ctx, &owner, token).await.unwrap();
    let mut digest = Sha256::new();
    for observed in [Observed::Acquired, Observed::Contained, Observed::Released] {
        for pending in [true, false] {
            if !pending {
                s = Store::new(s.db.clone(), s.backend.clone()).unwrap();
                s.observe(&lease, observed);
                lease = s.reconcile(&ctx, &lease).await.unwrap();
            }
            let row: (String, String, String, String, Option<String>) =
                s.db.lock()
                    .unwrap()
                    .query_row(
                        "SELECT account,region,instance,record,lease FROM aws_ec2_guest_leases",
                        [],
                        |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?, r.get(4)?)),
                    )
                    .unwrap();
            digest
                .update(serde_json::to_vec(&(&lease, row.0, row.1, row.2, row.3, row.4)).unwrap());
            digest.update(b"\n");
        }
        if lease.state != State::Released {
            lease = s.advance(&ctx, &lease).await.unwrap()
        }
    }
    assert_eq!(
        digest
            .finalize()
            .iter()
            .map(|b| format!("{b:02x}"))
            .collect::<String>(),
        "5a800777984046734c4c5cdd7e30c0eb7d5c13d0dd82c893a4d48010056feff0"
    );
}
