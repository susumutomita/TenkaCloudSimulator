//! What one delivery holds: the plan that a definition asks for, the usage
//! lines as CSV, the compressed file and its manifest. Values in, values out.
use super::invalid;
use flate2::{Compression, Crc, GzBuilder, write::DeflateEncoder};
use serde::Serialize;
use sha2::{Digest, Sha256};
use std::{fmt::Write as _, io::Write as _};
use tenka_sim_aws_catalog::{attach::text, dispatch::Fields, raw::Raw, value::Failure};
use time::{Date, Duration, Month, OffsetDateTime, Time};

pub(super) struct Plan<'a> {
    name: &'a str,
    pub bucket: &'a str,
    pub region: &'a str,
    prefix: &'a str,
    compression: &'a str,
    versioning: &'a str,
    unit: &'a str,
    pub resources: bool,
    pub at: OffsetDateTime,
}

/// The current bytes of one bucket, or of one Region without resource lines.
pub(super) struct Usage {
    pub bucket: String,
    pub region: String,
    pub bytes: i64,
}

pub(super) struct Artifact {
    pub key: String,
    pub content_type: &'static str,
    pub data: Vec<u8>,
}

impl<'a> Plan<'a> {
    pub fn read(report: &'a Fields, at: OffsetDateTime) -> Result<Self, Failure> {
        let list = |member| match report.get(member) {
            Some(Raw::Array(items)) => items.as_slice(),
            _ => &[],
        };
        if text(report, "Format") != "textORcsv"
            || !list("AdditionalArtifacts").is_empty()
            || report.get("RefreshClosedReports") == Some(&Raw::Bool(true))
        {
            return Err(invalid(
                "Local delivery supports CSV, GZIP or ZIP, the open month and no external integration artifacts.",
            ));
        }
        let resources = match list("AdditionalSchemaElements") {
            [] => false,
            [Raw::String(element)] if element == "RESOURCES" => true,
            _ => {
                return Err(invalid(
                    "Use an empty AdditionalSchemaElements list or one RESOURCES element.",
                ));
            }
        };
        let name = text(report, "ReportName");
        let prefix = text(report, "S3Prefix");
        if matches!(name, "." | "..") || prefix.starts_with('/') {
            return Err(invalid(
                "Use a relative S3 report prefix and ordinary report name.",
            ));
        }
        let prefix = prefix.strip_suffix('/').unwrap_or(prefix);
        if !prefix.is_empty()
            && prefix
                .split('/')
                .any(|part| matches!(part, "" | "." | ".."))
        {
            return Err(invalid(
                "The S3 report prefix has an empty or relative segment.",
            ));
        }
        let versioning = match text(report, "ReportVersioning") {
            "" => "CREATE_NEW_REPORT",
            given => given,
        };
        Ok(Self {
            name,
            bucket: text(report, "S3Bucket"),
            region: text(report, "S3Region"),
            prefix,
            compression: text(report, "Compression"),
            versioning,
            unit: text(report, "TimeUnit"),
            resources,
            at,
        })
    }

    /// The stored definition: what this request left out goes back to its
    /// default, and the delivery of this request is its last one.
    pub fn complete(&self, document: &mut Fields, report: &Fields) {
        for member in [
            "AdditionalArtifacts",
            "RefreshClosedReports",
            "ReportVersioning",
        ] {
            if !report.contains_key(member) {
                document.remove(member);
            }
        }
        let time = stamp(self.at).replace(['-', ':'], "");
        document.insert(
            "ReportStatus".into(),
            Raw::Object(Fields::from([
                ("lastDelivery".into(), Raw::String(time)),
                ("lastStatus".into(), Raw::String("SUCCESS".into())),
            ])),
        );
    }

    /// The files of this delivery: the report, and its manifest in the folder
    /// of the billing period and in that of the assembly when it has its own.
    pub fn artifacts(&self, account: &str, usage: &[Usage]) -> std::io::Result<Vec<Artifact>> {
        let (start, end) = interval(self.at, self.unit);
        let (bill_start, bill_end) = interval(self.at, "MONTHLY");
        let mut header = HEADER.to_vec();
        if self.resources {
            header.push("lineItem/ResourceId");
        }
        let mut lines = header.join(",") + "\n";
        for line in usage {
            let _ = write!(
                lines,
                "{},{},{account},Usage,AmazonS3,{},{},LocalS3CurrentBytes,{},Bytes,{}",
                stamp(bill_start),
                stamp(bill_end),
                stamp(start),
                stamp(end),
                line.bytes,
                line.region,
            );
            if self.resources {
                let _ = write!(lines, ",arn:aws:s3:::{}", line.bucket);
            }
            lines.push('\n');
        }
        let file = format!("{}-1.csv", self.name);
        let (data, content_type, extension) = if self.compression == "ZIP" {
            (zip(&file, lines.as_bytes())?, "application/zip", "zip")
        } else {
            (gzip(lines.as_bytes())?, "application/gzip", "gz")
        };

        // The name of an assembly binds its output to the period, also for a
        // report without lines.
        let mut hash = Sha256::new();
        hash.update(format!(
            "{}\n{}\n{}\n",
            self.unit,
            stamp(start),
            self.compression
        ));
        hash.update(&data);
        let assembly = hash.finalize().iter().fold(String::new(), |mut hex, byte| {
            let _ = write!(hex, "{byte:02x}");
            hex
        });
        let day = |time: OffsetDateTime| stamp(time)[..10].replace('-', "");
        let mut folder = format!("{}/{}-{}", self.name, day(bill_start), day(bill_end));
        if !self.prefix.is_empty() {
            folder = format!("{}/{folder}", self.prefix);
        }
        let own = (self.versioning == "CREATE_NEW_REPORT").then(|| format!("{folder}/{assembly}"));
        let key = format!("{}/{file}.{extension}", own.as_ref().unwrap_or(&folder));
        let mut manifest = serde_json::to_vec_pretty(&Manifest {
            account,
            assembly_id: &assembly,
            billing_period: Period {
                end: stamp(bill_end),
                start: stamp(bill_start),
            },
            bucket: self.bucket,
            charset: "UTF-8",
            columns: header
                .iter()
                .filter_map(|column| column.split_once('/'))
                .map(|(category, name)| Column { category, name })
                .collect(),
            compression: self.compression,
            content_type: "text/csv",
            report_keys: [&key],
            report_name: self.name,
        })?;
        manifest.push(b'\n');
        let manifests = [Some(folder), own]
            .into_iter()
            .flatten()
            .map(|folder| Artifact {
                key: format!("{folder}/{}-Manifest.json", self.name),
                content_type: "application/json",
                data: manifest.clone(),
            });
        let manifests = manifests.collect::<Vec<_>>();
        let mut artifacts = vec![Artifact {
            key,
            content_type,
            data,
        }];
        artifacts.extend(manifests);
        Ok(artifacts)
    }
}

const HEADER: [&str; 11] = [
    "bill/BillingPeriodStartDate",
    "bill/BillingPeriodEndDate",
    "lineItem/UsageAccountId",
    "lineItem/LineItemType",
    "lineItem/ProductCode",
    "lineItem/UsageStartDate",
    "lineItem/UsageEndDate",
    "lineItem/UsageType",
    "lineItem/UsageAmount",
    "pricing/unit",
    "product/regionCode",
];

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Manifest<'a> {
    account: &'a str,
    assembly_id: &'a str,
    billing_period: Period,
    bucket: &'a str,
    charset: &'a str,
    columns: Vec<Column<'a>>,
    compression: &'a str,
    content_type: &'a str,
    report_keys: [&'a str; 1],
    report_name: &'a str,
}
#[derive(Serialize)]
struct Period {
    end: String,
    start: String,
}
#[derive(Serialize)]
struct Column<'a> {
    category: &'a str,
    name: &'a str,
}

/// `2027-01-01T00:00:00Z`.
fn stamp(time: OffsetDateTime) -> String {
    format!(
        "{:04}-{:02}-{:02}T{:02}:{:02}:{:02}Z",
        time.year(),
        u8::from(time.month()),
        time.day(),
        time.hour(),
        time.minute(),
        time.second()
    )
}

/// The period of this unit that holds the time.
fn interval(at: OffsetDateTime, unit: &str) -> (OffsetDateTime, OffsetDateTime) {
    let first = |date: Date| date.replace_day(1).unwrap_or(date).midnight().assume_utc();
    match unit {
        "MONTHLY" => {
            let start = first(at.date());
            let year = start.year() + i32::from(start.month() == Month::December);
            let end = Date::from_calendar_date(year, start.month().next(), 1);
            (start, end.map_or(start, first))
        }
        "DAILY" => {
            let start = at.date().midnight().assume_utc();
            (start, start + Duration::DAY)
        }
        _ => {
            let start = Time::from_hms(at.hour(), 0, 0).map_or(at, |hour| at.replace_time(hour));
            (start, start + Duration::HOUR)
        }
    }
}

fn gzip(data: &[u8]) -> std::io::Result<Vec<u8>> {
    let mut file = GzBuilder::new().write(Vec::new(), Compression::default());
    file.write_all(data)?;
    file.finish()
}

/// An archive of one file. Its sizes follow the data, as in every archive
/// that is written as a stream.
fn zip(name: &str, data: &[u8]) -> std::io::Result<Vec<u8>> {
    const DEFLATE: u16 = 8;
    const STREAMED: u16 = 1 << 3;
    const VERSION: u16 = 20;
    let size = |bytes: &[u8]| {
        u32::try_from(bytes.len()).map_err(|_| std::io::Error::other("the report is too large"))
    };
    let mut deflate = DeflateEncoder::new(Vec::new(), Compression::default());
    deflate.write_all(data)?;
    let packed = deflate.finish()?;
    let mut crc = Crc::new();
    crc.update(data);

    let mut sums = Vec::new();
    for value in [crc.sum(), size(&packed)?, size(data)?] {
        sums.extend(value.to_le_bytes());
    }
    let short = |out: &mut Vec<u8>, values: &[u16]| {
        out.extend(values.iter().flat_map(|value| value.to_le_bytes()));
    };
    let length = u16::try_from(name.len()).map_err(std::io::Error::other)?;

    let mut out = b"PK\x03\x04".to_vec();
    short(&mut out, &[VERSION, STREAMED, DEFLATE, 0, 0]);
    out.extend([0; 12]);
    short(&mut out, &[length, 0]);
    out.extend(name.as_bytes());
    out.extend(&packed);
    out.extend(b"PK\x07\x08");
    out.extend(&sums);

    let directory = size(&out)?;
    out.extend(b"PK\x01\x02");
    short(&mut out, &[VERSION, VERSION, STREAMED, DEFLATE, 0, 0]);
    out.extend(&sums);
    short(&mut out, &[length, 0, 0, 0, 0]);
    out.extend([0; 8]);
    out.extend(name.as_bytes());
    let length = size(&out)? - directory;
    out.extend(b"PK\x05\x06");
    short(&mut out, &[0, 0, 1, 1]);
    out.extend(length.to_le_bytes());
    out.extend(directory.to_le_bytes());
    short(&mut out, &[0]);
    Ok(out)
}
