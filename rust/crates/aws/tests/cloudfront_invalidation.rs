use cf::{Error, run};
use rusqlite::Connection;
use tenka_sim_aws::cloudfront as cf;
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

#[test]
fn native_receipt_location_policy_and_error_xml() {
    use tenka_sim_core::policy::{ADMINISTRATOR, Identities, Policy};
    let mut db = Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    let arn = format!("arn:aws:cloudfront::000000000000:distribution/{D}");
    let doc = serde_json::json!({"Id":D,"ARN":arn,"DistributionConfig":{"CallerReference":"c"}});
    db.execute(
        "INSERT INTO aws_cloudfront_distributions VALUES(?,'c','v','bucket','t','us-east-1',?)",
        [D, &doc.to_string()],
    )
    .unwrap();
    let policy=Policy::parse(br#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"cloudfront:GetInvalidation","Resource":"*"}]}"#).unwrap();
    Identities::new(&mut db).set("reader", &policy).unwrap();
    let path = format!("/2020-05-31/distribution/{D}/invalidation");
    let req = http::Request::post(&path)
        .body(XML.as_bytes().to_vec())
        .unwrap();
    let denied = cf::http_api::serve(&mut db, &req, "reader", || panic!());
    assert_eq!(denied.status(), 403);
    assert_eq!(denied.headers()["x-simulator-iam-decision"], "implicitDeny");
    assert!(!denied.headers().contains_key("location"));
    let post = cf::http_api::serve(&mut db, &req, ADMINISTRATOR, || {
        Ok((I.into(), "2026-01-01T00:00:00Z".into()))
    });
    // Go cfInvalidation with a fixed clock and ID, encoded by encoding/xml and encoding/json.
    let expected_xml = r#"<?xml version="1.0" encoding="UTF-8"?>
<Invalidation xmlns="http://cloudfront.amazonaws.com/doc/2020-05-31/"><Id>I0123456789abcdef01234567</Id><Status>Completed</Status><CreateTime>2026-01-01T00:00:00Z</CreateTime><InvalidationBatch xmlns="http://cloudfront.amazonaws.com/doc/2020-05-31/"><Paths><Quantity>1</Quantity><Items><Path>/a.txt</Path></Items></Paths><CallerReference>r&amp;1</CallerReference></InvalidationBatch></Invalidation>"#;
    assert_eq!(post.body(), expected_xml.as_bytes());
    let stored: String = db
        .query_row(
            "SELECT document FROM aws_cloudfront_invalidations WHERE id=?",
            [I],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(
        stored,
        r#"{"Id":"I0123456789abcdef01234567","Status":"Completed","CreateTime":"2026-01-01T00:00:00Z","InvalidationBatch":{"Paths":{"Quantity":1,"Items":["/a.txt"]},"CallerReference":"r\u00261"}}"#
    );
    assert_eq!(post.status(), 201);
    assert_eq!(post.headers()["location"], format!("{path}/{I}"));
    assert_eq!(post.headers()["content-type"], "application/xml");
    let get = http::Request::get(post.headers()["location"].to_str().unwrap())
        .body(vec![])
        .unwrap();
    let read = cf::http_api::serve(&mut db, &get, "reader", || panic!());
    assert_eq!(read.status(), 200);
    assert_eq!(read.body(), post.body());
    let invalid = http::Request::get(format!("{path}/{I}?unexpected"))
        .body(vec![])
        .unwrap();
    let err = cf::http_api::serve(&mut db, &invalid, "reader", || panic!());
    assert_eq!(err.status(), 400);
    assert!(String::from_utf8_lossy(err.body()).contains("<Code>InvalidArgument</Code>"));
}

fn viewer_db(db: &Connection, ttl: i64) {
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    let doc = serde_json::json!({"Id":D,"ARN":format!("arn:aws:cloudfront::000000000000:distribution/{D}"),"DistributionConfig":{"CallerReference":"c","Enabled":true,"DefaultCacheBehavior":{"DefaultTTL":ttl}}});
    db.execute(
        "INSERT INTO aws_cloudfront_distributions VALUES(?,'c','v','bucket','t','us-east-1',?)",
        [D, &doc.to_string()],
    )
    .unwrap();
    db.execute_batch(
        "INSERT INTO buckets VALUES('bucket','us-east-1','t');
        INSERT INTO objects VALUES('bucket','a.txt','text/plain','v1','t',X'616263');",
    )
    .unwrap();
}
fn read(db: &mut Connection, method: &str, user: &str, now: i64) -> http::Response<Vec<u8>> {
    let req = http::Request::builder()
        .method(method)
        .uri(format!(
            "/_simulator/cloudfront/distributions/{D}/objects/a.txt"
        ))
        .body(vec![])
        .unwrap();
    cf::viewer::serve(db, &req, user, now * 1_000_000_000)
}

#[test]
fn viewer_rechecks_access_and_origin_even_on_hits() {
    use tenka_sim_core::policy::{ADMINISTRATOR, Identities, Policy};
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    viewer_db(&db, 10);
    let policy=Policy::parse(br#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["cloudfront:GetDistribution","s3:GetObject"],"Resource":"*"}]}"#).unwrap();
    Identities::new(&mut db).set("reader", &policy).unwrap();
    let first = read(&mut db, "GET", "reader", 100);
    assert_eq!(first.body(), b"abc");
    assert_eq!(
        first.headers()["x-cache"],
        "Miss from local CloudFront simulator"
    );
    db.execute("UPDATE objects SET data=X'78',etag='v2'", [])
        .unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let hit = read(&mut db, "HEAD", "reader", 109);
    assert_eq!(hit.headers()["age"], "9");
    assert_eq!(hit.headers()["content-length"], "3");
    assert_eq!(hit.headers()["etag"], "v1");
    assert!(hit.body().is_empty());
    assert_eq!(read(&mut db, "GET", ADMINISTRATOR, 109).body(), b"x");
    assert_eq!(read(&mut db, "GET", "reader", 109).body(), b"abc");
    let revoked=Policy::parse(br#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"cloudfront:GetDistribution","Resource":"*"}]}"#).unwrap();
    Identities::new(&mut db).set("reader", &revoked).unwrap();
    assert_eq!(read(&mut db, "GET", "reader", 109).status(), 403);
    Identities::new(&mut db).set("reader", &policy).unwrap();
    assert_eq!(read(&mut db, "GET", "reader", 110).body(), b"x");
    db.execute("UPDATE buckets SET created='later'", [])
        .unwrap();
    assert_eq!(read(&mut db, "GET", "reader", 111).status(), 404);
    db.execute("UPDATE buckets SET created='t'", []).unwrap();
    db.execute("UPDATE objects SET data=X'79'", []).unwrap();
    assert_eq!(read(&mut db, "GET", "reader", 109).body(), b"y");
    run(&mut db, D, None, XML.as_bytes(), permit, || {
        Ok((I.into(), "2026-01-01T00:00:00Z".into()))
    })
    .unwrap();
    assert_eq!(
        read(&mut db, "GET", "reader", 110).headers()["x-cache"],
        "Miss from local CloudFront simulator"
    );
}

#[test]
fn viewer_bounds_and_failed_eviction_leave_no_partial_state() {
    use tenka_sim_core::policy::ADMINISTRATOR as ADMIN;
    let mut db = Connection::open_in_memory().unwrap();
    viewer_db(&db, 0);
    for (path, header) in [
        ("a.txt?", "accept"),
        ("a.txt", "range"),
        ("a.txt", "if-match"),
        ("a%2Etxt", "accept"),
    ] {
        let req = http::Request::get(format!(
            "/_simulator/cloudfront/distributions/{D}/objects/{path}"
        ))
        .header(header, "x")
        .body(vec![])
        .unwrap();
        assert_eq!(cf::viewer::serve(&mut db, &req, ADMIN, 0).status(), 400);
    }
    let count = |db: &Connection| {
        db.query_row("SELECT count(*) FROM aws_cloudfront_cache", [], |r| {
            r.get::<_, i64>(0)
        })
        .unwrap()
    };
    assert_eq!(read(&mut db, "GET", ADMIN, 1).status(), 200);
    assert_eq!(count(&db), 0);
    db.execute_batch("UPDATE aws_cloudfront_distributions SET document=json_set(document,'$.DistributionConfig.DefaultCacheBehavior.DefaultTTL',10);
    UPDATE objects SET data=zeroblob(1048577);").unwrap();
    assert_eq!(read(&mut db, "GET", ADMIN, 1).status(), 502);
    db.execute("UPDATE objects SET data=zeroblob(1048576)", [])
        .unwrap();
    assert_eq!(read(&mut db, "HEAD", ADMIN, 1).status(), 200);
    for table in ["DELETE", "INSERT"] {
        db.execute_batch(&format!("CREATE TRIGGER ignored BEFORE {table} ON aws_cloudfront_cache BEGIN SELECT RAISE(IGNORE); END;")).unwrap();
        assert_eq!(read(&mut db, "GET", ADMIN, 11).status(), 500);
        assert_eq!(count(&db), 1);
        assert_eq!(read(&mut db, "HEAD", ADMIN, 10).headers()["age"], "9");
        db.execute_batch("DROP TRIGGER ignored").unwrap();
    }
    db.execute_batch("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<127)
        INSERT INTO aws_cloudfront_cache SELECT distribution,revision,principal,'key'||i,expires,inserted,content_type,etag,X'01' FROM aws_cloudfront_cache,n;
        UPDATE aws_cloudfront_distributions SET revision='other';").unwrap();
    assert_eq!(read(&mut db, "GET", ADMIN, 10).status(), 503);
    assert_eq!(count(&db), 128);
    db.execute_batch("DELETE FROM aws_cloudfront_cache WHERE object_key LIKE 'key%';
        WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<31)
        INSERT INTO aws_cloudfront_cache SELECT distribution,revision,principal,'key'||i,expires,inserted,content_type,etag,data FROM aws_cloudfront_cache,n;").unwrap();
    assert_eq!(count(&db), 32);
    assert_eq!(read(&mut db, "GET", ADMIN, 10).status(), 503);
    assert_eq!(read(&mut db, "GET", ADMIN, 11).status(), 200);
    assert_eq!(count(&db), 1);
}

#[test]
fn distribution_revisions_control_cached_content_and_cleanup() {
    use cf::distributions::{Fresh, serve};
    use tenka_sim_core::policy::ADMINISTRATOR;
    const ROOT: &str = "/2020-05-31/distribution";
    const CONFIG: &str = concat!(
        r#"<DistributionConfig xmlns="http://cloudfront.amazonaws.com/doc/2020-05-31/"><CallerReference>one</CallerReference>"#,
        "<Origins><Quantity>1</Quantity><Items><Origin><Id>local</Id><DomainName>bucket.s3.amazonaws.com</DomainName>",
        "<S3OriginConfig><OriginAccessIdentity/></S3OriginConfig></Origin></Items></Origins>",
        "<DefaultCacheBehavior><TargetOriginId>local</TargetOriginId><ViewerProtocolPolicy>allow-all</ViewerProtocolPolicy>",
        "<AllowedMethods><Quantity>2</Quantity><Items><Method>GET</Method><Method>HEAD</Method></Items>",
        "<CachedMethods><Quantity>2</Quantity><Items><Method>HEAD</Method><Method>GET</Method></Items></CachedMethods></AllowedMethods>",
        "<ForwardedValues><QueryString>false</QueryString><Cookies><Forward>none</Forward></Cookies></ForwardedValues>",
        "<MinTTL>0</MinTTL><DefaultTTL>60</DefaultTTL><MaxTTL>60</MaxTTL></DefaultCacheBehavior>",
        "<Comment>test &amp; verify</Comment><Enabled>true</Enabled></DistributionConfig>"
    );
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    db.execute_batch(
        "INSERT INTO buckets VALUES('bucket','us-east-1','t');
 INSERT INTO objects VALUES('bucket','a.txt','text/plain','v1','t',X'616263');",
    )
    .unwrap();
    let call =
        |db: &mut Connection, method: &str, path: &str, body: &str, etag: &str, code: u16| {
            let request = http::Request::builder()
                .method(method)
                .uri(path)
                .header("if-match", etag)
                .body(body.as_bytes().to_vec())
                .unwrap();
            let reply = serve(db, &request, ADMINISTRATOR, || {
                Ok(Fresh {
                    id: if body.contains(">two<") {
                        "D111111111111111111111111".into()
                    } else {
                        D.into()
                    },
                    revision: if method == "POST" {
                        "first".into()
                    } else {
                        "second".into()
                    },
                    modified: "2026-01-01T00:00:00Z".into(),
                })
            });
            assert_eq!(
                reply.status(),
                code,
                "{method} {path} {}",
                String::from_utf8_lossy(reply.body())
            );
            reply
        };
    let path = format!("{ROOT}/{D}");
    let config = format!("{path}/config");
    call(
        &mut db,
        "POST",
        ROOT,
        &CONFIG.replace("60</MaxTTL>", "59</MaxTTL>"),
        "",
        400,
    );
    call(
        &mut db,
        "POST",
        ROOT,
        &CONFIG.replace("<Comment>", "<Extra/><Comment>"),
        "",
        400,
    );
    call(
        &mut db,
        "POST",
        ROOT,
        &CONFIG.replace("bucket.s3", "missing.s3"),
        "",
        404,
    );
    let created = call(&mut db, "POST", ROOT, CONFIG, "", 201);
    assert_eq!(created.headers()["location"], path);
    assert_eq!(created.headers()["etag"], "first");
    call(&mut db, "POST", ROOT, CONFIG, "", 409);
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    assert_eq!(
        call(&mut db, "GET", &path, "", "", 200).body(),
        created.body()
    );
    let fetched = call(&mut db, "GET", &config, "", "", 200);
    let xml = std::str::from_utf8(fetched.body()).unwrap();
    assert!(xml.contains("test &amp; verify"));
    call(
        &mut db,
        "POST",
        ROOT,
        &CONFIG.replace(">one<", ">two<"),
        "",
        201,
    );
    let page = call(&mut db, "GET", &format!("{ROOT}?MaxItems=1"), "", "", 200);
    assert!(
        String::from_utf8_lossy(page.body()).contains(&format!("<NextMarker>{D}</NextMarker>"))
    );
    let page = call(&mut db, "GET", &format!("{ROOT}?Marker={D}"), "", "", 200);
    assert!(
        String::from_utf8_lossy(page.body())
            .contains("<IsTruncated>false</IsTruncated><Quantity>1</Quantity>")
    );
    call(&mut db, "DELETE", &path, "", "first", 409);
    assert_eq!(read(&mut db, "GET", ADMINISTRATOR, 100).body(), b"abc");
    db.execute("UPDATE objects SET data=X'646566',etag='v2'", [])
        .unwrap();
    call(&mut db, "PUT", &config, xml, "wrong", 412);
    call(&mut db, "PUT", &config, xml, "", 400);
    assert_eq!(read(&mut db, "GET", ADMINISTRATOR, 101).body(), b"abc");
    let disabled = xml.replace("<Enabled>true", "<Enabled>false");
    db.execute_batch("CREATE TRIGGER ignore_save BEFORE UPDATE ON aws_cloudfront_distributions BEGIN SELECT RAISE(IGNORE); END;").unwrap();
    call(&mut db, "PUT", &config, &disabled, "first", 500);
    assert_eq!(read(&mut db, "GET", ADMINISTRATOR, 102).body(), b"abc");
    db.execute_batch("DROP TRIGGER ignore_save").unwrap();
    let updated = call(&mut db, "PUT", &config, &disabled, "first", 200);
    assert_eq!(updated.headers()["etag"], "second");
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_cloudfront_cache", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
    run(&mut db, D, None, XML.as_bytes(), permit, || {
        Ok((I.into(), "2026-01-01T00:00:00Z".into()))
    })
    .unwrap();
    call(&mut db, "DELETE", &path, "", "first", 412);
    assert!(run(&mut db, D, Some(I), &[], permit, || panic!()).is_ok());
    call(&mut db, "DELETE", &path, "", "second", 204);
    call(&mut db, "GET", &path, "", "", 404);

    let second = format!("{ROOT}/D111111111111111111111111");
    call(
        &mut db,
        "PUT",
        &format!("{second}/config"),
        &disabled.replace(">one<", ">two<"),
        "first",
        200,
    );
    call(&mut db, "DELETE", &second, "", "second", 204);
    let remaining:i64=db.query_row("SELECT (SELECT count(*) FROM aws_cloudfront_invalidations) + (SELECT count(*) FROM aws_cloudfront_distributions) + (SELECT count(*) FROM aws_cloudfront_cache)",[],|r|r.get(0)).unwrap();
    assert_eq!(remaining, 0);
}

#[test]
fn replay_preserves_a_refilled_cache_after_restart() {
    use tenka_sim_core::policy::ADMINISTRATOR as ADMIN;
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    viewer_db(&db, 60);
    assert_eq!(read(&mut db, "GET", ADMIN, 100).body(), b"abc");
    db.execute("UPDATE objects SET data=X'646566',etag='v2'", [])
        .unwrap();
    // Replaying a completed invalidation must not evict a later snapshot.
    let receipt = run(&mut db, D, None, XML.as_bytes(), permit, || {
        Ok((I.into(), "2026-01-01T00:00:00Z".into()))
    })
    .unwrap();
    let refreshed = read(&mut db, "GET", ADMIN, 101);
    assert_eq!(refreshed.body(), b"def");
    assert_eq!(
        refreshed.headers()["x-cache"],
        "Miss from local CloudFront simulator"
    );
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let replay = run(&mut db, D, None, XML.as_bytes(), permit, || panic!()).unwrap();
    assert_eq!(replay.xml(), receipt.xml());
    let retained = read(&mut db, "HEAD", ADMIN, 102);
    assert_eq!(
        retained.headers()["x-cache"],
        "Hit from local CloudFront simulator"
    );
    assert_eq!(retained.headers()["age"], "1");
    assert_eq!(retained.headers()["etag"], "v2");
}
