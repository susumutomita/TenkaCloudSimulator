//! Rules that a request over HTTP does not reach quickly: the clock, the local
//! limits and the end of a form. The cases come from the tests of Go a1349057.
use super::*;
use crate::shared::schema::test_db;
use std::sync::atomic::{AtomicI64, Ordering};
use tenka_sim_core::policy::{ADMINISTRATOR, Identities, Policy};

const REGION: &str = "us-west-2";
const DAY: i64 = 24 * 60 * 60 * 1000;

/// A clock that a test sets. Each random value differs from the one before.
struct Fixed {
    now: AtomicI64,
    drawn: AtomicI64,
}

impl Host for Fixed {
    fn unix_millis(&self) -> i64 {
        self.now.load(Ordering::Relaxed)
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        let drawn = self.drawn.fetch_add(1, Ordering::Relaxed).to_le_bytes();
        bytes.fill(0);
        bytes[..8].copy_from_slice(&drawn);
        Ok(())
    }
    fn elapsed(&self) -> std::time::Duration {
        unreachable!()
    }
    fn sleep(&self, _: std::time::Duration) -> tenka_sim_core::Task {
        unreachable!()
    }
    fn spawn(&self, _: tenka_sim_core::Task) {
        unreachable!()
    }
    fn log(&self, _: &str) {
        unreachable!()
    }
}

fn fixture() -> (State, Fixed) {
    let host = Fixed {
        now: AtomicI64::new(DAY),
        drawn: AtomicI64::new(1),
    };
    (Mutex::new(test_db().unwrap()), host)
}

fn administrator(state: &State) -> Access<'static> {
    let policy = Identities::snapshot_in(&state.lock().unwrap(), ADMINISTRATOR);
    Access {
        principal: ADMINISTRATOR,
        policy: policy.unwrap(),
        decision: None,
    }
}

fn message(error: Error) -> String {
    match error {
        Error::Refused(fault) => fault.message,
        other => format!("{other:?}"),
    }
}

fn count(state: &State, of: &str) -> i64 {
    let sql = format!("SELECT count(*) FROM {of}");
    let db = state.lock().unwrap();
    db.query_row(&sql, [], |r| r.get(0)).unwrap()
}

#[test]
fn only_the_last_boundary_completes_a_form() {
    let media = b"multipart/form-data; boundary=b";
    let parse = |body: &str| form::upload(media, body.replace('\n', "\r\n").as_bytes());
    let file =
        "--b\nContent-Disposition: form-data; name=\"file\"; filename=\"a/b.txt\"\n\nhello\n";
    let expiry = "--b\nContent-Disposition: form-data; name=\"expires_in_seconds\"";
    for body in [
        file.to_owned(),
        format!("{file}--b\n"),
        format!("{file}{expiry}"),
        "--b--\n".to_owned(),
        format!("{file}{file}--b--\n"),
        format!(
            "{file}{}\n\nx\n--b--\n",
            expiry.replace("expires_in_seconds", "purpose")
        ),
    ] {
        assert!(parse(&body).is_err(), "{body}");
    }
    let upload = parse(&format!("{file}{expiry}\n\n3600\n--b--")).unwrap();
    assert_eq!(
        (
            upload.filename.as_str(),
            upload.mime.as_str(),
            upload.seconds
        ),
        ("b.txt", "text/plain", Some(3600))
    );
    assert_eq!(upload.content, b"hello");

    // The line end before a boundary that never comes does not count as content.
    let large = |bytes: usize| {
        let body = file.replace("hello\n", &"0".repeat(bytes));
        message(parse(&body).unwrap_err())
    };
    assert_eq!(large(files::FILE_BYTES), message(form::malformed()));
    assert_eq!(
        large(files::FILE_BYTES + 1),
        message(too_large(files::FILE_BYTES))
    );
}

#[test]
fn expired_bytes_go_first_and_metadata_after_thirty_days() {
    let (state, host) = fixture();
    let access = &mut administrator(&state);
    let home = workspaces::default_id(REGION);
    assert_eq!(home, "wrkspc_01SWM6Z4ILHXL6C6XEVW243K");
    let place = &mut files::Place {
        region: REGION,
        workspace: &home,
        access,
    };
    let upload = files::Upload {
        filename: "a".into(),
        mime: "text/plain".into(),
        content: b"hello".to_vec(),
        seconds: Some(3600),
    };
    files::create(&state, &host, place, upload).unwrap();
    let mut after = |milliseconds: i64| {
        host.now
            .store(DAY + 3_600_000 + milliseconds, Ordering::Relaxed);
        files::list(&state, &host, place, "", 20, &[]).unwrap();
        (
            count(&state, "aws_claude_files"),
            count(&state, "aws_claude_files WHERE content IS NOT NULL"),
        )
    };
    assert_eq!(after(-1), (1, 1));
    assert_eq!(after(0), (1, 0));
    assert_eq!(after(30 * DAY - 1), (1, 0));
    assert_eq!(after(30 * DAY), (0, 0));
}

#[test]
fn local_limits_count_active_and_stored_workspaces() {
    let (state, host) = fixture();
    let access = &mut administrator(&state);
    let fill = |from: i64, to: i64, archived: Option<i64>| {
        let sql = "WITH RECURSIVE n(i) AS (SELECT ?1 UNION ALL SELECT i+1 FROM n WHERE i<?2)
            INSERT INTO aws_claude_workspaces(id,region,name,color,compartment,tags,created_ms,archived_ms)
            SELECT 'wrkspc_'||i,'us-west-2','n','#000000','c','{}',1,?3 FROM n";
        let db = state.lock().unwrap();
        db.execute(sql, rusqlite::params![from, to, archived])
            .unwrap();
    };
    let mut create = || {
        let change = workspaces::Change {
            name: Some("one more".into()),
            ..Default::default()
        };
        workspaces::create(&state, &host, REGION, change, access)
            .map(|_| ())
            .map_err(message)
    };
    fill(1, workspaces::LIMIT - 1, None);
    assert_eq!(create(), Ok(()));
    assert_eq!(create(), Err("Workspace limit reached".into()));
    let archive = "UPDATE aws_claude_workspaces SET archived_ms=1";
    state.lock().unwrap().execute(archive, []).unwrap();
    fill(workspaces::LIMIT, workspaces::RECORDS - 2, Some(1));
    assert_eq!(create(), Ok(()));
    assert!(create().unwrap_err().contains("at most 5000 workspaces"));
}

#[test]
fn a_cursor_stays_valid_when_its_own_id_is_not_listed() {
    let ids = [("a", true), ("b", false), ("c", true), ("d", true)];
    for (after, before, limit, expected) in [
        ("", "", 2, (vec!["a", "c"], true)),
        ("b", "", 2, (vec!["c", "d"], false)),
        ("", "d", 1, (vec!["c"], true)),
        ("", "b", 1, (vec!["a"], false)),
        ("d", "", 1, (vec![], false)),
    ] {
        let found = workspaces::window(&ids, after, before, limit).unwrap();
        assert_eq!(found, expected, "after {after} before {before}");
    }
    assert!(workspaces::window(&ids, "x", "", 1).is_err());
    assert!(workspaces::window(&ids, "a", "d", 1).is_err());
}

/// The service knows the tags of a workspace only. A Deny on anything else must
/// hold, in a permissions boundary too.
#[test]
fn a_deny_on_an_unknown_value_holds_in_a_policy_and_in_its_boundary() {
    let allow = r#"{"Effect":"Allow","Action":"aws-external-anthropic:*","Resource":"arn:aws:aws-external-anthropic:us-west-2:000000000000:workspace/*","Condition":{"StringEquals":{"aws:ResourceTag/Environment":"production"}}}"#;
    let deny = |test: &str| {
        format!(
            r#"{allow},{{"Effect":"Deny","Action":"aws-external-anthropic:GetWorkspace","Resource":"*","Condition":{test}}}"#
        )
    };
    let user = deny(r#"{"StringLike":{"aws:userid":"*"}}"#);
    let owner = deny(r#"{"StringEquals":{"aws:ResourceTag/Environment":"${aws:userid}"}}"#);
    let (state, _) = fixture();
    let decide = |statements: &str, boundary: &str, tag: &str| {
        let text = format!(
            r#"{{"Version":"2012-10-17","Statement":[{statements}],"Boundary":[{boundary}]}}"#
        );
        let policy = Policy::parse_role(text.as_bytes()).unwrap();
        let mut db = state.lock().unwrap();
        Identities::new(&mut db).set("learner", &policy).unwrap();
        let mut access = Access {
            principal: "learner",
            policy: Identities::snapshot_in(&db, "learner").unwrap(),
            decision: None,
        };
        let tags = BTreeMap::from([("Environment".to_owned(), tag.to_owned())]);
        let arn = workspaces::arn(REGION, "wrkspc_1");
        let admitted = access.check("GetWorkspace", &arn, &tags).is_ok();
        assert_eq!(access.decision == Some(Decision::Allowed), admitted);
        admitted
    };
    assert!(decide(allow, allow, "production"));
    assert!(!decide(allow, allow, "test"));
    for unknown in [&user, &owner] {
        assert!(!decide(unknown, allow, "production"));
        assert!(!decide(allow, unknown, "production"));
    }
}
