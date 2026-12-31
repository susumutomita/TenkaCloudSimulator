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
