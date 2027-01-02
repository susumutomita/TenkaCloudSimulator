use super::*;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use tenka_sim_core::schema::Result;

fn list(tx: &Transaction<'_>, query: &str) -> std::result::Result<String, Failure> {
    let request = http::Request::builder()
        .uri(format!("/example?{query}"))
        .body(Vec::new())
        .unwrap();
    let response = handle(tx, "example", &request, &super::super::query(query))?;
    assert_eq!(response.status(), 200);
    Ok(String::from_utf8(response.into_body()).unwrap())
}

#[test]
fn current_objects_share_slots_with_prefixes_and_use_latest_saved_class() -> Result<()> {
    let mut db = crate::schema::test_db()?;
    let tx = db.transaction()?;
    let get = |query| list(&tx, query);
    for (query, code) in [
        ("list-type=1", "NotImplemented"),
        ("list-type=2&marker=", "InvalidArgument"),
        ("start-after=", "InvalidArgument"),
        ("max-keys=bad", "NoSuchBucket"),
    ] {
        assert_eq!(get(query).unwrap_err().code, code);
    }
    tx.execute_batch("INSERT INTO buckets VALUES('example','us-east-1','2024-01-01T00:00:00Z');
      INSERT INTO objects VALUES
      ('example','a +','text/plain','\"abc\"','2024-01-01T00:00:00.005Z',x'0102'),
      ('example','b&/x','','','2024-01-01T00:00:00Z',x''),
      ('example','b&/y','','','2024-01-01T00:00:00Z',x''),
      ('example','c',CAST(x'ff' AS TEXT),'','2024-01-01T00:00:00Z',x'');
      INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data,storage_class) VALUES
      ('example','c','v1',0,'','','2024-01-01T00:00:00Z',x'','STANDARD'),
      ('example','c','v2',0,'','','2024-01-01T00:00:00Z',x'','INTELLIGENT_TIERING'),
      ('example','gone','d',1,'','','2024-01-01T00:00:00Z',x'','STANDARD');")?;
    for query in [
        "prefix=%FF",
        "marker=%FF",
        "max-keys=1001",
        "encoding-type=URL",
        "delimiter=%01",
    ] {
        assert_eq!(get(query).unwrap_err().code, "InvalidArgument");
    }
    let v1 = get("max-keys=1").unwrap();
    assert!(
        v1.contains("<IsTruncated>true</IsTruncated><Marker></Marker><Contents><Key>a +</Key>")
    );
    assert!(!v1.contains("KeyCount"));
    let v1 = get("delimiter=/&max-keys=2&encoding-type=url").unwrap();
    assert!(v1.contains("<NextMarker>b%26%2F</NextMarker>"));
    assert!(v1.contains("<Key>a%20%2B</Key><LastModified>2024-01-01T00:00:00Z</LastModified><ETag>&#34;abc&#34;</ETag><Size>2</Size><StorageClass>STANDARD</StorageClass>"));
    assert_eq!(v1.matches("<CommonPrefixes>").count(), 1);
    let next = get("delimiter=/&marker=b%26/").unwrap();
    assert!(!next.contains("CommonPrefixes"));
    assert_eq!(next.matches("<Contents>").count(), 1);
    assert!(next.contains("<StorageClass>INTELLIGENT_TIERING</StorageClass>"));
    let v2 = get("list-type=2&delimiter=/&max-keys=2").unwrap();
    let token = URL_SAFE_NO_PAD
        .encode(br#"{"Bucket":"example","Prefix":"","Delimiter":"/","Last":"b\u0026/"}"#);
    assert!(v2.contains(&format!("<KeyCount>2</KeyCount><IsTruncated>true</IsTruncated><NextContinuationToken>{token}</NextContinuationToken>")));
    let continued = format!("list-type=2&start-after=z&continuation-token={token}");
    assert_eq!(get(&continued).unwrap_err().code, "InvalidArgument");
    let last = get(&format!("{continued}&delimiter=/")).unwrap();
    assert!(last.contains("<StartAfter>z</StartAfter><Contents><Key>c</Key>"));
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_s3_versions", [], |r| r
            .get::<_, i64>(0))?,
        3
    );
    Ok(())
}

#[test]
fn v2_cursor_uses_go_struct_decoding_and_keeps_start_after_octets() -> Result<()> {
    let mut db = crate::schema::test_db()?;
    let tx = db.transaction()?;
    tx.execute_batch("INSERT INTO buckets VALUES('example','us-east-1','2024-01-01T00:00:00Z')")?;
    let start = list(
        &tx,
        "list-type=2&encoding-type=url&start-after=%FF%00%2B&max-keys=-0",
    )
    .unwrap();
    assert!(start.contains(
        "<KeyCount>0</KeyCount><IsTruncated>false</IsTruncated><StartAfter>%FF%00%2B</StartAfter>"
    ));
    let token = URL_SAFE_NO_PAD.encode(
        br#"{"bucket":"other","BUCKET":"example","bucket":null,"extra":{},"last":"\ud800"}"#,
    );
    let query = format!("list-type=2&continuation-token={token}%0D%0A");
    assert!(
        list(&tx, &query)
            .unwrap()
            .contains("&#xD;&#xA;</ContinuationToken>")
    );
    for invalid in [
        r#"{"Bucket":"other"}"#,
        r#"{"Bucket":"example","Last":1}"#,
        r#"{"Bucket":"example"}{}"#,
    ] {
        let token = URL_SAFE_NO_PAD.encode(invalid);
        assert_eq!(
            list(&tx, &format!("list-type=2&continuation-token={token}"))
                .unwrap_err()
                .code,
            "InvalidArgument"
        );
    }
    Ok(())
}
