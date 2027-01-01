//! The files of a delivery for a fixed time, and who owns a key.
use super::report::{Plan, Usage};
use std::io::Read;
use tenka_sim_aws_catalog::{attach::document, dispatch::Fields};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

fn definition(change: &[(&str, serde_json::Value)]) -> Fields {
    let mut report = serde_json::json!({
        "ReportName": "daily", "TimeUnit": "HOURLY", "Format": "textORcsv", "Compression": "GZIP",
        "AdditionalSchemaElements": ["RESOURCES"], "S3Bucket": "reports", "S3Prefix": "cur/",
        "S3Region": "us-east-1", "ReportVersioning": "OVERWRITE_REPORT",
    });
    for (member, value) in change {
        report[*member] = value.clone();
    }
    document(&report).unwrap()
}
fn at(time: &str) -> OffsetDateTime {
    OffsetDateTime::parse(time, &Rfc3339).unwrap()
}
fn usage() -> Vec<Usage> {
    vec![Usage {
        bucket: "work".into(),
        region: "us-east-1".into(),
        bytes: 8,
    }]
}

#[test]
fn a_report_names_its_period_and_its_usage() {
    let report = definition(&[]);
    let plan = Plan::read(&report, at("2027-12-31T23:59:59.5Z")).unwrap();
    let files = plan.artifacts("000000000000", &usage()).unwrap();
    let keys = files
        .iter()
        .map(|file| file.key.as_str())
        .collect::<Vec<_>>();
    assert_eq!(
        keys,
        [
            "cur/daily/20271201-20280101/daily-1.csv.gz",
            "cur/daily/20271201-20280101/daily-Manifest.json",
        ]
    );
    let mut lines = String::new();
    flate2::read::GzDecoder::new(&files[0].data[..])
        .read_to_string(&mut lines)
        .unwrap();
    assert_eq!(
        lines.lines().nth(1).unwrap(),
        "2027-12-01T00:00:00Z,2028-01-01T00:00:00Z,000000000000,Usage,AmazonS3,2027-12-31T23:00:00Z,\
         2028-01-01T00:00:00Z,LocalS3CurrentBytes,8,Bytes,us-east-1,arn:aws:s3:::work"
    );
    let mut stored = Fields::new();
    plan.complete(&mut stored, &report);
    assert_eq!(
        tenka_sim_aws_catalog::attach::plain(&stored).unwrap(),
        serde_json::json!({"ReportStatus": {"lastDelivery": "20271231T235959Z", "lastStatus": "SUCCESS"}})
    );
}

/// The frame of an archive does not depend on the compressor, so it is
/// checked against the bytes that the archive of the reference has.
#[test]
fn an_archive_has_the_frame_of_a_streamed_file() {
    let report = definition(&[
        ("Compression", "ZIP".into()),
        ("ReportVersioning", "CREATE_NEW_REPORT".into()),
    ]);
    let plan = Plan::read(&report, at("2027-01-01T00:00:00Z")).unwrap();
    let files = plan.artifacts("000000000000", &usage()).unwrap();
    assert_eq!(files.len(), 3);
    assert_eq!(files[1].data, files[2].data);
    let data = &files[0].data;
    let name = b"daily-1.csv";
    assert_eq!(
        data[..30],
        *b"PK\x03\x04\x14\0\x08\0\x08\0\0\0\0\0\0\0\0\0\0\0\0\0\0\0\0\0\x0b\0\0\0"
    );
    assert_eq!(&data[30..41], name);
    let end = &data[data.len() - 22..];
    assert_eq!(end[..12], *b"PK\x05\x06\0\0\0\0\x01\0\x01\0");
    let number = |bytes: &[u8]| u32::from_le_bytes(bytes.try_into().unwrap()) as usize;
    let (length, start) = (number(&end[12..16]), number(&end[16..20]));
    assert_eq!(start + length + 22, data.len());
    assert_eq!(data[start..start + 4], *b"PK\x01\x02");
    let packed = number(&data[start + 20..start + 24]);
    let mut lines = Vec::new();
    flate2::read::DeflateDecoder::new(&data[41..41 + packed])
        .read_to_end(&mut lines)
        .unwrap();
    assert_eq!(number(&data[start + 24..start + 28]), lines.len());
    assert!(lines.ends_with(b"arn:aws:s3:::work\n"));
}
