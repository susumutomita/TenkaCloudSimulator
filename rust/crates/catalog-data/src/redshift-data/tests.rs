use super::*;

#[test]
fn literal_evaluation_separates_failed_jobs_from_refused_submissions() {
    let (cols, syntax) = input::parse(" select -2147483648 AS low, 2147483647 as HIGH; ").unwrap();
    assert!(syntax.is_none());
    assert_eq!((cols[0].value, cols[1].value), (i32::MIN, i32::MAX));
    assert_eq!(cols[1].name, "high");
    let (_, syntax) = input::parse("SELECT 1 AS From, 2 AS Table").unwrap();
    assert_eq!(syntax.as_deref(), Some("syntax error at or near \"From\""));
    for sql in [
        "select 2147483648",
        "select 1.0",
        "select 1 from users",
        "select 1;select 2",
        "select 1 as 1",
    ] {
        assert!(input::parse(sql).is_err(), "{sql}");
    }
    let full = format!("select {}1", "1,".repeat(1599));
    assert_eq!(input::parse(&full).unwrap().0.len(), 1600);
    assert!(input::parse(&format!("{full},1")).is_err());
    assert!(input::parse(&format!("select 1{}", " ".repeat(200 * 1024))).is_err());
}

#[test]
fn tokens_expire_before_statements_and_cleanup_is_regional_and_atomic() {
    let mut db = rusqlite::Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    for region in ["west", "east"] {
        db.execute(
            "INSERT INTO aws_redshift_data_statements(
             id,region,principal,cluster,database,db_user,query,status,result,
             result_rows,created_ms,updated_ms,client_token,fingerprint)
             VALUES(?1,?1,'a','app','dev','admin','SELECT 1','FINISHED','[]',1,0,0,'test','f')",
            [region],
        )
        .unwrap();
    }
    let counts = |db: &rusqlite::Connection| {
        db.query_row(
            "SELECT count(*),count(client_token) FROM aws_redshift_data_statements",
            [],
            |r| Ok((r.get::<_, i64>(0)?, r.get::<_, i64>(1)?)),
        )
        .unwrap()
    };
    let tx = db.transaction().unwrap();
    write::expire(&tx, "west", 8 * HOUR - 1).unwrap();
    assert_eq!(counts(&tx), (2, 2));
    write::expire(&tx, "west", 8 * HOUR).unwrap();
    assert_eq!(counts(&tx), (2, 1));
    write::expire(&tx, "west", 24 * HOUR - 1).unwrap();
    assert_eq!(counts(&tx), (2, 1));
    write::expire(&tx, "west", 24 * HOUR).unwrap();
    assert_eq!(counts(&tx), (1, 1));
    tx.rollback().unwrap();
    assert_eq!(counts(&db), (2, 2));
}

#[test]
fn stored_failures_quote_nonprinting_characters_like_the_catalog() {
    assert_eq!(
        write::failure_reason("a\u{a0}b", "dev", "other", "dbadmin", None).as_deref(),
        Some(r#"database "a\u00a0b" does not exist"#)
    );
    assert_eq!(
        write::failure_reason("dev", "dev", "x\u{200b}y", "dbadmin", None).as_deref(),
        Some(r#"user "x\u200by" does not exist"#)
    );
}
