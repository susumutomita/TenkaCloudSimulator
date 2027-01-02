use super::*;
use rusqlite::Connection;
use std::sync::{Arc, Mutex};

fn fixture() -> (Database, Owner, Context, Record) {
    let db = Arc::new(Mutex::new(Connection::open_in_memory().unwrap()));
    let owner = Owner {
        account: lease::ACCOUNT.into(),
        region: "region".into(),
        deployment: "stack".into(),
        instance: "instance".into(),
        ..Default::default()
    };
    let intent = Intent {
        fence: "a".repeat(64),
        operation: 1,
        action: Action::Acquire,
        lease: String::new(),
    };
    let record = Record {
        session_image_sha256: String::new(),
        version: 1,
        intent,
        lease: "held<&>".into(),
        uuid: "uuid".into(),
        base_sha256: "base".into(),
        seed_sha256: "seed".into(),
    };
    initialize(&db, &owner).unwrap();
    (db, owner, Context::default(), record)
}
fn row(db: &Database) -> (String, Option<String>) {
    db.lock()
        .unwrap()
        .query_row(
            "SELECT intent,prepared FROM aws_ec2_vm_backend_intents",
            [],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .unwrap()
}
fn contain(r: &Record) -> Intent {
    Intent {
        fence: r.intent.fence.clone(),
        operation: 2,
        action: Action::Contain,
        lease: r.lease.clone(),
    }
}

#[test]
fn canonical_and_immutable_across_reopen_and_retirement() {
    for session in ["", "image"] {
        let (db, owner, ctx, mut r) = fixture();
        r.session_image_sha256 = session.into();
        let i = &r.intent;
        reserve(&db, &ctx, &owner, None, i, 1).unwrap();
        let expected = format!(
            r#"{{"Fence":"{}","Operation":1,"Action":"acquire","Lease":""}}"#,
            i.fence
        );
        assert_eq!(row(&db), (expected.clone(), None));
        persist_prepared(&db, &ctx, &owner, i, &r).unwrap();
        let optional = if session.is_empty() {
            ""
        } else {
            r#""sessionImageSha256":"image","#
        };
        let prepared = format!(
            r#"{{{optional}"version":1,"intent":{expected},"lease":"held\u003c\u0026\u003e","uuid":"uuid","baseSha256":"base","seedSha256":"seed"}}"#
        );
        assert_eq!(row(&db), (expected.clone(), Some(prepared.clone())));
        initialize(&db, &owner).unwrap();
        assert!(reserve(&db, &ctx, &owner, None, i, LIMIT).is_err());
        assert!(persist_prepared(&db, &ctx, &owner, i, &r).is_err());
        let stop = contain(&r);
        reserve(&db, &ctx, &owner, Some(i), &stop, 1).unwrap();
        assert!(reserve(&db, &ctx, &owner, Some(i), &stop, 1).is_err());
        let release = Intent {
            action: Action::Release,
            operation: 3,
            ..stop.clone()
        };
        reserve(&db, &ctx, &owner, Some(&stop), &release, 1).unwrap();
        assert_eq!(
            row(&db),
            (lease::canonical(&release).unwrap(), Some(prepared))
        );
    }
}
#[test]
fn quota_identity_and_cancelled_work_do_not_advance_the_record() {
    let (db, owner, ctx, r) = fixture();
    let i = &r.intent;
    let missing = Owner {
        instance: String::new(),
        ..owner.clone()
    };
    assert!(initialize(&db, &missing).is_err());
    reserve(&db, &ctx, &owner, None, i, 1).unwrap();
    let other = Owner {
        region: "different".into(),
        ..owner.clone()
    };
    assert!(reserve(&db, &ctx, &other, None, i, 1).is_err());
    assert!(persist_prepared(&db, &ctx, &other, i, &r).is_err());
    let drift = Intent {
        fence: "b".repeat(64),
        ..i.clone()
    };
    assert!(
        persist_prepared(
            &db,
            &ctx,
            &owner,
            &drift,
            &Record {
                intent: drift.clone(),
                ..r.clone()
            }
        )
        .is_err()
    );
    let mut stop = contain(&r);
    stop.fence.clone_from(&drift.fence);
    assert!(reserve(&db, &ctx, &owner, Some(&drift), &stop, 1).is_err());
    ctx.cancel();
    assert!(persist_prepared(&db, &ctx, &owner, i, &r).is_err());
    assert!(reserve(&db, &ctx, &owner, Some(i), &contain(&r), 1).is_err());
    assert_eq!(row(&db), (lease::canonical(i).unwrap(), None));
}

#[test]
fn missing_acknowledgement_never_certifies_preparation() {
    for effect in [
        "SELECT RAISE(IGNORE)",
        "UPDATE aws_ec2_vm_backend_intents SET prepared='different'",
    ] {
        let (db, owner, ctx, r) = fixture();
        let i = &r.intent;
        reserve(&db, &ctx, &owner, None, i, 1).unwrap();
        let timing = if effect.starts_with("SELECT") {
            "BEFORE"
        } else {
            "AFTER"
        };
        db.lock().unwrap().execute_batch(&format!("CREATE TRIGGER fault {timing} UPDATE OF prepared ON aws_ec2_vm_backend_intents BEGIN {effect}; END;")).unwrap();
        assert!(persist_prepared(&db, &ctx, &owner, i, &r).is_err());
        assert_eq!(
            row(&db).1,
            (timing == "AFTER").then(|| "different".to_owned())
        );
        assert!(reserve(&db, &ctx, &owner, None, i, LIMIT).is_err());
    }
}
