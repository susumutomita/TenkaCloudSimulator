#[path = "../../aws-catalog/src/cloudhsm_backups.rs"]
mod backups;
#[path = "../../aws-catalog/src/cloudhsm.rs"]
mod cloudhsm;
use backups::{Fault, Operation, change, describe, preflight};
use rusqlite::{Connection, params};
use serde_json::json;
use std::{collections::BTreeMap, time::Duration};
const REGION: &str = "us-east-1";
const ARN: &str = "arn:aws:cloudhsm:us-east-1:000000000000:backup/backup-aaaaaaaaaaa";
fn setup(db: &Connection) {
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    let policy = json!({"BackupRetentionPolicy":{"Type":"DAYS","Value":"7"}});
    cloudhsm::cluster("hsm2m.medium", Some("FIPS"), None, Some(("DAYS", "7"))).unwrap();
    assert!(cloudhsm::Filters::parse(cloudhsm::Resource::Cluster, &BTreeMap::new()).is_ok());
    db.execute("INSERT INTO aws_catalog_resources VALUES('cloudhsmv2',?,'cluster','','cluster-aaaaaaaaaaa','demo','cluster',?,'{}',1,1)",[REGION,&policy.to_string()]).unwrap();
    for (seq, letter) in [(2, "a"), (3, "b")] {
        let id = format!("backup-{}", letter.repeat(11));
        let arn = format!("arn:aws:cloudhsm:{REGION}:000000000000:backup/{id}");
        let doc = json!({"BackupId":id,"BackupArn":arn,"ClusterId":"cluster-aaaaaaaaaaa","CreateTimestamp":"1970-01-01T00:00:00Z","BackupState":"READY","NeverExpires":false,"simulatorClusterCertificate":"synthetic"});
        db.execute("INSERT INTO aws_catalog_resources VALUES('cloudhsmv2',?,'backup','',?,?,?,?, '{}',?,1)",params![REGION,id,id,arn,doc.to_string(),seq]).unwrap();
    }
}
#[test]
fn lifecycle_reopen_and_deadline() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    setup(&db);
    let day = Duration::from_secs(86400);
    let tx = db.transaction().unwrap();
    assert_eq!(
        change(&tx, REGION, ARN, day, Operation::Delete, |_, _| false),
        Err(Fault::Denied)
    );
    let edited = change(&tx, REGION, ARN, day, Operation::Modify(true), |a, r| {
        a == "cloudhsm:ModifyBackupAttributes" && r == ARN
    })
    .unwrap();
    assert!(
        edited["Backup"]
            .get("simulatorClusterCertificate")
            .is_none()
    );
    assert_eq!(edited["Backup"]["NeverExpires"], true);
    let deleted = change(&tx, REGION, ARN, day, Operation::Delete, |_, _| true).unwrap();
    assert_eq!(deleted["Backup"]["DeleteTimestamp"], "1970-01-09T00:00:00Z");
    assert_eq!(
        change(&tx, REGION, ARN, day, Operation::Delete, |_, _| true),
        Err(Fault::Invalid)
    );
    tx.commit().unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let tx = db.transaction().unwrap();
    let restored = change(&tx, REGION, ARN, day * 2, Operation::Restore, |_, _| true).unwrap();
    assert!(restored["Backup"].get("DeleteTimestamp").is_none());
    change(
        &tx,
        REGION,
        ARN,
        day * 2,
        Operation::Modify(false),
        |_, _| true,
    )
    .unwrap();
    preflight(&tx, REGION, day * 7).unwrap();
    let filter = BTreeMap::from([("states".into(), vec!["pending_deletion".into()])]);
    let rows = describe(&tx, REGION, &filter, false, |a, r| {
        a == "cloudhsm:DescribeBackups" && r == "*"
    })
    .unwrap();
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0]["BackupArn"], ARN);
    assert_eq!(rows[0]["DeleteTimestamp"], "1970-01-15T00:00:00Z");
    preflight(&tx, REGION, day * 14).unwrap();
    assert_eq!(
        change(&tx, REGION, ARN, day * 14, Operation::Restore, |_, _| true),
        Err(Fault::Missing)
    );
    assert_eq!(
        describe(&tx, REGION, &BTreeMap::new(), false, |_, _| true)
            .unwrap()
            .len(),
        1
    );
    tx.commit().unwrap()
}
#[test]
fn failed_write_cannot_report_success() {
    let mut db = Connection::open_in_memory().unwrap();
    setup(&db);
    db.execute_batch("CREATE TRIGGER skip BEFORE UPDATE ON aws_catalog_resources BEGIN SELECT RAISE(IGNORE); END;").unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(
        change(
            &tx,
            REGION,
            ARN,
            Duration::ZERO,
            Operation::Delete,
            |_, _| true
        ),
        Err(Fault::Storage)
    );
    tx.rollback().unwrap();
}

#[test]
fn cluster_placement_restore_and_reopen() {
    use backups::clusters::{self, Scope};
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    setup(&db);
    db.execute_batch("INSERT INTO aws_catalog_sequence VALUES(1,4);
    UPDATE aws_catalog_resources SET document=json_set(document,'$.Mode','NON_FIPS') WHERE kind='backup';").unwrap();
    for (id, vpc, zone) in [
        ("a", "v", "east"),
        ("b", "v", "west"),
        ("c", "w", "west"),
        ("d", "v", "east"),
    ] {
        let doc = json!({"ID":id,"Region":REGION,"Kind":"AWS::EC2::Subnet","StackID":"ec2:native","Revision":1,"VPCID":vpc,"AvailabilityZone":zone});
        db.execute(
            "INSERT INTO aws_ec2_network_resources VALUES(?,?,'ec2:native','AWS::EC2::Subnet',?,1)",
            params![REGION, id, doc.to_string()],
        )
        .unwrap();
    }
    let scope = Scope {
        account: "000000000000",
        region: REGION,
    };
    let id = "cluster-bbbbbbbbbbb";
    let mut args = json!({"Mode":"NON_FIPS","HsmType":"hsm2m.medium","SourceBackupId":"backup-aaaaaaaaaaa","TagList":[{"Key":"team","Value":"blue"}]});
    let tx = db.transaction().unwrap();
    for subnet in ["c", "d", "missing"] {
        args["SubnetIds"] = json!(["a", subnet]);
        assert_eq!(
            clusters::create(&tx, &scope, &args, id, Duration::ZERO, |_, _| true),
            Err(Fault::Invalid)
        );
    }
    args["SubnetIds"] = json!(["a", "b"]);
    assert_eq!(
        clusters::create(&tx, &scope, &args, id, Duration::ZERO, |action, _| action
            != "cloudhsm:TagResource"),
        Err(Fault::Denied)
    );
    assert_eq!(
        clusters::create(&tx, &scope, &args, id, Duration::ZERO, |_, arn| arn != ARN),
        Err(Fault::Denied)
    );
    tx.execute_batch("CREATE TRIGGER ignore_insert BEFORE INSERT ON aws_catalog_resources BEGIN SELECT RAISE(IGNORE); END;").unwrap();
    assert_eq!(
        clusters::create(&tx, &scope, &args, id, Duration::ZERO, |_, _| true),
        Err(Fault::Storage)
    );
    tx.rollback().unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(
        tx.query_row("SELECT next FROM aws_catalog_sequence", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        4
    );
    let made = clusters::create(&tx, &scope, &args, id, Duration::ZERO, |_, _| true).unwrap();
    assert_eq!(made["Cluster"]["State"], "INITIALIZED");
    assert_eq!(
        made["Cluster"]["SubnetMapping"],
        json!({"east":"a","west":"b"})
    );
    assert_eq!(
        made["Cluster"]["Certificates"]["ClusterCertificate"],
        "synthetic"
    );
    assert_eq!(made["Cluster"]["TagList"], args["TagList"]);
    let change = json!({"ClusterId":id,"BackupRetentionPolicy":{"Type":"DAYS","Value":"30"}});
    let mut unsupported = change.clone();
    unsupported["HsmType"] = json!("hsm2m.medium");
    assert_eq!(
        clusters::modify(&tx, &scope, &unsupported, |_, _| true),
        Err(Fault::Invalid)
    );
    let updated = clusters::modify(&tx, &scope, &change, |action, target| {
        action == "cloudhsm:ModifyCluster" && target.ends_with(id)
    })
    .unwrap();
    tx.commit().unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let tx = db.transaction().unwrap();
    let filter = BTreeMap::from([("clusterIds".into(), vec![id.into()])]);
    assert_eq!(
        clusters::describe(&tx, &scope, &filter, |_, _| false),
        Err(Fault::Denied)
    );
    assert_eq!(
        clusters::describe(&tx, &scope, &filter, |_, _| true).unwrap(),
        vec![updated["Cluster"].clone()]
    );
}

#[test]
fn copy_authorizes_inherited_tags_and_rolls_back_quota_eviction() {
    use backups::{clusters::Scope, copy::run};
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    setup(&db);
    let dest = "us-west-2";
    let scope = Scope {
        region: REGION,
        account: "000000000000",
    };
    let input = json!({"BackupId":"backup-aaaaaaaaaaa","DestinationRegion":dest});
    db.execute_batch("INSERT INTO aws_catalog_sequence VALUES(1,204);
 UPDATE aws_catalog_resources SET tags='{\"team\":\"blue\"}',document=json_set(document,'$.HsmType','hsm2m.medium','$.Mode','FIPS') WHERE kind='backup';").unwrap();
    let tx = db.transaction().unwrap();
    let copy = |tx: &rusqlite::Transaction<'_>, tag: bool| {
        run(
            tx,
            &scope,
            &[REGION, dest],
            &input,
            "backup-ccccccccccc",
            Duration::from_secs(1),
            |action, target| match action {
                "cloudhsm:CopyBackupToRegion" => target == ARN,
                "cloudhsm:TagResource" => {
                    tag && target
                        == "arn:aws:cloudhsm:us-west-2:000000000000:backup/backup-ccccccccccc"
                }
                _ => false,
            },
        )
    };
    assert_eq!(copy(&tx, false), Err(Fault::Denied));
    let mut override_input = input.clone();
    override_input["TagList"] =
        json!([{"Key":"team","Value":"first"},{"Key":"team","Value":"last"}]);
    run(
        &tx,
        &scope,
        &[dest],
        &override_input,
        "backup-ddddddddddd",
        Duration::from_secs(1),
        |_, _| true,
    )
    .unwrap();
    let listed = describe(&tx, dest, &BTreeMap::new(), false, |_, _| true).unwrap();
    assert_eq!(listed[0]["TagList"], json!([{"Key":"team","Value":"last"}]));
    tx.rollback().unwrap();
    let tx = db.transaction().unwrap();
    for i in 0..200 {
        let id = format!("backup-{i:011}");
        let arn = format!("arn:aws:cloudhsm:{dest}:000000000000:backup/{id}");
        let doc = json!({"BackupId":id,"BackupArn":arn,"BackupState":"READY"});
        tx.execute("INSERT INTO aws_catalog_resources VALUES('cloudhsmv2',?,'backup','',?,?,?,?, '{}',?,1)",params![dest,id,id,arn,doc.to_string(),4+i]).unwrap();
    }
    assert_eq!(copy(&tx, true), Err(Fault::Limit));
    tx.execute_batch("UPDATE aws_catalog_resources SET document=json_set(document,'$.BackupState','PENDING_DELETION','$.DeleteTimestamp','2030-01-01T00:00:00Z') WHERE seq=5;
 CREATE TRIGGER reject_copy BEFORE INSERT ON aws_catalog_resources BEGIN SELECT RAISE(ABORT,'failed'); END;").unwrap();
    tx.commit().unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(copy(&tx, true), Err(Fault::Storage));
    tx.rollback().unwrap();
    assert_eq!(
        db.query_row("SELECT next FROM aws_catalog_sequence", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        204
    );
    assert_eq!(
        db.query_row(
            "SELECT count(*) FROM aws_catalog_resources WHERE seq=5",
            [],
            |r| r.get::<_, i64>(0)
        )
        .unwrap(),
        1
    );
    db.execute_batch("DROP TRIGGER reject_copy").unwrap();
    let tx = db.transaction().unwrap();
    let result = copy(&tx, true).unwrap();
    assert_eq!(result["DestinationBackup"]["SourceRegion"], REGION);
    assert_eq!(result["DestinationBackup"].as_object().unwrap().len(), 4);
    tx.commit().unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let tx = db.transaction().unwrap();
    let rows = describe(&tx, dest, &BTreeMap::new(), false, |_, _| true).unwrap();
    assert_eq!(rows.len(), 200);
    assert!(!rows.iter().any(|v| v["BackupId"] == "backup-00000000001"));
    let copy = rows.last().unwrap();
    assert_eq!(copy["SourceBackup"], input["BackupId"]);
    assert_eq!(copy["TagList"], json!([{"Key":"team","Value":"blue"}]));
    assert!(copy.get("simulatorClusterCertificate").is_none());
}

#[test]
fn tags_and_cluster_deletion_leave_backups_independent() {
    use backups::clusters::{Scope, TagOperation::*, delete, resource_tags};
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    setup(&db);
    let scope = Scope {
        account: "000000000000",
        region: REGION,
    };
    let id = "cluster-aaaaaaaaaaa";
    let cluster_arn = format!("arn:aws:cloudhsm:{REGION}:000000000000:cluster/{id}");
    let tx = db.transaction().unwrap();
    tx.execute_batch(
        "DELETE FROM aws_catalog_resources WHERE kind='cluster';
        INSERT INTO aws_catalog_sequence VALUES(1,4);",
    )
    .unwrap();
    let subnet = "subnet-0000000a";
    let doc = json!({"ID":subnet,"Region":REGION,"Kind":"AWS::EC2::Subnet","StackID":"ec2:native","Revision":1,"VPCID":"vpc-1","AvailabilityZone":"us-east-1a"});
    tx.execute(
        "INSERT INTO aws_ec2_network_resources VALUES(?,?,'ec2:native','AWS::EC2::Subnet',?,1)",
        params![REGION, subnet, doc.to_string()],
    )
    .unwrap();
    let tags = json!([{"Key":"stage","Value":"dev"},{"Key":"team","Value":"a"},{"Key":"team","Value":"b"}]);
    let request =
        json!({"Mode":"NON_FIPS","HsmType":"hsm2m.medium","SubnetIds":[subnet],"TagList":tags});
    let made = backups::clusters::create(
        &tx,
        &scope,
        &request,
        id,
        Duration::from_secs(1793966400),
        |_, _| true,
    )
    .unwrap();
    assert_eq!(made["Cluster"]["TagList"][1]["Value"], "b");
    for (resource, target) in [(id, cluster_arn.as_str()), ("backup-aaaaaaaaaaa", ARN)] {
        let lookup = json!({"ResourceId":resource});
        let input = json!({"ResourceId":resource,"TagList":tags});
        assert_eq!(
            resource_tags(&tx, &scope, &input, Tag, |_, _| false),
            Err(Fault::Denied)
        );
        assert_eq!(
            resource_tags(&tx, &scope, &input, Tag, |a, r| a == "cloudhsm:TagResource"
                && r == target)
            .unwrap(),
            json!({})
        );
        let list = || {
            resource_tags(&tx, &scope, &lookup, List, |a, r| {
                a == "cloudhsm:ListTags" && r == target
            })
            .unwrap()
        };
        let before = json!({"TagList":[{"Key":"stage","Value":"dev"},{"Key":"team","Value":"b"}]});
        assert_eq!(list(), before);
        let too_many: Vec<_> = (0..49)
            .map(|i| json!({"Key":i.to_string(),"Value":"a"}))
            .collect();
        assert_eq!(
            resource_tags(
                &tx,
                &scope,
                &json!({"ResourceId":resource,"TagList":too_many}),
                Tag,
                |_, _| true
            ),
            Err(Fault::Limit)
        );
        assert_eq!(list(), before);
        resource_tags(
            &tx,
            &scope,
            &json!({"ResourceId":resource,"TagList":[{"Key":"stage","Value":"test"}]}),
            Tag,
            |_, _| true,
        )
        .unwrap();
        resource_tags(
            &tx,
            &scope,
            &json!({"ResourceId":resource,"TagKeyList":["team"]}),
            Untag,
            |a, r| a == "cloudhsm:UntagResource" && r == target,
        )
        .unwrap();
    }
    assert_eq!(delete(&tx, &scope, id, |_, _| false), Err(Fault::Denied));
    tx.execute("INSERT INTO aws_catalog_resources VALUES('cloudhsmv2',?,'hsm',?,'child','child','child',json_object('ClusterId',?),'{}',4,1)",[REGION,id,id]).unwrap();
    assert_eq!(delete(&tx, &scope, id, |_, _| true), Err(Fault::Dependents));
    tx.execute("DELETE FROM aws_catalog_resources WHERE arn='child'", [])
        .unwrap();
    tx.commit().unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let tx = db.transaction().unwrap();
    let removed = delete(&tx, &scope, id, |a, r| {
        a == "cloudhsm:DeleteCluster" && r == cluster_arn
    })
    .unwrap();
    let expected = json!([{"Key":"stage","Value":"test"}]);
    assert_eq!(removed["Cluster"]["State"], "DELETE_IN_PROGRESS");
    assert_eq!(removed["Cluster"]["TagList"], expected);
    tx.commit().unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let tx = db.transaction().unwrap();
    assert_eq!(delete(&tx, &scope, id, |_, _| true), Err(Fault::Missing));
    assert!(
        backups::clusters::describe(&tx, &scope, &BTreeMap::new(), |_, _| true)
            .unwrap()
            .is_empty()
    );
    assert_eq!(
        resource_tags(
            &tx,
            &scope,
            &json!({"ResourceId":"backup-aaaaaaaaaaa"}),
            List,
            |_, _| true
        )
        .unwrap()["TagList"],
        expected
    );
}
