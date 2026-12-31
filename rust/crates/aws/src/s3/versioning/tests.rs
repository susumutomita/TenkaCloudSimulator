use super::*;
use tenka_sim_core::schema::Result;

fn run(
    tx: &Transaction<'_>,
    method: &str,
    query: &str,
    body: &str,
) -> std::result::Result<String, Failure> {
    let request = http::Request::builder()
        .method(method)
        .uri(format!("/example?{query}"))
        .body(body.as_bytes().to_vec())
        .unwrap();
    let reply = handle(tx, "example", &request, &super::super::query(query))?;
    assert_eq!(reply.status(), 200);
    Ok(String::from_utf8(reply.into_body()).unwrap())
}

#[test]
fn configuration_only_changes_status() -> Result<()> {
    let mut db = crate::schema::test_db()?;
    let tx = db.transaction()?;
    let get = || run(&tx, "GET", "versioning", "");
    let put = |inner: &str| {
        run(
            &tx,
            "PUT",
            "versioning",
            &format!("<VersioningConfiguration xmlns=\"{NS}\">{inner}</VersioningConfiguration>"),
        )
    };
    let checksum = http::Request::builder()
        .method("PUT")
        .header("content-md5", "mismatch")
        .body(Vec::new())
        .unwrap();
    assert_eq!(status(&checksum).unwrap_err().code, "BadDigest");
    let too_large = http::Request::builder()
        .method("PUT")
        .header("content-md5", "mismatch")
        .body(vec![0; 4097])
        .unwrap();
    assert_eq!(
        status(&too_large).unwrap_err().message,
        "Configuration exceeds 4 KiB."
    );
    assert_eq!(get().unwrap_err().code, "NoSuchBucket");
    assert_eq!(put("<Status/>").unwrap_err().code, "MalformedXML");
    tx.execute_batch("INSERT INTO buckets VALUES('example','us-east-1','');INSERT INTO aws_s3_config(bucket,status,public_access,default_storage_class) VALUES('example','','{}','INTELLIGENT_TIERING')")?;
    assert_eq!(
        get().unwrap(),
        format!("{HEADER}<VersioningConfiguration xmlns=\"{NS}\"></VersioningConfiguration>")
    );
    for state in ["Enabled", "Suspended"] {
        assert_eq!(
            put(&format!("<Status> <!--a--><![CDATA[{state}]]> </Status>")).unwrap(),
            ""
        );
        assert!(
            get()
                .unwrap()
                .contains(&format!("<Status>{state}</Status>"))
        );
    }
    for bad in [
        "<Other/>",
        "<Status/><Status/>",
        "<Status x='1'>Enabled</Status>",
        "<Status xmlns=''>Enabled</Status>",
        "<Status><Status/></Status>",
        "<?other test?>",
        "<Status>Disabled</Status>",
    ] {
        assert_eq!(put(bad).unwrap_err().code, "MalformedXML");
    }
    assert_eq!(put("<MfaDelete/>").unwrap_err().code, "NotImplemented");
    assert!(tx.prepare("SELECT 1 FROM aws_s3_config WHERE status='Suspended' AND default_storage_class='INTELLIGENT_TIERING' AND public_access='{}'")?.exists([])?);
    Ok(())
}

#[test]
fn history_import_and_version_cursor_preserve_order() -> Result<()> {
    let mut db = crate::schema::test_db()?;
    let tx = db.transaction()?;
    tx.execute_batch(
        "INSERT INTO buckets VALUES('example','us-east-1','');
    INSERT INTO objects VALUES ('example','a/b','','','2000-01-01T00:00:00Z',x''),
    ('example','a/c','','','2000-01-01T00:00:00Z',x'');
    INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data) VALUES
    ('example','b +','zz',0,'','&','2000-01-01T00:00:00.123400Z',x'0102'),
    ('example','b +','aa',1,'','','2000-01-01T00:00:01Z',x'')",
    )?;
    let list = |query: &str| run(&tx, "GET", &format!("versions&{query}"), "");
    for bad in [
        "prefix=%FF",
        "delimiter=%01",
        "version-id-marker=",
        "max-keys=1001",
        "encoding-type=URL",
    ] {
        assert_eq!(list(bad).unwrap_err().code, "InvalidArgument");
    }
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_s3_versions", [], |r| r
            .get::<_, i64>(0))?,
        2
    );
    assert_eq!(
        list("key-marker=x&version-id-marker=aa").unwrap_err().code,
        "InvalidArgument"
    );
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_s3_versions", [], |r| r
            .get::<_, i64>(0))?,
        4
    );
    let group = list("delimiter=/&max-keys=1").unwrap();
    assert!(group.contains("<NextKeyMarker>a/</NextKeyMarker><MaxKeys>1</MaxKeys>"));
    let first = list("encoding-type=url&delimiter=/&max-keys=2").unwrap();
    assert!(first.contains(
        "<NextKeyMarker>b%20%2B</NextKeyMarker><NextVersionIdMarker>aa</NextVersionIdMarker>"
    ));
    assert!(first.contains("<DeleteMarker><Key>b%20%2B</Key><VersionId>aa</VersionId><IsLatest>true</IsLatest><LastModified>2000-01-01T00:00:01Z</LastModified></DeleteMarker><CommonPrefixes><Prefix>a%2F</Prefix></CommonPrefixes>"));
    let last = list("key-marker=b+%2B&version-id-marker=aa").unwrap();
    assert!(last.contains("<VersionId>zz</VersionId><IsLatest>false</IsLatest><LastModified>2000-01-01T00:00:00.1234Z</LastModified><ETag>&amp;</ETag><Size>2</Size><StorageClass>STANDARD</StorageClass>"));
    assert!(!list("max-keys=-0").unwrap().contains("<Version>"));
    assert_eq!(
        list("prefix=a/")
            .unwrap()
            .matches("<VersionId>null</VersionId>")
            .count(),
        2
    );
    Ok(())
}
