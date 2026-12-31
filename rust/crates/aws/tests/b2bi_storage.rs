//! Synthetic transaction-local files. No provider, network or external bucket.
#[path = "../../aws-catalog/src/b2bi.rs"]
mod b2bi;
use b2bi::{Context, Fault, Objects, Result, partnership};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use time::{Duration, OffsetDateTime};
const START: &str = "StartTransformerJob";
const GET: &str = "GetTransformerJob";
const ORDER:&[u8]=b"ISA*00*          *00*          *ZZ*SENDER         *ZZ*RECEIVER       *230101*1200*U*00401*000000001*0*P*>~GS*PO*SENDER*RECEIVER*20230101*1200*1*X*004010~ST*850*0001~BEG*00*SA*LOCAL-1**20240229~PO1*1*2*EA*3.40**BP*TEST~SE*4*0001~GE*1*1~IEA*1*000000001~";
struct Files;
impl Objects for Files {
    fn read(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        max: usize,
    ) -> Result<Option<Vec<u8>>> {
        Ok(tx.query_row("SELECT data FROM objects JOIN buckets ON bucket=name WHERE region=? AND bucket=? AND key=? AND length(data)<=?",params![region,bucket,key,max as i64],|r|r.get(0)).optional()?)
    }
    fn bucket(&self, tx: &Transaction<'_>, region: &str, bucket: &str) -> Result<()> {
        if !tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM buckets WHERE name=? AND region=?)",
            [bucket, region],
            |r| r.get::<_, bool>(0),
        )? {
            return Err(Fault::Invalid("destination".into()));
        }
        Ok(())
    }
    fn write(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        data: &[u8],
    ) -> Result<()> {
        self.bucket(tx, region, bucket)?;
        tx.execute(
            "INSERT INTO objects VALUES(?,?,'application/json','','',?)",
            params![bucket, key, data],
        )?;
        tx.execute("INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data) VALUES(?,?,'sample',0,'application/json','','',?)",params![bucket,key,data])?;
        Ok(())
    }
}
fn setup(db: &Connection) {
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    db.execute_batch("PRAGMA foreign_keys=ON;
 INSERT INTO buckets VALUES('source','us-east-1',''),('destination','us-east-1','');
 INSERT INTO aws_catalog_resources VALUES('b2bi','us-east-1','transformer','','tr-example','sample','arn:aws:b2bi:us-east-1:000000000000:transformers/tr-example','{\"fileFormat\":\"JSON\",\"status\":\"inactive\",\"ediType\":{\"x12Details\":{\"transactionSet\":\"X12_850\",\"version\":\"VERSION_4010\"}}}','{}',1,1);").unwrap();
    db.execute(
        "INSERT INTO objects VALUES('source','a/order.edi','','','',?)",
        [ORDER],
    )
    .unwrap();
}
fn context() -> Context<'static> {
    Context {
        region: "us-east-1",
        account: "000000000000",
        now: OffsetDateTime::UNIX_EPOCH + Duration::microseconds(12999),
        objects: Some(&Files),
        allow: &|action, arn| {
            matches!(
                (action, arn),
                (
                    "b2bi:StartTransformerJob" | "b2bi:GetTransformerJob",
                    "arn:aws:b2bi:us-east-1:000000000000:transformers/tr-example"
                ) | ("s3:GetObject", "arn:aws:s3:::source/a/order.edi")
                    | (
                        "s3:PutObject",
                        "arn:aws:s3:::destination/out/order.edi.1970-01-01T00:00:00.012Z.json"
                    )
            )
        },
    }
}
fn request() -> Value {
    json!({"transformerId":"tr-example","inputFile":{"bucketName":"source","key":"a/order.edi"},"outputLocation":{"bucketName":"destination","key":"out/"}})
}
fn counts(db: &Connection) -> (i64, i64, i64) {
    db.query_row("SELECT (SELECT count(*) FROM aws_b2bi_jobs),(SELECT count(*) FROM objects WHERE bucket='destination'),(SELECT count(*) FROM aws_s3_versions)",[],|r|Ok((r.get(0)?,r.get(1)?,r.get(2)?))).unwrap()
}
#[test]
fn job_and_output_survive_reopen_and_expire_independently() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    setup(&db);
    let ctx = context();
    let tx = db.transaction().unwrap();
    let mut job = ctx.run(&tx, START, &request()).unwrap();
    let id = job["transformerJobId"].as_str().unwrap();
    assert!(id.starts_with("tj-") && id.len() == 25);
    job["transformerId"] = json!("tr-example");
    tx.commit().unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    assert_eq!(counts(&db), (1, 1, 1));
    let tx = db.transaction().unwrap();
    let reply = ctx.run(&tx, GET, &job).unwrap();
    assert_eq!(reply["status"], "succeeded");
    let key = reply["outputFiles"][0]["key"].as_str().unwrap();
    assert_eq!(key, "out/order.edi.1970-01-01T00:00:00.012Z.json");
    let data:Vec<u8>=tx.query_row("SELECT o.data FROM objects o JOIN aws_s3_versions v USING(bucket,key) WHERE o.key=? AND o.data=v.data",[key],|r|r.get(0)).unwrap();
    assert_eq!(
        serde_json::from_slice::<Value>(&data).unwrap()["purchaseOrder"]["orderDate"],
        "2024-02-29"
    );
    let before = Context {
        now: OffsetDateTime::UNIX_EPOCH + Duration::days(30) + Duration::milliseconds(11),
        ..context()
    };
    assert_eq!(before.run(&tx, GET, &job).unwrap(), reply);
    let expired = Context {
        now: before.now + Duration::milliseconds(1),
        ..context()
    };
    assert_eq!(expired.run(&tx, GET, &job), Err(Fault::Missing));
    assert_eq!(counts(&tx), (1, 1, 1));
    tx.execute("UPDATE objects SET data=X'01' WHERE bucket='source'", [])
        .unwrap();
    let future = Context {
        allow: &|_, _| true,
        ..expired
    };
    let mut failed = future.run(&tx, START, &request()).unwrap();
    failed["transformerId"] = json!("tr-example");
    let result = future.run(&tx, GET, &failed).unwrap();
    assert_eq!(result["status"], "failed");
    assert!(result.get("outputFiles").is_none());
    assert_eq!(counts(&tx), (1, 1, 1));
    tx.commit().unwrap();
}
#[test]
fn validation_denial_and_late_failure_preserve_state() {
    assert!(partnership(&json!({})).is_ok());
    assert!(partnership(&json!({"capabilities":["ca-example"]})).is_ok());
    assert!(partnership(&json!({"capabilities":[]})).is_err());
    let mut db = Connection::open_in_memory().unwrap();
    setup(&db);
    let tx = db.transaction().unwrap();
    for action in ["b2bi:StartTransformerJob", "s3:GetObject", "s3:PutObject"] {
        let denied = Context {
            allow: &|a, _| a != action,
            ..context()
        };
        assert_eq!(denied.run(&tx, START, &request()), Err(Fault::Denied));
    }
    let mut bad = request();
    bad["outputLocation"]["key"] = json!("file");
    assert!(matches!(
        context().run(&tx, START, &bad),
        Err(Fault::Invalid(_))
    ));
    tx.execute(
        "UPDATE aws_catalog_resources SET document=json_set(document,'$.fileFormat','XML')",
        [],
    )
    .unwrap();
    assert!(matches!(
        context().run(&tx, START, &request()),
        Err(Fault::Invalid(_))
    ));
    tx.rollback().unwrap();
    db.execute_batch("INSERT INTO aws_b2bi_jobs VALUES('us-east-1','expired','tr-example','failed','old',-3000000000,NULL,NULL);
 CREATE TRIGGER refuse BEFORE INSERT ON aws_b2bi_jobs BEGIN SELECT RAISE(ABORT,'fixture'); END;").unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(context().run(&tx, START, &request()), Err(Fault::Storage));
    assert_eq!(counts(&tx), (0, 1, 1));
    tx.rollback().unwrap();
    assert_eq!(counts(&db), (1, 0, 0));
}

#[test]
fn region_input_and_retention_limits_are_checked_before_publication() {
    let mut db = Connection::open_in_memory().unwrap();
    setup(&db);
    let tx = db.transaction().unwrap();
    let other = Context {
        region: "us-west-2",
        allow: &|_, _| true,
        ..context()
    };
    assert_eq!(other.run(&tx, START, &request()), Err(Fault::Missing));
    let host = context();
    tx.execute("UPDATE objects SET data=zeroblob(65537)", [])
        .unwrap();
    assert!(matches!(
        host.run(&tx, START, &request()),
        Err(Fault::Invalid(_))
    ));
    tx.execute("UPDATE objects SET data=X'01'", []).unwrap();
    tx.execute(
        "UPDATE buckets SET region='us-west-2' WHERE name='destination'",
        [],
    )
    .unwrap();
    assert_eq!(
        host.run(&tx, START, &request()),
        Err(Fault::Invalid("destination".into()))
    );
    assert_eq!(counts(&tx), (0, 0, 0));
    tx.execute_batch("UPDATE buckets SET region='us-east-1';
 WITH RECURSIVE ids(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM ids WHERE n<500)
 INSERT INTO aws_b2bi_jobs SELECT 'us-east-1','job-'||n,'other','failed','fixture',0,NULL,NULL FROM ids;").unwrap();
    assert_eq!(host.run(&tx, START, &request()), Err(Fault::Limit));
    let wrong = json!({"transformerId":"tr-example","transformerJobId":"job-1"});
    assert_eq!(host.run(&tx, GET, &wrong), Err(Fault::Missing));
    assert_eq!(counts(&tx), (500, 0, 0));
}
