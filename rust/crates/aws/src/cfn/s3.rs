//! Native buckets share the stack transaction, including tags, lifecycle
//! rules and the generation bound to the creating stack.
use super::{
    Error, Result, from_json,
    records::{Record, Resource, internal},
};
use crate::{
    buckets::{config, public_access, state},
    parameters::wire::encode,
};
use rusqlite::{OptionalExtension, Transaction};
use sha2::{Digest, Sha256};
use tenka_sim_core::{Host, id};
use tenka_sim_rules::{
    buckets::Failure,
    cfn::{Object, s3 as rules},
};

pub(super) fn actions(resource: &Resource, deleting: bool) -> Vec<&'static str> {
    rules::actions(|key| resource.properties.get(key).is_some(), deleting)
}

fn settings(host: &dyn Host, props: &Object) -> Result<rules::Settings> {
    rules::settings(props, || {
        id::random_hex::<16>(host).map_err(|message| Failure::new("InternalError", message))
    })
    .map_err(Error::validation)
}

pub(super) fn compile(
    host: &dyn Host,
    stack: &str,
    stack_id: &str,
    logical: &str,
    props: &Object,
) -> Result<String> {
    settings(host, props)?;
    let digest = Sha256::new()
        .chain_update(stack_id)
        .chain_update([0])
        .chain_update(logical)
        .finalize();
    let first = u64::from_be_bytes(digest[..8].try_into().unwrap());
    let suffix = format!("{first:016x}");
    rules::name(stack, logical, props, &suffix).map_err(Error::validation)
}

fn translate(error: Failure) -> Error {
    match error.code {
        "BucketAlreadyExists" | "BucketAlreadyOwnedByYou" => Error(
            "AlreadyExistsException",
            "S3 bucket already exists; stack adoption is unsupported.".into(),
        ),
        "ServiceUnavailable" => Error("LimitExceededException", error.message.into_owned()),
        "BucketNotEmpty" => Error::validation(
            "S3 bucket retains objects, versions, delete markers or multipart uploads; empty it explicitly before DeleteStack.",
        ),
        _ => internal(),
    }
}

pub(super) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    record: &Record,
    resource: &Resource,
) -> Result<()> {
    let bucket = &resource.physical_id;
    let props = from_json(&resource.properties);
    let conf = settings(host, props.object().unwrap_or(&Object::new()))?;
    state::create(tx, host, bucket, &record.region).map_err(translate)?;
    if !conf.status.is_empty() {
        tx.execute(
            "UPDATE aws_s3_config SET status=? WHERE bucket=?",
            (&conf.status, bucket),
        )?;
    }
    if let Some(flags) = conf.access {
        tx.execute(
            "UPDATE aws_s3_config SET public_access=? WHERE bucket=?",
            (encode(&public_access::Settings(flags)), bucket),
        )?;
    }
    if let Some(entries) = conf.lifecycle {
        tx.execute(
            "UPDATE aws_s3_config SET lifecycle=? WHERE bucket=?",
            (encode(&entries), bucket),
        )?;
    }
    config::write_tags(tx, bucket, conf.tags).map_err(translate)?;

    if !record.resources.iter().any(|r| r.custom.is_some()) {
        return Ok(());
    }
    let generation = id::random_hex::<16>(host).map_err(|_| internal())?;
    tx.execute(
        "INSERT INTO aws_s3_bucket_generations(bucket,generation)
        SELECT name,? FROM buckets WHERE name=? AND region=? ON CONFLICT(bucket) DO NOTHING",
        (&generation, bucket, &record.region),
    )?;
    let count = tx.execute(
        "INSERT INTO aws_cfn_custom_buckets(stack_id,bucket,generation)
        SELECT ?,g.bucket,g.generation FROM aws_s3_bucket_generations g
        JOIN buckets b ON g.bucket=b.name WHERE b.name=? AND b.region=? AND g.generation<>''",
        (&record.id, bucket, &record.region),
    )?;
    if count != 1 {
        return Err(internal());
    }
    Ok(())
}

pub(super) fn remove(tx: &Transaction<'_>, record: &Record, resource: &Resource) -> Result<()> {
    let bucket = &resource.physical_id;
    let sql = "SELECT EXISTS(SELECT 1 FROM aws_s3_bucket_generations g
        JOIN aws_cfn_ownership o ON o.physical_id=g.bucket AND o.namespace='' AND o.kind='AWS::S3::Bucket'
        WHERE g.bucket=b.bucket AND g.generation=b.generation AND o.stack_id=b.stack_id)
        FROM aws_cfn_custom_buckets b WHERE b.stack_id=? AND b.bucket=?";
    let bound: Option<bool> = tx
        .query_row(sql, (&record.id, bucket), |r| r.get(0))
        .optional()?;
    match bound {
        Some(false) => {
            if tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM buckets WHERE name=?)",
                [bucket],
                |r| r.get(0),
            )? {
                return Err(Error::validation(
                    "The S3 bucket was replaced. Stack deletion refused.",
                ));
            }
            return Ok(());
        }
        Some(true) => {
            // Purge only if every key and writer group ends in a confirmed
            // callback delete marker. A single unowned version blocks cleanup.
            let sql = "DELETE FROM aws_s3_versions WHERE bucket=? AND NOT EXISTS (
                SELECT 1 FROM aws_s3_versions v
                LEFT JOIN aws_cfn_custom_versions c ON c.seq=v.seq AND c.stack_id=?
                WHERE v.bucket=? GROUP BY v.key,c.logical_id
                HAVING max(v.seq) <> max(CASE WHEN v.marker=1 AND c.confirmed=1 THEN v.seq ELSE 0 END)
            )";
            tx.execute(sql, (bucket, &record.id, bucket))?;
        }
        None => {} // Older stacks cannot claim version history during deletion.
    }
    match state::delete(tx, bucket) {
        Err(e) if e.code == "NoSuchBucket" => Ok(()),
        result => result.map_err(translate),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    use std::time::Duration;
    use tenka_sim_core::Task;

    struct Fixture;
    impl Host for Fixture {
        fn unix_millis(&self) -> i64 {
            123
        }
        fn elapsed(&self) -> Duration {
            Duration::ZERO
        }
        fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
            buf.fill(7);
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

    fn stack(tx: &Transaction<'_>, custom: bool) -> Result<(Record, Resource)> {
        let record = Record {
            id: "stack-id".into(),
            region: "us-east-1".into(),
            name: "MyStack".into(),
            resources: if custom {
                vec![Resource {
                    kind: "Custom::Fixture".into(),
                    custom: Some(serde_json::from_value(json!({})).unwrap()),
                    ..Default::default()
                }]
            } else {
                vec![]
            },
            ..Default::default()
        };
        tx.execute(
            "INSERT INTO aws_cfn_stacks VALUES(?,?,?,'{}')",
            (&record.region, &record.name, &record.id),
        )?;
        let properties = json!({
            "VersioningConfiguration":{"Status":"Enabled"},
            "PublicAccessBlockConfiguration":{"IgnorePublicAcls":true},
            "Tags":[{"Key":"z","Value":"last"},{"Key":"a","Value":"first"}],
            "BucketEncryption":{"ServerSideEncryptionConfiguration":[{"BucketKeyEnabled":false,"ServerSideEncryptionByDefault":{"SSEAlgorithm":"AES256"}}]},
            "LifecycleConfiguration":{"Rules":[{"Status":"Enabled","ExpirationInDays":2}]}
        });
        let physical_id = compile(
            &Fixture,
            &record.name,
            &record.id,
            "MyBucket",
            from_json(&properties).object().unwrap(),
        )?;
        assert_eq!(physical_id, "mystack-mybucket-fa319f516ce45cac");
        let resource = Resource {
            physical_id,
            properties,
            kind: "AWS::S3::Bucket".into(),
            ..Default::default()
        };
        tx.execute(
            "INSERT INTO aws_cfn_ownership VALUES('',?,?,?)",
            (&resource.kind, &resource.physical_id, &record.id),
        )?;
        create(tx, &Fixture, &record, &resource)?;
        Ok((record, resource))
    }

    #[test]
    fn plain_stack_creates_no_callback_bindings() {
        let mut db = crate::schema::test_db().unwrap();
        let tx = db.transaction().unwrap();
        let (record, resource) = stack(&tx, false).unwrap();
        for table in ["aws_s3_bucket_generations", "aws_cfn_custom_buckets"] {
            assert_eq!(
                tx.query_row(&format!("SELECT count(*) FROM {table}"), [], |r| r
                    .get::<_, i64>(0))
                    .unwrap(),
                0
            );
        }
        remove(&tx, &record, &resource).unwrap();
    }
    #[test]
    fn settings_and_ownership() {
        let mut db = crate::schema::test_db().unwrap();
        let tx = db.transaction().unwrap();
        let (record, resource) = stack(&tx, true).unwrap();
        assert_eq!(
            actions(&resource, false),
            [
                "s3:CreateBucket",
                "s3:PutBucketVersioning",
                "s3:PutBucketPublicAccessBlock",
                "s3:PutBucketTagging",
                "s3:PutEncryptionConfiguration",
                "s3:PutLifecycleConfiguration"
            ]
        );
        assert_eq!(actions(&resource, true), ["s3:DeleteBucket"]);
        let sql = "SELECT status,public_access,lifecycle,document FROM aws_s3_config JOIN aws_s3_tags USING(bucket)";
        let (status, access, lifecycle, tags): (String, String, String, String) = tx
            .query_row(sql, [], |r| {
                Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?))
            })
            .unwrap();
        assert_eq!(status, "Enabled");
        assert_eq!(
            access,
            r#"{"BlockPublicAcls":false,"IgnorePublicAcls":true,"BlockPublicPolicy":false,"RestrictPublicBuckets":false}"#
        );
        assert_eq!(
            lifecycle,
            r#"[{"ID":"07070707070707070707070707070707","Filter":{"Prefix":""},"Status":"Enabled","Expiration":{"Days":2}}]"#
        );
        assert_eq!(
            tags,
            r#"[{"Key":"a","Value":"first"},{"Key":"z","Value":"last"}]"#
        );
        assert_eq!(
            create(&tx, &Fixture, &record, &resource).unwrap_err().0,
            "AlreadyExistsException"
        );
        state::delete(&tx, &resource.physical_id).unwrap();
        state::create(&tx, &Fixture, &resource.physical_id, &record.region).unwrap();
        assert_eq!(
            remove(&tx, &record, &resource).unwrap_err().1,
            "The S3 bucket was replaced. Stack deletion refused."
        );
        state::delete(&tx, &resource.physical_id).unwrap();
        remove(&tx, &record, &resource).unwrap();
    }

    #[test]
    fn only_confirmed_callback_history_is_removable() {
        let mut db = crate::schema::test_db().unwrap();
        let tx = db.transaction().unwrap();
        let (record, resource) = stack(&tx, true).unwrap();
        for (version, marker) in [("v1", false), ("v2", true)] {
            let sql="INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data)
                VALUES(?,'key',?,?,'','','',x'')";
            tx.execute(sql, (&resource.physical_id, version, marker))
                .unwrap();
        }
        assert_eq!(
            remove(&tx, &record, &resource).unwrap_err().0,
            "ValidationError"
        );
        let sql = "INSERT INTO aws_cfn_custom_versions(seq,stack_id,logical_id,request_id)
            SELECT seq,?,'custom','request' FROM aws_s3_versions";
        tx.execute(sql, [&record.id]).unwrap();
        assert_eq!(
            remove(&tx, &record, &resource).unwrap_err().0,
            "ValidationError"
        );
        assert_eq!(
            tx.execute("UPDATE aws_cfn_custom_versions SET confirmed=1", [])
                .unwrap(),
            2
        );
        remove(&tx, &record, &resource).unwrap();
        assert_eq!(
            tx.query_row("SELECT count(*) FROM buckets", [], |r| r.get::<_, i64>(0))
                .unwrap(),
            0
        );
    }

    #[test]
    fn invalid_properties_precede_bad_name() {
        for (field, message) in [
            (
                json!({"VersioningConfiguration":{"Status":"Disabled"}}),
                "S3 versioning Status must be Enabled or Suspended.",
            ),
            (
                json!({"PublicAccessBlockConfiguration":{"IgnorePublicAcls":"true"}}),
                "Public access block requires supported boolean fields.",
            ),
            (
                json!({"Tags":[{"Key":"a","Value":0}]}),
                "S3 tag Key and Value must be strings.",
            ),
            (
                json!({"LifecycleConfiguration":{"Rules":[{"Status":"Disabled","ExpirationInDays":"2.5"}]}}),
                "LifecycleConfiguration: ExpirationInDays must be a whole number.",
            ),
            (json!({}), "Invalid explicit S3 BucketName."),
        ] {
            let mut props = from_json(&field).object().unwrap().clone();
            props.insert("BucketName".into(), from_json(&json!("Invalid")));
            assert_eq!(
                compile(&Fixture, "stack", "id", "logical", &props)
                    .unwrap_err()
                    .1,
                message
            );
        }
    }
}
