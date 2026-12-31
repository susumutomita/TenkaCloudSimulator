#[path = "../src/codestar_notifications.rs"]
mod notifications;
#[path = "../src/support_cases.rs"]
mod support;
use rusqlite::Connection;
use serde_json::json;
use time::macros::datetime;
fn database() -> rusqlite::Result<Connection> {
    let db = Connection::open_in_memory()?;
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))?;
    Ok(db)
}
#[test]
fn case_resolution_sweeps_only_on_commit() -> rusqlite::Result<()> {
    use support::{Error, resolve_case};
    let mut db = database()?;
    let now = datetime!(2024-02-29 00:00 UTC);
    let boundary = datetime!(2023-03-01 00:00 UTC).unix_timestamp() * 1000000;
    for (id, stamp) in [("old", boundary - 1), ("current", boundary)] {
        db.execute("INSERT INTO aws_support_cases(case_id,subject,created_us,status,language,issue_type) VALUES(?,'sample',?,'opened','ja','technical')",rusqlite::params![id,stamp])?;
    }
    let allow = |a: &str, r: &str| a == "support:ResolveCase" && r == "*";
    assert_eq!(
        resolve_case(&mut db, "author", "current", now, |_, _| false),
        Err(Error::AccessDeniedException)
    );
    assert_eq!(
        resolve_case(&mut db, "author", "old", now, allow),
        Err(Error::CaseIdNotFound)
    );
    db.execute_batch("CREATE TRIGGER skipped BEFORE UPDATE ON aws_support_cases BEGIN SELECT RAISE(IGNORE); END;")?;
    assert_eq!(
        resolve_case(&mut db, "author", "current", now, allow),
        Err(Error::Internal)
    );
    let count = |conn: &Connection| {
        conn.query_row("SELECT COUNT(*) FROM aws_support_cases", [], |r| {
            r.get::<_, i64>(0)
        })
    };
    assert_eq!(count(&db)?, 2);
    db.execute_batch("DROP TRIGGER skipped")?;
    for status in ["opened", "resolved"] {
        assert_eq!(
            resolve_case(&mut db, "author", "current", now, allow),
            Ok(json!({"initialCaseStatus":status,"finalCaseStatus":"resolved"}))
        );
    }
    assert_eq!(count(&db)?, 1);
    Ok(())
}
#[test]
fn delete_checks_scope_generation_and_result() -> rusqlite::Result<()> {
    use notifications::{Error, delete_rule};
    let mut db = database()?;
    let arn = format!(
        "arn:aws:codestar-notifications:us-east-1:000000000000:notificationrule/{}",
        "a".repeat(40)
    );
    db.execute_batch("INSERT INTO aws_catalog_resources VALUES('codecommit','us-east-1','repository','','id','repo','repo-arn','{}','{}',1,1);")?;
    db.execute("INSERT INTO aws_notification_rules VALUES(1,?,'us-east-1','test','owner','repo-arn','id',1,1,7,1,'codecommit-repository-branches-and-tags-created',NULL,'fp')",[&arn])?;
    let allow = |a: &str, r: &str| a == "codestar-notifications:DeleteNotificationRule" && r == arn;
    assert_eq!(
        delete_rule(&mut db, "owner", "us-west-2", &arn, |_, _| panic!()),
        Err(Error::ValidationException)
    );
    assert_eq!(
        delete_rule(&mut db, "other", "us-east-1", &arn, |_, _| false),
        Err(Error::AccessDeniedException)
    );
    db.execute_batch("CREATE TRIGGER ignored BEFORE DELETE ON aws_notification_rules BEGIN SELECT RAISE(IGNORE); END;")?;
    assert_eq!(
        delete_rule(&mut db, "owner", "us-east-1", &arn, allow),
        Err(Error::Internal)
    );
    db.execute_batch("DROP TRIGGER ignored")?;
    assert_eq!(
        delete_rule(&mut db, "owner", "us-east-1", &arn, allow),
        Ok(json!({"Arn":arn}))
    );
    assert_eq!(
        delete_rule(&mut db, "owner", "us-east-1", &arn, allow),
        Err(Error::ValidationException)
    );
    Ok(())
}

fn call(
    store: &mut support::Store<'_>,
    db: &mut Connection,
    op: &str,
    body: serde_json::Value,
) -> Result<serde_json::Value, support::Error> {
    store.run(
        db,
        op,
        &serde_json::to_vec(&body).unwrap(),
        |action, resource| {
            assert_eq!(action, format!("support:{op}"));
            assert_eq!(resource, "*");
            true
        },
    )
}

#[test]
fn case_history_is_scoped_and_submitted_files_survive_restart_and_expiry() -> rusqlite::Result<()> {
    use support::{Error, Store};
    let dir = tempfile::tempdir().unwrap();
    let file = dir.path().join("cases.db");
    let mut db = Connection::open(&file)?;
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))?;
    let mut issued = 0;
    let mut random = || {
        issued += 1;
        Ok(issued.to_string())
    };
    let mut store = Store {
        author: "writer",
        now: datetime!(2024-02-29 00:00:00.123456 UTC),
        paging_key: &[7; 32],
        random: &mut random,
    };
    let new = "CreateCase";
    let stage = "AddAttachmentsToSet";
    let add = "AddCommunicationToCase";
    let describe = "DescribeCases";
    let read = "DescribeAttachment";
    let history = "DescribeCommunications";
    assert_eq!(
        store.run(&mut db, new, b"{}", |_, _| false),
        Err(Error::AccessDeniedException)
    );
    assert_eq!(
        store.run(
            &mut db,
            new,
            br#"{"subject":"a","subject":"b","communicationBody":"hi"}"#,
            |_, _| true
        ),
        Err(Error::Invalid)
    );
    let attachment = json!({"fileName":"sample.bin","data":"AIH/"});
    let staged = call(
        &mut store,
        &mut db,
        stage,
        json!({"attachments":[attachment]}),
    )
    .unwrap();
    assert_eq!(staged["expiryTime"], "2024-02-29T01:00:00.123456Z");
    let set = &staged["attachmentSetId"];
    assert_eq!(
        call(
            &mut store,
            &mut db,
            stage,
            json!({"attachmentSetId":set,"attachments":[{"fileName":"empty.txt","data":""}]})
        ),
        Ok(staged.clone())
    );
    assert_eq!(
        call(
            &mut store,
            &mut db,
            stage,
            json!({"attachmentSetId":set,"attachments":[attachment,attachment]})
        ),
        Err(Error::AttachmentSetSizeLimitExceeded)
    );
    let request = json!({"subject":"合成","communicationBody":"hello","serviceCode":"sentinel-report-incident","attachmentSetId":set});
    db.execute_batch("CREATE TRIGGER skip BEFORE INSERT ON aws_support_attachments BEGIN SELECT RAISE(IGNORE); END;")?;
    assert_eq!(
        call(&mut store, &mut db, new, request.clone()),
        Err(Error::Internal)
    );
    db.execute_batch("DROP TRIGGER skip")?;
    assert_eq!(
        call(&mut store, &mut db, describe, json!({})),
        Ok(json!({"cases":[]}))
    );
    let id = call(&mut store, &mut db, new, request).unwrap()["caseId"].clone();
    let first = call(&mut store, &mut db, describe, json!({"caseIdList":[id]})).unwrap();
    let row = &first["cases"][0];
    assert_eq!(row["serviceCode"], "sentinel-report-incident");
    let files = &row["recentCommunications"]["communications"][0]["attachmentSet"];
    assert_eq!(files[1]["fileName"], "empty.txt");
    let lookup = json!({"attachmentId":files[0]["attachmentId"]});
    assert_eq!(
        call(&mut store, &mut database()?, read, lookup.clone()),
        Err(Error::AttachmentIdNotFound)
    );
    for n in 0..11 {
        assert_eq!(
            call(
                &mut store,
                &mut db,
                add,
                json!({"caseId":id,"communicationBody":format!("Note {n}")})
            ),
            Ok(json!({"result":true}))
        );
    }
    let recent =
        call(&mut store, &mut db, describe, json!({})).unwrap()["cases"][0]["recentCommunications"]
            .clone();
    assert_eq!(recent["communications"].as_array().unwrap().len(), 5);
    let older = json!({"caseId":id,"nextToken":recent["nextToken"]});
    assert_eq!(
        call(&mut store, &mut db, history, older.clone()).unwrap()["communications"][0]["body"],
        "Note 5"
    );
    store.author = "reader";
    assert_eq!(
        call(&mut store, &mut db, history, older.clone()),
        Err(Error::Invalid)
    );
    store.author = "writer";
    store.paging_key = &[8; 32];
    drop(db);
    let mut db = Connection::open(&file)?;
    assert_eq!(
        call(&mut store, &mut db, history, older),
        Err(Error::Invalid)
    );
    let out = call(
        &mut store,
        &mut db,
        history,
        json!({"caseId":id,"afterTime":"2024-02-29T00:00:00.123456001Z"}),
    )
    .unwrap();
    assert_eq!(out, json!({"communications":[]}));
    store.now += time::Duration::hours(1);
    assert_eq!(
        call(
            &mut store,
            &mut db,
            add,
            json!({"caseId":id,"communicationBody":"late","attachmentSetId":set})
        ),
        Err(Error::AttachmentSetExpired)
    );
    assert_eq!(
        call(&mut store, &mut db, history, json!({"caseId":id})).unwrap()["communications"]
            .as_array()
            .unwrap()
            .len(),
        12
    );
    assert_eq!(
        call(&mut store, &mut db, "ResolveCase", json!({"caseId":id})).unwrap()["finalCaseStatus"],
        "resolved"
    );
    assert_eq!(
        call(
            &mut store,
            &mut db,
            add,
            json!({"caseId":id,"communicationBody":"late"})
        ),
        Err(Error::Invalid)
    );
    assert_eq!(
        call(&mut store, &mut db, describe, json!({})),
        Ok(json!({"cases":[]}))
    );
    assert_eq!(
        call(&mut store, &mut db, read, lookup.clone()),
        Ok(json!({"attachment":attachment}))
    );
    store.now += time::Duration::days(366);
    assert_eq!(
        call(&mut store, &mut db, read, lookup),
        Err(Error::AttachmentIdNotFound)
    );
    Ok(())
}

#[test]
fn case_paging_keeps_its_filter_and_skips_later_inserts() -> rusqlite::Result<()> {
    let mut db = database()?;
    let mut n = 0;
    let mut random = || {
        n += 1;
        Ok(n.to_string())
    };
    let mut store = support::Store {
        author: "owner",
        now: datetime!(2025-01-01 00:00 UTC),
        paging_key: &[7; 32],
        random: &mut random,
    };
    let create = json!({"subject":"example","communicationBody":"first"});
    for _ in 0..11 {
        call(&mut store, &mut db, "CreateCase", create.clone()).unwrap();
    }
    let op = "DescribeCases";
    let page = call(
        &mut store,
        &mut db,
        op,
        json!({"maxResults":10,"includeCommunications":false}),
    )
    .unwrap();
    assert_eq!(page["cases"].as_array().unwrap().len(), 10);
    assert!(page["cases"][0].get("recentCommunications").is_none());
    call(&mut store, &mut db, "CreateCase", create).unwrap();
    let token = &page["nextToken"];
    assert_eq!(
        call(&mut store, &mut db, op, json!({"nextToken":token})),
        Err(support::Error::Invalid)
    );
    let end = call(
        &mut store,
        &mut db,
        op,
        json!({"nextToken":token,"includeCommunications":false}),
    )
    .unwrap();
    assert_eq!(end["cases"].as_array().unwrap().len(), 1);
    assert_eq!(end["cases"][0]["displayId"], "1");
    assert!(end.get("nextToken").is_none());
    assert_eq!(
        call(&mut store, &mut db, op, json!({"displayId":"01"})),
        Err(support::Error::Invalid)
    );
    Ok(())
}
