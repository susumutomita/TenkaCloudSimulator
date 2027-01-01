use super::*;
use lease::{Owner, State};
use rusqlite::Connection;
use std::sync::{Arc, Mutex};
use tenka_sim_guest::{
    command::DurableState,
    lease::{Action, Intent as Acquisition},
};

pub(super) fn fixture() -> (Database, Context, Command) {
    let db = Arc::new(Mutex::new(Connection::open_in_memory().unwrap()));
    initialize(&db).unwrap();
    db.lock()
        .unwrap()
        .execute_batch(include_str!(
            "../../../../../generated/schema/source-aws_ssm_commands.sql"
        ))
        .unwrap();
    let owner = Owner {
        account: lease::ACCOUNT.into(),
        region: "r".into(),
        instance: "i".into(),
        deployment: "stack".into(),
        ..Default::default()
    };
    let held = Lease {
        owner: owner.clone(),
        intent: Acquisition {
            fence: "a".repeat(64),
            operation: 1,
            action: Action::Acquire,
            lease: "held".into(),
        },
        state: State::Held,
    };
    let mut command = Command {
        command_id: "12345678-1234-4000-9000-123456789abc".into(),
        authority: Authority {
            account: owner.account,
            region: owner.region,
            deployment: owner.deployment,
            principal: "local".into(),
        },
        request: Request {
            document_name: "AWS-RunShellScript".into(),
            instance_ids: vec![owner.instance],
            parameters: [("commands".into(), vec!["inert sample".into()])].into(),
            comment: "<&>\u{2028}".into(),
            timeout_seconds: 30,
        },
        requested_at: 42,
        targets: vec![Target {
            lease: held,
            intent: Intent {
                token: "b".repeat(64),
                ..Default::default()
            },
            observation: Observed::default(),
        }],
    };
    let digest = command.digest().unwrap();
    let t = &mut command.targets[0];
    let i = Intent {
        token: t.intent.token.clone(),
        command: command.command_id.clone(),
        lease: "held".into(),
        lease_fence: t.lease.intent.fence.clone(),
        script_json: r#"["inert sample"]"#.into(),
        request: digest,
        timeout_seconds: 30,
        requested_at: 42,
    };
    t.intent = i.clone();
    t.observation.intent = i;
    (db, Context::default(), command)
}

#[test]
fn admitted_requires_the_exact_authorized_target_and_canonical_record() {
    let (db, ctx, c) = fixture();
    let raw = lease::canonical(&c).unwrap();
    assert!(raw.contains(r#"\u003c\u0026\u003e\u2028"#));
    let i = &c.targets[0].intent;
    db.lock()
        .unwrap()
        .execute(
            "INSERT INTO aws_ssm_commands VALUES(?,?)",
            params![c.command_id, raw],
        )
        .unwrap();
    assert!(admitted(&db, &ctx, i).unwrap() == c.targets[0].lease);
    let mut stale = i.clone();
    stale.lease_fence = "0".repeat(64);
    assert!(admitted(&db, &ctx, &stale).is_err());
    for value in [
        raw.replace("local", "other"),
        raw.replace("held", "unknown"),
        raw.replace("AWS-RunShellScript", "unknown"),
        format!(" {raw}"),
        raw.replace(r#"\u003c"#, "<"),
    ] {
        db.lock()
            .unwrap()
            .execute("UPDATE aws_ssm_commands SET record=?", [value])
            .unwrap();
        assert!(admitted(&db, &ctx, i).is_err());
    }
}

#[test]
fn bounded_reservation_and_compare_exchange_are_durable() {
    let (db, ctx, c) = fixture();
    let initial = &c.targets[0].observation;
    let key = &initial.intent.token;
    transaction(&db, &ctx, |tx| {
        assert!(tx.intent(key)?.is_none());
        tx.insert_bounded(initial, 1)
    })
    .unwrap();
    initialize(&db).unwrap();
    let mut extra = initial.clone();
    extra.intent.token = "c".repeat(64);
    assert!(transaction(&db, &ctx, |tx| tx.insert_bounded(&extra, 1)).is_err());
    let next = Observed {
        state: DurableState::InProgress,
        started_at: 99,
        ..initial.clone()
    };
    transaction(&db, &ctx, |tx| {
        assert!(tx.intent(key)?.as_ref() == Some(&initial.intent));
        assert!(tx.read(key)?.1 == *initial);
        tx.update_if_current(initial, &next)
    })
    .unwrap();
    let done = Observed {
        state: DurableState::Success,
        finished_at: 100,
        stdout: "ok<&>".into(),
        ..next.clone()
    };
    assert!(transaction(&db, &ctx, |tx| tx.update_if_current(initial, &done)).is_err());
    transaction(&db, &ctx, |tx| tx.update_if_current(&next, &done)).unwrap();
    assert!(transaction(&db, &ctx, |tx| tx.update_if_current(&done, &next)).is_err());
    assert!(transaction(&db, &ctx, |tx| tx.read(key)).unwrap().1 == done);
}

#[test]
fn ignored_writes_and_cancellation_roll_back() {
    let (db, ctx, c) = fixture();
    let initial = &c.targets[0].observation;
    db.lock().unwrap().execute_batch("CREATE TRIGGER ignored BEFORE INSERT ON aws_canonical_commands BEGIN SELECT RAISE(IGNORE); END").unwrap();
    assert!(transaction(&db, &ctx, |tx| tx.insert_bounded(initial, 1)).is_err());
    db.lock()
        .unwrap()
        .execute_batch("DROP TRIGGER ignored")
        .unwrap();
    assert!(
        transaction(&db, &ctx, |tx| {
            tx.insert_bounded(initial, 1)?;
            ctx.cancel();
            Ok(())
        })
        .is_err()
    );
    assert!(
        transaction(&db, &Context::default(), |tx| tx
            .intent(&initial.intent.token))
        .unwrap()
        .is_none()
    );
}

#[test]
fn corrupt_observation_is_never_interpreted_as_authoritative() {
    let (db, ctx, c) = fixture();
    let initial = &c.targets[0].observation;
    let key = &initial.intent.token;
    transaction(&db, &ctx, |tx| tx.insert_bounded(initial, 1)).unwrap();
    for raw in [
        format!("{} ", lease::canonical(initial).unwrap()),
        "x".repeat(MAX_BYTES + 1),
        lease::canonical(initial)
            .unwrap()
            .replace("Unknown", "Success"),
    ] {
        db.lock()
            .unwrap()
            .execute("UPDATE aws_canonical_commands SET observation=?", [raw])
            .unwrap();
        assert!(transaction(&db, &ctx, |tx| tx.read(key)).is_err());
        assert!(
            transaction(&db, &ctx, |tx| tx.intent(key))
                .unwrap()
                .is_some()
        );
    }
    db.lock()
        .unwrap()
        .execute("UPDATE aws_canonical_commands SET intent=intent || ' '", [])
        .unwrap();
    assert!(transaction(&db, &ctx, |tx| tx.intent(key)).is_err());
}

// Go 0044818b admittedIntent + persist, same synthetic request and clock.
// Compare the authorized lease and both SQLite records at each step.
#[test]
fn go_admission_and_observation_rows() -> Result<()> {
    use sha2::{Digest, Sha256};
    let (db, ctx, c) = fixture();
    let initial = &c.targets[0].observation;
    db.lock().unwrap().execute(
        "INSERT INTO aws_ssm_commands VALUES(?,?)",
        params![c.command_id, lease::canonical(&c)?],
    )?;
    let accepted = admitted(&db, &ctx, &initial.intent)?;
    let mut output = lease::canonical(&accepted)?;
    output.push('\n');
    let mut capture = || -> Result<()> {
        let row=db.lock().unwrap().query_row(
            "SELECT record,token,intent,observation FROM aws_ssm_commands CROSS JOIN aws_canonical_commands",
            [],|row|(0..4).map(|i|row.get::<_,String>(i)).collect::<rusqlite::Result<Vec<_>>>())?;
        output.push_str(&lease::canonical(&row)?);
        output.push('\n');
        Ok(())
    };
    transaction(&db, &ctx, |tx| tx.insert_bounded(initial, 1024))?;
    capture()?;
    let running = Observed {
        state: DurableState::InProgress,
        started_at: 99,
        ..initial.clone()
    };
    transaction(&db, &ctx, |tx| tx.update_if_current(initial, &running))?;
    capture()?;
    let done = Observed {
        state: DurableState::Success,
        finished_at: 100,
        stdout: "ok<&>".into(),
        ..running.clone()
    };
    transaction(&db, &ctx, |tx| tx.update_if_current(&running, &done))?;
    capture()?;
    let digest = Sha256::digest(output)
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect::<String>();
    assert_eq!(
        digest,
        "bfca0d405cd9b12b2447321a1a463c3ffe5c683f6b59ecc9a92ec7aa3bf5da55"
    );
    Ok(())
}
