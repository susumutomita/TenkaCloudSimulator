use super::*;
use catalog::{
    b2bi,
    mutation::Cancellation,
    store::{Row, write},
};
use rusqlite::Transaction;
use serde_json::{Value, json};
use std::{cell::Cell, time::Duration};
use tenka_sim_core::Task;

const REGION: &str = "us-east-1";
const OUTPUT: &str = "out/0.edi.1970-01-01T00:00:00.000Z.json";
// Same purchase order format as test/e2e/b2bi_transform.py.
const ORDER: &[u8] = b"ISA*00*          *00*          *ZZ*SENDER         *ZZ*RECEIVER       *230101*1200*U*00401*000000001*0*P*>~
GS*PO*SENDER*RECEIVER*20230101*1200*1*X*004010~
ST*850*0001~
BEG*00*SA*PO1001**20240229~
N1*ST*ACME~
N3*1 A ST~
N4*ANYTOWN*NY*12345*US~
PO1*1*3*EA*25.00**BP*SKU-A*VN*WIDGET-A~
PID*F****ALPHA~
SE*8*0001~
GE*1*1~
IEA*1*000000001~
";

struct Fixture;
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        0
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        bytes.fill(7);
        Ok(())
    }
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
    fn log(&self, _: &str) {}
}
impl Policy for Fixture {
    fn decide(&mut self, _: &str, _: &str, _: &str) -> Result<String, Failure> {
        Ok("allowed".into())
    }
}

fn counts(db: &Connection) -> (i64, i64, i64) {
    db.query_row(
        "SELECT (SELECT count(*) FROM aws_b2bi_jobs),
                (SELECT count(*) FROM aws_b2bi_jobs WHERE job_id='expired'),
                (SELECT count(*) FROM aws_s3_versions WHERE bucket='outbox')",
        [],
        |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
    )
    .unwrap()
}

fn current(db: &Connection) -> Vec<u8> {
    db.query_row(
        "SELECT data FROM objects WHERE bucket='outbox' AND key=?",
        [OUTPUT],
        |r| r.get(0),
    )
    .unwrap()
}

struct CancelAfterWrite<'a> {
    objects: Objects<'a>,
    signal: Cancellation,
    reached: Cell<bool>,
}

impl b2bi::Objects for CancelAfterWrite<'_> {
    fn read(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        max: i64,
    ) -> rusqlite::Result<Vec<u8>> {
        self.objects.read(tx, region, bucket, key, max)
    }
    fn bucket(&self, tx: &Transaction<'_>, region: &str, bucket: &str) -> Result<(), Failure> {
        self.objects.bucket(tx, region, bucket)
    }
    fn write(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        data: &[u8],
    ) -> Result<(), Failure> {
        self.objects.write(tx, region, bucket, key, data)?;
        assert_eq!(counts(tx), (0, 0, 2));
        assert_eq!(current(tx), data);
        self.reached.set(true);
        self.signal.cancel();
        Ok(())
    }
}

fn start(db: &Connection, objects: &dyn b2bi::Objects, signal: Cancellation) -> Response<Vec<u8>> {
    let input = json!({"transformerId":"tr-1",
        "inputFile":{"bucketName":"inbox","key":"in/0.edi"},
        "outputLocation":{"bucketName":"outbox","key":"out/"}});
    let req = Request::post("/")
        .header("x-amz-target", "B2BI.StartTransformerJob")
        .header("content-type", "application/x-amz-json-1.0")
        .header("x-simulator-region", REGION)
        .extension(signal)
        .body(input.to_string().into_bytes())
        .unwrap();
    let dispatcher = Dispatcher {
        index: index(),
        regions: &[REGION.into()],
        default_principal: "caller",
    };
    dispatcher.serve(
        &req,
        "rid",
        &mut Tables {
            rds: Default::default(),
            quota: None,
            objects: Some(objects),
            db,
            account: ACCOUNT,
            now: OffsetDateTime::UNIX_EPOCH,
            entropy: &mut |buf: &mut [u8]| Fixture.random(buf),
            policy: &mut Fixture,
            audit: &mut |_, _| {},
        },
    )
}

#[test]
fn cancellation_rolls_back_job_pruning_and_versioned_transformer_output() {
    let mut db = Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    let tx = db.transaction().unwrap();
    let transformer = Row {
        service: "b2bi".into(),
        region: REGION.into(),
        kind: "transformer".into(),
        id: "tr-1".into(),
        arn: format!("arn:aws:b2bi:{REGION}:{ACCOUNT}:transformer/tr-1"),
        seq: 1,
        document: catalog::raw::json_object(
            br#"{
            "fileFormat":"JSON",
            "ediType":{"x12Details":{"transactionSet":"X12_850","version":"VERSION_4010"}}
        }"#,
        )
        .unwrap(),
        ..Row::default()
    };
    write::insert_row(&tx, &transformer).unwrap();
    tx.execute(
        "INSERT INTO aws_b2bi_jobs
            VALUES (?,'expired','tr-1','failed','old',-2592000000,NULL,NULL)",
        [REGION],
    )
    .unwrap();
    for name in ["inbox", "outbox"] {
        tx.execute(
            "INSERT INTO buckets VALUES (?,?,'1970-01-01T00:00:00Z')",
            [name, REGION],
        )
        .unwrap();
    }
    tx.execute(
        "INSERT INTO objects
            VALUES ('inbox','in/0.edi','text/plain','input','1970-01-01T00:00:00Z',?)",
        [ORDER],
    )
    .unwrap();
    buckets::write_json(&tx, &Fixture, REGION, "outbox", OUTPUT, b"{}").unwrap();
    tx.execute(
        "INSERT INTO aws_s3_config(bucket,status) VALUES ('outbox','Enabled')",
        [],
    )
    .unwrap();
    tx.commit().unwrap();

    let cancel = CancelAfterWrite {
        objects: Objects(&Fixture),
        signal: Cancellation::default(),
        reached: Cell::new(false),
    };
    let reply = start(&db, &cancel, cancel.signal.clone());
    assert!(
        cancel.reached.get(),
        "{}",
        String::from_utf8_lossy(reply.body())
    );
    assert_eq!(reply.status(), 500);
    assert!(db.is_autocommit());
    assert_eq!(counts(&db), (1, 1, 1));
    assert_eq!(current(&db), b"{}");

    let reply = start(&db, &cancel.objects, Cancellation::default());
    assert_eq!(
        reply.status(),
        200,
        "{}",
        String::from_utf8_lossy(reply.body())
    );
    let body: Value = serde_json::from_slice(reply.body()).unwrap();
    assert_eq!(counts(&db), (1, 0, 2));
    let saved: Vec<u8> = db
        .query_row(
            "SELECT v.data FROM aws_b2bi_jobs j JOIN aws_s3_versions v
        ON j.output_bucket=v.bucket AND j.output_key=v.key
        WHERE j.job_id=? AND j.status='succeeded' AND v.version<>'null'",
            [body["transformerJobId"].as_str().unwrap()],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(current(&db), saved);
    let order: Value = serde_json::from_slice(&saved).unwrap();
    assert_eq!(order["purchaseOrder"]["poNumber"], "PO1001");
}
