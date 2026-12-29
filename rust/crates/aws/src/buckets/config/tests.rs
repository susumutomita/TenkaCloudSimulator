use super::*;
use base64::{Engine, engine::general_purpose::STANDARD};

fn call(tx: &Transaction<'_>, method: &str, selector: &str, body: &str) -> Result<Reply, Failure> {
    let request = http::Request::builder()
        .method(method)
        .header(
            "x-amz-checksum-crc32",
            STANDARD.encode(crc32fast::hash(body.as_bytes()).to_be_bytes()),
        )
        .body(body.as_bytes().to_vec())
        .unwrap();
    handle(tx, "example", &request, &super::super::query(selector))
}

fn setup() -> rusqlite::Connection {
    let db = crate::schema::test_db().unwrap();
    db.execute_batch("INSERT INTO buckets VALUES('example','us-east-1','2026-01-01T00:00:00Z')")
        .unwrap();
    db
}

#[test]
fn tag_round_trip_and_delete() {
    let mut db = setup();
    let tx = db.transaction().unwrap();
    let get = || call(&tx, "GET", "tagging", "");
    assert_eq!(get().unwrap_err().code, "NoSuchTagSet");
    let doc = "<Tagging xmlns='http://s3.amazonaws.com/doc/2006-03-01/'><TagSet><Tag><Value> 東京 </Value><Key>日本語</Key></Tag><Tag><Key>a</Key><Value/></Tag></TagSet></Tagging>";
    assert_eq!(
        call(&tx, "PUT", "tagging&x-id=PutBucketTagging", doc)
            .unwrap()
            .status(),
        200
    );
    let raw: String = tx
        .query_row("SELECT document FROM aws_s3_tags", [], |r| r.get(0))
        .unwrap();
    assert_eq!(
        raw,
        r#"[{"Key":"a","Value":""},{"Key":"日本語","Value":" 東京 "}]"#
    );
    assert_eq!(get().unwrap().body(),format!("{}<Tagging xmlns=\"http://s3.amazonaws.com/doc/2006-03-01/\"><TagSet><Tag><Key>a</Key><Value></Value></Tag><Tag><Key>日本語</Key><Value> 東京 </Value></Tag></TagSet></Tagging>",xml::HEADER).as_bytes());
    tx.execute_batch("CREATE TRIGGER blocked BEFORE INSERT ON aws_s3_tags BEGIN SELECT RAISE(ABORT,'private'); END").unwrap();
    assert_eq!(call(&tx, "PUT", "tagging", doc).unwrap_err(), internal());
    assert!(get().is_ok());
    call(&tx, "PUT", "tagging", "<Tagging><TagSet/></Tagging>").unwrap();
    assert_eq!(get().unwrap_err().code, "NoSuchTagSet");
    assert_eq!(call(&tx, "DELETE", "tagging", "").unwrap().status(), 204);
}

#[test]
fn malformed_tag_documents_and_saved_state() {
    for doc in [
        "<Tagging/>",
        "<Tagging><TagSet/><TagSet/></Tagging>",
        "<Tagging><TagSet><Tag><Key>a</Key></Tag></TagSet></Tagging>",
        "<Tagging><TagSet><Tag><Key>a</Key><Value/><Value/></Tag></TagSet></Tagging>",
        "<Tagging><TagSet><Tag><Key>a</Key><Value><Nested/></Value></Tag></TagSet></Tagging>",
        "<Tagging><TagSet xmlns=''/></Tagging>",
        "<Tagging xmlns='other'><TagSet/></Tagging>",
        "<!DOCTYPE Tagging><Tagging><TagSet/></Tagging>",
        "<Tagging><TagSet/></Tagging><Other/>",
    ] {
        assert_eq!(
            document::tags(doc.as_bytes()).unwrap_err().code,
            "MalformedXML",
            "{doc}"
        );
    }
    for doc in [
        "[]",
        "null",
        "{",
        r#"[{"Key":"aws:bad"}]"#,
        r#"[{"Key":"x","Value":41}]"#,
    ] {
        assert_eq!(saved::decode(doc).unwrap_err(), rules::invalid_state());
    }
    assert_eq!(
        saved::decode(r#"[{"key":"a","KEY":"b","Value":null,"extra":3}]"#).unwrap()[0].key,
        "b"
    );
}

#[test]
fn default_only_changes_future_writes() {
    let mut db = setup();
    let tx = db.transaction().unwrap();
    let run = |method: &str, body: &str| call(&tx, method, "default-storage-class", body);
    let doc = |class: &str| {
        format!(
            "<DefaultStorageClassConfiguration><DefaultStorageClass>{class}</DefaultStorageClass></DefaultStorageClassConfiguration>"
        )
    };
    assert_eq!(
        run("GET", "").unwrap().body(),
        document::configuration("STANDARD").body()
    );
    tx.execute_batch("INSERT INTO aws_s3_config(bucket,status,public_access) VALUES('example','Enabled','{}');
    INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data) VALUES('example','k','v',0,'','','2025-01-01T00:00:00Z',X'')").unwrap();
    assert_eq!(
        run("PUT", &doc("standard")).unwrap_err().code,
        "InvalidStorageClass"
    );
    assert_eq!(
        run("PUT", &doc("")).unwrap_err().code,
        "InvalidStorageClass"
    );
    assert_eq!(
        run("PUT", "<DefaultStorageClassConfiguration/>")
            .unwrap_err()
            .code,
        "MalformedXML"
    );
    let value = format!(
        " <!--before--><?xml\nversion='1.0'?>{}",
        doc(" INTELLIGENT_TIERING ")
    );
    run("PUT", &value).unwrap();
    assert_eq!(
        run("GET", "").unwrap().body(),
        document::configuration("INTELLIGENT_TIERING").body()
    );
    let stable:bool=tx.query_row("SELECT status='Enabled' AND public_access='{}' AND storage_class='STANDARD' FROM aws_s3_config JOIN aws_s3_versions USING(bucket)",[],|r|r.get(0)).unwrap();
    assert!(stable);
    assert_eq!(run("DELETE", "").unwrap_err().code, "MethodNotAllowed");
}

#[test]
fn body_limit_then_digest_then_syntax_then_bucket_existence() {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction().unwrap();
    for (selector, cap) in [("tagging", 65536), ("default-storage-class", 4096)] {
        let params = super::super::query(selector);
        for (n, digest, expected) in [
            (cap + 1, "wrong", "MalformedXML"),
            (cap, "wrong", "BadDigest"),
            (cap, "", "InvalidRequest"),
        ] {
            let input = http::Request::put("/")
                .header("content-md5", digest)
                .body(vec![0; n])
                .unwrap();
            assert_eq!(
                handle(&tx, "example", &input, &params).unwrap_err().code,
                expected
            );
        }
    }
    assert_eq!(
        call(&tx, "PUT", "tagging", "<Tagging><TagSet/></Tagging>")
            .unwrap_err()
            .code,
        "NoSuchBucket"
    );
}
