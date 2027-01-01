//! AWS B2BI synchronous jobs. All S3 and job writes share one transaction.
mod x12;
use crate::{
    dispatch::Fields,
    lookup::{Lookup, lookup_path},
    members::text,
    raw::{Fault, Raw},
    references::{Error, Result},
    store::{self, Row, read, write},
    value::Failure,
};
use rusqlite::{OptionalExtension, Transaction, params};
use time::{OffsetDateTime, UtcOffset};

const RETENTION: i64 = 30 * 24 * 60 * 60 * 1000;
const MAX_INPUT: i64 = 64 << 10;
const SUCCESS: &str = "Transformed with the simulator's built-in X12 850 004010 purchase-order mapping; the stored mapping template was not evaluated.";

/// The local S3 adapter reports missing inputs as QueryReturnedNoRows and
/// operator-correctable write or bucket refusals as validation failures.
pub trait Objects {
    fn read(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        max: i64,
    ) -> rusqlite::Result<Vec<u8>>;
    fn bucket(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
    ) -> std::result::Result<(), Failure>;
    fn write(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        data: &[u8],
    ) -> std::result::Result<(), Failure>;
}

fn fault(kind: &str, message: &str) -> Error {
    Failure::from(Fault {
        kind: kind.into(),
        message: message.into(),
    })
    .into()
}
fn invalid(message: &str) -> Error {
    fault("validation", message)
}

fn field<'a>(doc: &'a Fields, path: &str) -> &'a str {
    match lookup_path(doc, path) {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}

fn eligible(doc: &Fields) -> Result<()> {
    if field(doc, "ediType.x12Details.transactionSet") != "X12_850"
        || field(doc, "ediType.x12Details.version") != "VERSION_4010"
    {
        return Err(invalid(
            "This simulator runs only transformers whose ediType is X12 transaction set 850 version 4010.",
        ));
    }
    if field(doc, "fileFormat") != "JSON" {
        return Err(invalid(
            "This simulator runs only transformers whose fileFormat is JSON.",
        ));
    }
    Ok(())
}

fn transformer(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Row> {
    // The job lookup is by region and id alone. Reuse the catalog decoder
    // for the selected ARN so a corrupt document or tag set remains an error.
    let arn:Option<String>=tx.query_row("SELECT arn FROM aws_catalog_resources WHERE service='b2bi' AND region=? AND kind='transformer' AND id=?",params![region,id],|r|r.get(0)).optional().map_err(store::Error::from)?;
    let arn =
        arn.ok_or_else(|| fault("notfound", "The transformer does not exist in this Region."))?;
    Ok(read::find_arn(tx, "b2bi", &arn)?)
}

fn get(tx: &Transaction<'_>, region: &str, id: &str, job: &str, now: i64) -> Result<Fields> {
    let row = tx
        .query_row(
            "SELECT status,message,created_ms,output_bucket,output_key FROM aws_b2bi_jobs
        WHERE region=? AND job_id=? AND transformer_id=?",
            params![region, job, id],
            |r| {
                Ok((
                    r.get::<_, String>(0)?,
                    r.get::<_, String>(1)?,
                    r.get::<_, i64>(2)?,
                    r.get::<_, Option<String>>(3)?,
                    r.get::<_, Option<String>>(4)?,
                ))
            },
        )
        .optional()
        .map_err(store::Error::from)?;
    let Some((status, message, _, bucket, key)) = row.filter(|r| r.2 > now - RETENTION) else {
        return Err(fault(
            "notfound",
            "The transformer job does not exist or was deleted after 30 days.",
        ));
    };
    let mut out = Fields::from([
        ("status".into(), Raw::String(status)),
        ("message".into(), Raw::String(message)),
    ]);
    if let Some(bucket) = bucket {
        let file = Fields::from([
            ("bucketName".into(), Raw::String(bucket)),
            ("key".into(), Raw::String(key.unwrap_or_default())),
        ]);
        out.insert("outputFiles".into(), Raw::Array(vec![Raw::Object(file)]));
    }
    Ok(out)
}

fn prune(tx: &Transaction<'_>, region: &str, now: i64) -> Result<()> {
    tx.execute(
        "DELETE FROM aws_b2bi_jobs WHERE region=? AND created_ms<=?",
        params![region, now - RETENTION],
    )
    .map_err(store::Error::from)?;
    let count: i64 = tx
        .query_row(
            "SELECT count(*) FROM aws_b2bi_jobs WHERE region=?",
            [region],
            |r| r.get(0),
        )
        .map_err(store::Error::from)?;
    if count >= 500 {
        return Err(fault(
            "limit",
            "This Region already holds the simulator limit of 500 retained transformer jobs.",
        ));
    }
    Ok(())
}

fn output_key(input: &str, prefix: &str, now: OffsetDateTime) -> String {
    let now = now.to_offset(UtcOffset::UTC);
    let name = input.rsplit('/').next().unwrap_or_default();
    format!(
        "{prefix}{name}.{}T{:02}:{:02}:{:02}.{:03}Z.json",
        now.date(),
        now.hour(),
        now.minute(),
        now.second(),
        now.millisecond()
    )
}

fn job_id(entropy: &mut dyn crate::generate::Entropy) -> Result<String> {
    let mut bytes = [0; 22];
    entropy
        .fill(&mut bytes)
        .map_err(|_| store::Error::Invalid("catalog generation failed"))?;
    let mut id = String::from("tj-");
    for byte in bytes {
        id.push(b"abcdefghijklmnopqrstuvwxyz0123456789"[(byte % 36) as usize] as char);
    }
    Ok(id)
}

pub(crate) fn run(q: &mut Lookup<'_, '_, '_, '_>, objects: Option<&dyn Objects>) -> Result<Fields> {
    let id = field(q.input, "transformerId");
    let res = q
        .call
        .service
        .definition()
        .resources
        .iter()
        .find(|r| r["Kind"] == "transformer")
        .ok_or(store::Error::Invalid("missing transformer declaration"))?;
    let arn = q.env.arn(
        text(res, "ARN"),
        &Row {
            id: id.into(),
            name: id.into(),
            ..Row::default()
        },
        None,
        q.input,
    );
    q.auth.authorize(&arn)?;
    let region = q.call.region.as_str();
    let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
    if q.call.name == "GetTransformerJob" {
        let tx = q.db.unchecked_transaction().map_err(store::Error::from)?;
        transformer(&tx, region, id)?;
        return get(&tx, region, id, field(q.input, "transformerJobId"), now);
    }
    if q.call.name != "StartTransformerJob" {
        return Err(store::Error::Invalid("unknown transformer job operation").into());
    }
    let bucket = field(q.input, "inputFile.bucketName");
    let key = field(q.input, "inputFile.key");
    let dest = field(q.input, "outputLocation.bucketName");
    let prefix = field(q.input, "outputLocation.key");
    if !prefix.is_empty() && !prefix.ends_with('/') {
        return Err(invalid(
            "The output location key must be empty or end with / because the service names the output file.",
        ));
    }
    if key.is_empty() || key.ends_with('/') {
        return Err(invalid("The input file key must name an object."));
    }
    let objects =
        objects.ok_or_else(|| invalid("This provider has no S3 source for transformer jobs."))?;
    let output = output_key(key, prefix, q.env.now);
    if output.len() > 1024 {
        return Err(invalid("The resulting output key exceeds 1024 bytes."));
    }
    q.auth
        .action("s3:GetObject", &format!("arn:aws:s3:::{bucket}/{key}"))?;
    q.auth
        .action("s3:PutObject", &format!("arn:aws:s3:::{dest}/{output}"))?;
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    eligible(&transformer(&tx, region, id)?.document)?;
    prune(&tx, region, now)?;
    let source=objects.read(&tx,region,bucket,key,MAX_INPUT).optional().map_err(store::Error::from)?
        .filter(|data|data.len()<=MAX_INPUT as usize)
        .ok_or_else(||invalid("The input file must be an existing object of up to 65536 bytes in a bucket of this Region."))?;
    objects.bucket(&tx, region, dest)?;
    let job = job_id(q.env.entropy)?;
    let (status, message, out_bucket, out_key) = match x12::transform(&source) {
        Ok(data) => {
            objects.write(&tx, region, dest, &output, &data)?;
            ("succeeded", SUCCESS.to_owned(), Some(dest), Some(output))
        }
        Err(reason) => ("failed", reason, None, None),
    };
    write::exactly_one(tx.execute("INSERT INTO aws_b2bi_jobs(region,job_id,transformer_id,status,message,created_ms,output_bucket,output_key)
        VALUES(?,?,?,?,?,?,?,?)",params![region,job,id,status,message,now,out_bucket,out_key]))?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(Fields::from([(
        "transformerJobId".into(),
        Raw::String(job),
    )]))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::store::testing::db;
    #[test]
    fn transformer_and_job_retention_use_region_and_exact_boundary() {
        let mut db = db();
        let tx = db.transaction().unwrap();
        let r=Row{service:"b2bi".into(),region:"east".into(),kind:"transformer".into(),id:"tr-1".into(),arn:"arn".into(),seq:1,
        document:crate::raw::json_object(br#"{"fileFormat":"JSON","ediType":{"x12Details":{"transactionSet":"X12_850","version":"VERSION_4010"}}}"#).unwrap(),..Row::default()};
        write::insert_row(&tx, &r).unwrap();
        assert!(transformer(&tx, "west", "tr-1").is_err());
        eligible(&transformer(&tx, "east", "tr-1").unwrap().document).unwrap();
        tx.execute("INSERT INTO aws_b2bi_jobs VALUES ('east','job','tr-1','succeeded','ok',10,'out','key')",[]).unwrap();
        assert!(get(&tx, "east", "tr-1", "other", 10).is_err());
        let before = get(&tx, "east", "tr-1", "job", RETENTION + 9).unwrap();
        assert_eq!(
            before["outputFiles"],
            Raw::Array(vec![Raw::Object(Fields::from([
                ("bucketName".into(), Raw::String("out".into())),
                ("key".into(), Raw::String("key".into()))
            ]))])
        );
        assert!(get(&tx, "east", "tr-1", "job", RETENTION + 10).is_err());
        prune(&tx, "east", RETENTION + 10).unwrap();
        assert!(get(&tx, "east", "tr-1", "job", 10).is_err());
        tx.rollback().unwrap();
    }

    #[test]
    fn output_timestamp_is_utc_with_truncated_milliseconds() {
        let now = time::OffsetDateTime::UNIX_EPOCH + time::Duration::microseconds(12_999);
        assert_eq!(
            output_key("a/b.edi", "orders/", now),
            "orders/b.edi.1970-01-01T00:00:00.012Z.json"
        );
    }
}
