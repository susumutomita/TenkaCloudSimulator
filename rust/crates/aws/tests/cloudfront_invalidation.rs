#[path = "../src/cloudfront_invalidation.rs"]
mod cf;
use cf::{Error, run};
use rusqlite::Connection;
const D: &str = "D0123456789abcdef01234567";
const I: &str = "I0123456789abcdef01234567";
const XML: &str = r#"<InvalidationBatch xmlns="http://cloudfront.amazonaws.com/doc/2020-05-31/"><Paths><Quantity>1</Quantity><Items><Path>/a.txt</Path></Items></Paths><CallerReference>r&amp;1</CallerReference></InvalidationBatch>"#;
fn permit(action: &str, arn: &str) -> bool {
    assert!(matches!(
        action,
        "cloudfront:CreateInvalidation" | "cloudfront:GetInvalidation"
    ));
    arn == format!("arn:aws:cloudfront::000000000000:distribution/{D}")
}
#[test]
fn wire_rejections_precede_storage() {
    let mut db = Connection::open_in_memory().unwrap();
    for body in [
        XML.replace("/a.txt", "/../a"),
        XML.replace("Quantity>1", "Quantity>2"),
        XML.replace("a.txt", "a*"),
        XML.replace("r&amp;1", " "),
        XML.replace("2020", "2021"),
        XML.replace("<Paths>", "<Paths extra='1'>"),
        XML.replace("</Items>", "<Path>/a.txt</Path></Items>")
            .replace("Quantity>1", "Quantity>2"),
        XML.replace("<Items>", "<Items/><Items>"),
        " ".repeat(32769),
    ] {
        assert_eq!(
            run(&mut db, D, None, body.as_bytes(), permit, || panic!()).unwrap_err(),
            Error::InvalidArgument
        );
    }
    assert_eq!(
        run(&mut db, D, None, b"", |_, _| false, || panic!()).unwrap_err(),
        Error::AccessDenied
    );
}
#[test]
fn cache_and_receipt_commit_together_and_replay_survives_restart() -> rusqlite::Result<()> {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path())?;
    let tx = db.transaction()?;
    tx.execute_batch(include_str!("../../../generated/schema/default.sql"))?;
    let document = serde_json::json!({"Id":D,"ARN":format!("arn:aws:cloudfront::000000000000:distribution/{D}"),"DistributionConfig":{"CallerReference":"c"}});
    tx.execute(
        "INSERT INTO aws_cloudfront_distributions VALUES(?,'c','v','bucket','t','us-east-1',?)",
        [D, &document.to_string()],
    )?;
    let insert =
        "INSERT INTO aws_cloudfront_cache VALUES(?,'v','actor',?,100,0,'text/plain','etag',X'01')";
    for key in ["a.txt", "b.txt"] {
        tx.execute(insert, [D, key])?;
    }
    tx.commit()?;
    let count = |db: &Connection| {
        db.query_row("SELECT count(*) FROM aws_cloudfront_cache", [], |r| {
            r.get::<_, i64>(0)
        })
        .unwrap()
    };
    for table in [
        "DELETE ON aws_cloudfront_cache",
        "INSERT ON aws_cloudfront_invalidations",
    ] {
        db.execute_batch(&format!(
            "CREATE TRIGGER ignored BEFORE {table} BEGIN SELECT RAISE(IGNORE); END;"
        ))?;
        assert_eq!(
            run(&mut db, D, None, XML.as_bytes(), permit, || Ok((
                I.into(),
                "2026-01-01T00:00:00Z".into()
            )))
            .unwrap_err(),
            Error::Internal
        );
        db.execute_batch("DROP TRIGGER ignored")?;
        assert_eq!(count(&db), 2);
    }
    let first = run(&mut db, D, None, XML.as_bytes(), permit, || {
        Ok((I.into(), "2026-01-01T00:00:00Z".into()))
    })
    .unwrap();
    assert_eq!(count(&db), 1);
    db.execute(insert, [D, "a.txt"])?;
    drop(db);
    let mut db = Connection::open(file.path())?;
    for (key, body) in [(Some(I), ""), (None, XML)] {
        let result = run(&mut db, D, key, body.as_bytes(), permit, || panic!()).unwrap();
        let xml = result.xml();
        assert_eq!(xml, first.xml());
        assert!(xml.contains("<CallerReference>r&amp;1</CallerReference>"));
        assert!(
            roxmltree::Document::parse(&xml)
                .unwrap()
                .descendants()
                .filter(|n| n.is_element())
                .all(|n| n.tag_name().namespace()
                    == Some("http://cloudfront.amazonaws.com/doc/2020-05-31/"))
        );
        assert_eq!(
            serde_json::to_value(result).unwrap(),
            serde_json::to_value(&first).unwrap()
        );
    }
    let all = XML.replace("/a.txt", "/*");
    assert_eq!(
        run(&mut db, D, None, all.as_bytes(), permit, || panic!()).unwrap_err(),
        Error::InvalidationBatchAlreadyExists
    );
    assert_eq!(count(&db), 2);
    run(
        &mut db,
        D,
        None,
        all.replace("r&amp;1", "next").as_bytes(),
        permit,
        || Ok((I.replace('0', "f"), "2026-01-02T00:00:00Z".into())),
    )
    .unwrap();
    assert_eq!(count(&db), 0);
    Ok(())
}
