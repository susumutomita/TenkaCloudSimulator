use super::*;
use crate::sdk::Verified;
use serde_json::json;
use tenka_sim_core::{Task, policy::Decision};
use tenka_sim_rules::sdk::{Fields, Service};

struct Clock(i64);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        bytes.fill(7);
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected timer")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
    fn log(&self, _: &str) {}
}

const SAMPLE: &str = "synthetic-unit-fixture";
const NOW: i64 = 1_711_929_600_000;

// Static interoperability fixture. Neither the fictional service nor its
// TEST method dispatches to any protocol implementation.
fn sample() -> Signature<'static> {
    Signature {
        access_key_id: OPERATOR,
        session_token: "",
        region: "us-east-1",
        service: "mock",
        time: "20240401T000000Z",
        lifetime: Duration::from_secs(60),
        method: "TEST",
        path: "/mock",
        query: "fixture=query",
        host: "local.invalid",
        body: b"mock data",
        signature: "748d1154f17da6971476e5f7384f96b07fe09dca8b1fcad84c54dfd67c97e309",
    }
}

#[test]
fn time_and_region_admission() {
    let now = i128::from(NOW) * 1_000_000;
    let mut s = sample();
    let second = 1_000_000_000;
    assert_eq!(day(&s, now + 60 * second), Some("20240401"));
    assert!(day(&s, now + 60 * second + 1).is_none());
    assert!(day(&s, now - 300 * second).is_some());
    assert!(day(&s, now - 300 * second - 1).is_none());
    s.lifetime = Duration::from_secs(901);
    assert!(day(&s, now + 900 * second).is_some());
    assert!(day(&s, now + 900 * second + 1).is_none());
    s.lifetime = Duration::ZERO;
    assert!(day(&s, now).is_none());
    s = sample();
    s.region = "unserved";
    assert!(day(&s, now).is_none());
    s = sample();
    s.time = "20240431T000000Z";
    assert!(day(&s, now).is_none());
}

#[test]
fn signature_verifies_complete_mock_request() {
    let db = crate::schema::test_db().unwrap();
    let authority = Authority::new(SAMPLE);
    let host = Clock(NOW);
    let signed = |s| authority.port_signature(s, &db, &host);
    let identity = signed(sample()).unwrap();
    assert_eq!(
        authority.port_live(&identity, &db, &host).unwrap().0,
        ADMINISTRATOR
    );
    let upper = sample().signature.to_ascii_uppercase();
    assert!(
        signed(Signature {
            signature: &upper,
            ..sample()
        })
        .is_some()
    );
    for changed in [
        Signature {
            session_token: "unexpected",
            ..sample()
        },
        Signature {
            host: "other.invalid",
            ..sample()
        },
        Signature {
            body: b"other",
            ..sample()
        },
        Signature {
            query: "",
            ..sample()
        },
        Signature {
            signature: "bad",
            ..sample()
        },
        Signature {
            signature: "0000000000000000000000000000000000000000000000000000000000000000",
            ..sample()
        },
    ] {
        assert!(signed(changed).is_none());
    }
}

#[test]
fn local_identity_bound_to_issuing_authority() {
    let db = crate::schema::test_db().unwrap();
    let a = Authority::new(SAMPLE);
    let b = Authority::new(SAMPLE);
    let host = Clock(NOW);
    let identity = a
        .port_password(OPERATOR, SAMPLE.as_bytes(), &db, &host)
        .unwrap();
    assert!(a.port_live(&identity, &db, &host).is_some());
    assert!(b.port_live(&identity, &db, &host).is_none());
    assert!(a.port_password(OPERATOR, b"other", &db, &host).is_none());
    assert!(
        Authority::new("")
            .port_password(OPERATOR, b"", &db, &host)
            .is_none()
    );
    drop(a);
    assert!(identity.0.upgrade().is_none());
}

fn role() -> (Authority, Connection, Identity) {
    let mut db = crate::schema::test_db().unwrap();
    let stack = json!({"ID":"local","Resources":[{"LogicalID":"Viewer","PhysicalID":"PortViewer","Type":"AWS::IAM::Role","Properties":{
        "MaxSessionDuration":3600,
        "AssumeRolePolicyDocument":{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::999999999999:root"},"Action":"sts:AssumeRole"}]}
    }}]});
    let policy = json!({"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ssm:GetParameter","Resource":"*"}]});
    db.execute(
        "INSERT INTO aws_cfn_stacks VALUES ('us-east-1','Local','local',?)",
        [stack.to_string()],
    )
    .unwrap();
    db.execute(
        "INSERT INTO aws_cfn_ownership VALUES ('','AWS::IAM::Role','PortViewer','local')",
        [],
    )
    .unwrap();
    db.execute(
        "INSERT INTO identity_policies VALUES ('PortViewer',?)",
        [policy.to_string()],
    )
    .unwrap();
    let authority = Authority::new(SAMPLE);
    let fields = Fields::from([
        (
            "RoleArn".into(),
            "arn:aws:iam::000000000000:role/PortViewer".into(),
        ),
        ("RoleSessionName".into(), "test".into()),
        ("DurationSeconds".into(), "900".into()),
    ]);
    let caller = Verified {
        service: Service::Sts,
        session: None,
        s3_signed_millis: None,
        routed: None,
    };
    let host = Clock(NOW);
    authority.assume(&caller, &fields, &mut db, &host).unwrap();
    // Only this fixture uses a deterministic byte source.
    let key = format!("TCSIMASIA{}", "07".repeat(16));
    let identity = authority
        .port_password(&key, "07".repeat(32).as_bytes(), &db, &host)
        .unwrap();
    (authority, db, identity)
}

#[test]
fn current_policy_and_generation_are_checked_per_command() {
    let (a, db, id) = role();
    let host = Clock(NOW);
    let check = || {
        let (name, snapshot) = a.port_live(&id, &db, &host).unwrap();
        assert_eq!(name, "PortViewer");
        snapshot.decision("ssm:GetParameter", "*")
    };
    assert_eq!(check(), Decision::Allowed);
    db.execute(
        "UPDATE identity_policies SET document=replace(document,'Allow','Deny')",
        [],
    )
    .unwrap();
    assert_eq!(check(), Decision::ExplicitDeny);
    db.execute(
        "UPDATE aws_cfn_stacks SET document=replace(document,'\"Viewer\"','\"Other\"')",
        [],
    )
    .unwrap();
    assert!(a.port_live(&id, &db, &host).is_none());
}

#[test]
fn expiration_and_issuance_are_rechecked() {
    let (a, db, id) = role();
    assert!(a.port_live(&id, &db, &Clock(NOW + 899_999)).is_some());
    assert!(a.port_live(&id, &db, &Clock(NOW + 900_000)).is_none());
    a.1.lock().unwrap().clear();
    assert!(id.0.upgrade().is_none());
    assert!(a.port_live(&id, &db, &Clock(NOW)).is_none());
}

#[test]
fn fractional_seconds_follow_go_parse_and_keep_the_original_stamp() {
    let mut s = sample();
    for stamp in ["20240401T000000.123Z", "20240401T000000,123000000999Z"] {
        s.time = stamp;
        let boundary = i128::from(NOW) * 1_000_000 + 60_123_000_000;
        assert_eq!(day(&s, boundary), Some("20240401"));
        assert!(day(&s, boundary + 1).is_none());
        assert_eq!(s.time, stamp);
    }
    for bad in [
        "20240401T000000.Z",
        "20240401T000000,0xZ",
        "20240401T00000000Z",
    ] {
        s.time = bad;
        assert!(day(&s, i128::from(NOW) * 1_000_000).is_none());
    }
}
