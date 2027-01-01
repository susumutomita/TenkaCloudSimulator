use super::*;
use std::{
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::Task;

#[derive(Default)]
struct Fixture(AtomicU8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        123
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
        buf.fill(self.0.fetch_add(1, Ordering::Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
}

fn setup() -> (rusqlite::Connection, Fixture) {
    let mut db = crate::schema::test_db().unwrap();
    let host = Fixture::default();
    let tx = db.transaction().unwrap();
    super::super::state::create(&tx, &host, "example", "us-east-1").unwrap();
    tx.commit().unwrap();
    (db, host)
}

struct Scenario(rusqlite::Connection, Fixture);
impl Scenario {
    fn new() -> Self {
        let (db, host) = setup();
        Self(db, host)
    }

    fn run(
        &mut self,
        method: &str,
        key: &str,
        query: &str,
        headers: &[(&str, &str)],
        body: &[u8],
    ) -> Result<Reply> {
        let mut builder = http::Request::builder()
            .method(method)
            .uri(format!("/example/{key}?{query}"));
        for &(name, value) in headers {
            builder = builder.header(name, value);
        }
        let req = builder.body(body.to_vec()).unwrap();
        let tx = self.0.transaction().unwrap();
        let result = handle(
            &tx,
            &self.1,
            "example",
            key,
            &req,
            &super::super::query(query),
            &mut HeaderMap::new(),
        )?;
        tx.commit().unwrap();
        Ok(result)
    }

    fn start(&mut self, headers: &[(&str, &str)]) -> String {
        let reply = self.run("POST", "a/sub", "uploads", headers, b"").unwrap();
        let id = body(&reply)
            .split_once("<UploadId>")
            .unwrap()
            .1
            .split_once("</UploadId>")
            .unwrap()
            .0;
        assert_eq!(id.len(), 32);
        id.to_string()
    }
}

fn body(r: &Reply) -> &str {
    std::str::from_utf8(r.body()).unwrap()
}

fn document(etag: &str, extra: &str) -> String {
    format!(
        "<CompleteMultipartUpload xmlns=\"{NS}\"><Part><PartNumber>1</PartNumber><ETag>{etag}</ETag>{extra}</Part></CompleteMultipartUpload>"
    )
}

#[test]
fn completion_rolls_back_then_publishes_metadata_and_full_checksum() {
    let mut s = Scenario::new();
    let id = s.start(&[
        ("x-amz-checksum-algorithm", "CRC64NVME"),
        ("x-amz-meta-key", "initial"),
        ("content-type", "text/plain"),
    ]);
    let q = format!("uploadId={id}");
    let reply = s
        .run(
            "PUT",
            "a/sub",
            &format!("{q}&partNumber=1"),
            &[],
            b"123456789",
        )
        .unwrap();
    assert_eq!(reply.headers()["x-amz-checksum-crc64nvme"], "rosUhgp5mIg=");
    let xml = document(reply.headers()["etag"].to_str().unwrap(), "");
    assert_eq!(
        s.run(
            "POST",
            "a/sub",
            &q,
            &[("x-amz-mp-object-size", "8")],
            xml.as_bytes()
        )
        .unwrap_err()
        .code,
        "InvalidRequest"
    );
    s.0.execute_batch(
        "CREATE TRIGGER skip BEFORE INSERT ON aws_s3_versions BEGIN SELECT RAISE(IGNORE); END",
    )
    .unwrap();
    assert_eq!(
        s.run("POST", "a/sub", &q, &[], xml.as_bytes())
            .unwrap_err()
            .code,
        "InternalError"
    );
    s.0.execute_batch("DROP TRIGGER skip").unwrap();
    let reply = s.run("POST", "a/sub", &q, &[], xml.as_bytes()).unwrap();
    assert!(body(&reply).contains("<Location>/example/a%2Fsub</Location>"));
    assert!(body(&reply).contains("<ChecksumCRC64NVME>rosUhgp5mIg=</ChecksumCRC64NVME>"));
    let (raw, ct, data): (String, String, Vec<u8>) =
        s.0.query_row(
            "SELECT attributes,content_type,data FROM aws_s3_versions",
            [],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )
        .unwrap();
    assert!(raw.contains("initial") && raw.contains("rosUhgp5mIg="));
    assert_eq!(ct, "text/plain");
    assert_eq!(data, b"123456789");
    assert_eq!(
        s.run("GET", "a/sub", &q, &[], b"").unwrap_err().code,
        "NoSuchUpload"
    );
    assert_eq!(
        s.0.query_row("SELECT COUNT(*) FROM aws_s3_parts", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}
#[test]
fn composite_requires_part_checksums_and_hashes_binary_digests() {
    let mut s = Scenario::new();
    let q = format!(
        "uploadId={}",
        s.start(&[("x-amz-checksum-algorithm", "SHA256")])
    );
    let target = format!("{q}&partNumber=1");
    let data = b"part";
    assert_eq!(
        s.run("PUT", "a/sub", &target, &[], data).unwrap_err().code,
        "InvalidRequest"
    );
    let digest = saved::digest(Algorithm::Sha256, data);
    let reply = s
        .run(
            "PUT",
            "a/sub",
            &target,
            &[("x-amz-checksum-sha256", &digest)],
            data,
        )
        .unwrap();
    let tag = reply.headers()["etag"].to_str().unwrap();
    for (field, error) in [
        ("", "InvalidRequest"),
        ("<ChecksumSHA256>wrong</ChecksumSHA256>", "InvalidPart"),
        ("<ETag/>", "MalformedXML"),
        ("<Unknown/>", "MalformedXML"),
    ] {
        assert_eq!(
            s.run("POST", "a/sub", &q, &[], document(tag, field).as_bytes())
                .unwrap_err()
                .code,
            error
        );
    }
    let xml = document(tag, &format!("<ChecksumSHA256>{digest}</ChecksumSHA256>"));
    let expected = saved::digest(Algorithm::Sha256, &STANDARD.decode(&digest).unwrap());
    let completed = s.run("POST", "a/sub", &q, &[], xml.as_bytes()).unwrap();
    assert!(body(&completed).contains(&format!("<ChecksumSHA256>{expected}-1</ChecksumSHA256>")));
}

#[test]
fn same_key_paging_part_replacement_and_abort_are_scoped_to_upload() {
    let mut s = Scenario::new();
    let first = s.start(&[]);
    let second = s.start(&[]);
    let reply = s
        .run("GET", "", "uploads&prefix=a&max-uploads=1", &[], b"")
        .unwrap();
    assert!(body(&reply).contains(&format!("<NextUploadIdMarker>{first}</NextUploadIdMarker>")));
    let next = s
        .run(
            "GET",
            "",
            &format!("uploads&key-marker=a/sub&upload-id-marker={first}"),
            &[],
            b"",
        )
        .unwrap();
    assert!(body(&next).contains(&format!("<UploadId>{second}</UploadId>")));
    let q = format!("uploadId={first}");
    for (part, data) in [(9, "second"), (1, "first"), (1, "fixed")] {
        s.run(
            "PUT",
            "a/sub",
            &format!("{q}&partNumber={part}"),
            &[],
            data.as_bytes(),
        )
        .unwrap();
    }
    let page = s
        .run("GET", "a/sub", &format!("{q}&max-parts=1"), &[], b"")
        .unwrap();
    assert!(body(&page).contains("<NextPartNumberMarker>1</NextPartNumberMarker>"));
    assert!(body(&page).contains(&format!("{:x}", Md5::digest(b"fixed"))));
    assert_eq!(
        s.run("DELETE", "a/sub", &q, &[], b"").unwrap().status(),
        204
    );
    assert_eq!(
        s.run("GET", "a/sub", &q, &[], b"").unwrap_err().code,
        "NoSuchUpload"
    );
    assert!(
        s.run("GET", "a/sub", &format!("uploadId={second}"), &[], b"")
            .is_ok()
    );
}

#[test]
fn nonfinal_size_and_order_are_checked_before_publication() {
    let mut s = Scenario::new();
    let q = format!("uploadId={}", s.start(&[]));
    let part = |s: &mut Scenario, n: u32, data: &[u8]| {
        let r = s
            .run("PUT", "a/sub", &format!("{q}&partNumber={n}"), &[], data)
            .unwrap();
        let tag = r.headers()["etag"].to_str().unwrap();
        format!("<Part><PartNumber>{n}</PartNumber><ETag>{tag}</ETag></Part>")
    };
    let first = part(&mut s, 1, b"short");
    let last = part(&mut s, 2, b"last");
    let submit = |s: &mut Scenario, a: &str, b: &str| {
        let xml = format!("<CompleteMultipartUpload>{a}{b}</CompleteMultipartUpload>");
        s.run("POST", "a/sub", &q, &[], xml.as_bytes())
    };
    assert_eq!(
        submit(&mut s, &last, &first).unwrap_err().code,
        "InvalidPartOrder"
    );
    assert_eq!(
        submit(&mut s, &first, &last).unwrap_err().code,
        "EntityTooSmall"
    );
    let first = part(&mut s, 1, &vec![0; 5 << 20]);
    let response = submit(&mut s, &first, &last).unwrap();
    assert!(body(&response).contains("-2&#34;</ETag>"));
    let data: Vec<u8> =
        s.0.query_row("SELECT data FROM objects", [], |r| r.get(0))
            .unwrap();
    assert_eq!(data.len(), (5 << 20) + 4);
    assert!(data.ends_with(b"last"));
}
