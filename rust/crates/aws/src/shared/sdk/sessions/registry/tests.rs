use super::super::tests::stack;
use super::*;
use std::sync::atomic::{AtomicI64, AtomicU8, Ordering};
use std::time::Duration;
use tenka_sim_core::{Task, policy::Decision};
use tenka_sim_rules::sdk;

const TOKYO: &str = "ap-northeast-1";
const HOUR: i64 = 3_600_000;

/// A clock that the test moves, and random bytes that never repeat.
struct Clock(AtomicI64, AtomicU8);
impl Host for Clock {
    fn unix_millis(&self) -> i64 {
        self.0.load(Ordering::Relaxed)
    }
    fn random(&self, buf: &mut [u8]) -> Result<(), String> {
        buf.fill(self.1.fetch_add(1, Ordering::Relaxed));
        Ok(())
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn sleep(&self, _: Duration) -> Task {
        panic!()
    }
    fn spawn(&self, _: Task) {
        panic!()
    }
    fn log(&self, _: &str) {}
}

fn basic(user: &str, password: &str) -> String {
    format!("Basic {}", STANDARD.encode(format!("{user}:{password}")))
}

#[test]
fn a_password_stands_for_its_role_in_one_region_for_twelve_hours() {
    let (mut db, clock) = (stack(), Clock(AtomicI64::new(1999), AtomicU8::new(0)));
    let authority = Authority::new("fixture");
    let passwords = authority.passwords();
    let signed = |session| Verified {
        service: sdk::Service::Ecr,
        session,
        s3_signed_millis: None,
        routed: None,
    };
    let fields = [
        ("RoleArn", "arn:aws:iam::000000000000:role/TeamViewer"),
        ("RoleSessionName", "team-east"),
        ("ExternalId", "job-id"),
        ("DurationSeconds", "900"),
    ]
    .map(|(name, value)| (name.into(), value.into()));
    let fields = sdk::Fields::from(fields);
    authority
        .assume(&signed(None), &fields, &mut db, &clock)
        .unwrap();
    let role = authority
        .1
        .lock()
        .unwrap()
        .values()
        .next()
        .unwrap()
        .identity
        .clone();

    let (password, expires) = passwords
        .issue(&signed(Some(role.clone())), TOKYO, &clock)
        .unwrap();
    assert_eq!((password.len(), expires), (96, 1 + 12 * 3600));
    let enter =
        |header: &str, region: &str, db: &Connection| passwords.caller(header, region, db, &clock);
    let header = basic("AWS", &password);
    // The role session itself ended long ago. The password still works, with
    // the policy that the role has now.
    clock.0.store(11 * HOUR, Ordering::Relaxed);
    assert!(
        passwords
            .issue(&signed(Some(role)), TOKYO, &clock)
            .is_none()
    );
    let (session, policy) = enter(&header, TOKYO, &db).unwrap();
    assert_eq!(session.user_id(), "AROADD1C39C045F0849C:team-east");
    let push = (
        "ecr:PutImage",
        "arn:aws:ecr:ap-northeast-1:000000000000:repository/shop",
    );
    assert_ne!(policy.decision(push.0, push.1), Decision::Allowed);
    db.execute(
        "UPDATE identity_policies SET document=replace(replace(document,'ssm:GetParameter','ecr:PutImage'),?,?)",
        ["arn:aws:ssm:ap-northeast-1:000000000000:parameter/team/hello", push.1],
    )
    .unwrap();
    let (_, policy) = enter(&header, TOKYO, &db).unwrap();
    assert_eq!(policy.decision(push.0, push.1), Decision::Allowed);

    let last = if password.ends_with('0') { '1' } else { '0' };
    let forged = format!("{}{last}", &password[..95]);
    for wrong in [
        basic("AWS", &forged),
        basic("aws", &password),
        basic("AWS", &password[..95]),
        format!("Bearer {}", STANDARD.encode(format!("AWS:{password}"))),
        "Basic".into(),
        "Basic %%%".into(),
    ] {
        assert!(enter(&wrong, TOKYO, &db).is_none(), "{wrong}");
    }
    assert!(enter(&header, "us-east-1", &db).is_none());

    // An operator gets a password too, but no registry accepts it.
    let (operator, _) = passwords.issue(&signed(None), TOKYO, &clock).unwrap();
    assert!(enter(&basic("AWS", &operator), TOKYO, &db).is_none());

    // A later role with the same name is another role.
    let rename = |from: &str, to: &str| {
        let query = "UPDATE aws_cfn_stacks SET document=replace(document,?,?)";
        db.execute(query, [from, to]).unwrap();
    };
    rename("\"Viewer\"", "\"Later\"");
    assert!(enter(&header, TOKYO, &db).is_none());
    rename("\"Later\"", "\"Viewer\"");
    assert!(enter(&header, TOKYO, &db).is_some());
    clock.0.store(expires * 1000, Ordering::Relaxed);
    assert!(enter(&header, TOKYO, &db).is_none());
}

#[test]
fn one_simulator_keeps_a_limited_number_of_passwords() {
    let clock = Clock(AtomicI64::new(0), AtomicU8::new(0));
    let passwords = Passwords::default();
    let grant = |expires| Grant {
        secret: [0; 32],
        region: TOKYO.into(),
        session: None,
        expires,
    };
    let fill = |expires| {
        let all = (0..rules::PASSWORDS).map(|n| (format!("{n}"), grant(expires)));
        *passwords.0.lock().unwrap() = all.collect();
    };
    let operator = Verified {
        service: sdk::Service::Ecr,
        session: None,
        s3_signed_millis: None,
        routed: None,
    };
    fill(1);
    assert!(passwords.issue(&operator, TOKYO, &clock).is_none());
    fill(0);
    assert!(passwords.issue(&operator, TOKYO, &clock).is_some());
    assert_eq!(passwords.0.lock().unwrap().len(), 1);
}
