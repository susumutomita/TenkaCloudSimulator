use super::*;

#[test]
fn fsx_metadata_changes_are_volume_scoped() {
    let db = store::testing::db();
    let mut send = json_service(&db, "fsx", "AWSSimbaAPIService_v20180301");
    let id = "fsvolsnap-0123456789abcdef0";
    for (seq, key, volume, name) in [
        (1, id, "one", "original"),
        (2, "fsvolsnap-0123456789abcdef1", "one", "taken"),
        (3, "fsvolsnap-0123456789abcdef2", "two", "new"),
    ] {
        seed(
            &db,
            "fsx",
            "snapshot",
            key,
            seq,
            json!({"SnapshotId":key,"VolumeId":volume,"Name":name}),
        );
    }
    for name in [".", "..", "taken"] {
        send("UpdateSnapshot", json!({"SnapshotId":id,"Name":name}), 400);
    }
    assert_eq!(
        send("DescribeSnapshots", json!({"SnapshotIds":[id]}), 200)["Snapshots"][0]["Name"],
        "original"
    );
    assert_eq!(
        send("UpdateSnapshot", json!({"SnapshotId":id,"Name":"new"}), 200)["Snapshot"]["Name"],
        "new"
    );
    for (seq, kind, key, id, op, state) in [
        (
            4,
            "backup",
            "BackupId",
            "backup-0123456789abcdef0",
            "DeleteBackup",
            "DELETED",
        ),
        (
            5,
            "fileCache",
            "FileCacheId",
            "fc-0123456789abcdef0",
            "DeleteFileCache",
            "DELETING",
        ),
    ] {
        seed(
            &db,
            "fsx",
            kind,
            id,
            seq,
            json!({(key):id,"Lifecycle":"AVAILABLE"}),
        );
        assert_eq!(send(op, json!({(key):id}), 200)["Lifecycle"], state);
        send(op, json!({(key):id}), 400);
    }
}
#[test]
fn custom_pool_must_be_empty_before_deletion() {
    let db = store::testing::db();
    let mut send = json_service(&db, "storagegateway", "StorageGateway_20130630");
    let create = |name: &str| json!({"PoolName":name,"StorageClass":"GLACIER"});
    let arn = send("CreateTapePool", create("archive"), 200)["PoolARN"]
        .as_str()
        .unwrap()
        .to_owned();
    let id = arn.rsplit('/').next().unwrap();
    seed(
        &db,
        "storagegateway",
        "tape",
        "tape1",
        100,
        json!({"PoolId":id}),
    );
    send("DeleteTapePool", json!({"PoolARN":arn}), 400);
    let other = send("CreateTapePool", create("empty"), 200)["PoolARN"].clone();
    send("DeleteTapePool", json!({"PoolARN":other}), 200);
    let list = send("ListTapePools", json!({}), 200);
    assert_eq!(list["PoolInfos"].as_array().unwrap().len(), 1);
    assert_eq!(list["PoolInfos"][0]["PoolARN"], arn);
}

#[test]
fn gateway_cache_changes_are_atomic() {
    let db = store::testing::db();
    let mut send = json_service(&db, "storagegateway", "StorageGateway_20130630");
    for (seq, kind, state, expected) in [
        (1, "CACHED", "RUNNING", ""),
        (2, "FILE_S3", "RUNNING", ""),
        (3, "VTL", "RUNNING", ""),
        (4, "STORED", "RUNNING", "NotSupported"),
        (5, "VTL", "SHUTDOWN", "GatewayNotConnected"),
        (6, "CACHED", "UNKNOWN", "GatewayNotConnected"),
    ] {
        let arn = seed(
            &db,
            "storagegateway",
            "gateway",
            &format!("sgw-{seq:08}"),
            seq,
            json!({"GatewayType":kind,"GatewayState":state,"Disks":[{"DiskId":"a","DiskStatus":"present"},{"DiskId":"b"}]}),
        );
        let add = json!({"GatewayARN":arn,"DiskIds":["a","b"]});
        if !expected.is_empty() {
            assert_eq!(send("AddCache", add, 400)["error"]["errorCode"], expected);
            continue;
        }
        for (id, reason) in [("missing", "DiskDoesNotExist"), ("a", "InvalidParameters")] {
            assert_eq!(
                send(
                    "AddCache",
                    json!({"GatewayARN":arn,"DiskIds":["a",id]}),
                    400
                )["error"]["errorCode"],
                reason
            );
        }
        let list = json!({"GatewayARN":arn});
        assert!(
            send("ListLocalDisks", list.clone(), 200)["Disks"][0]
                .get("DiskAllocationType")
                .is_none()
        );
        assert_eq!(send("AddCache", add.clone(), 200)["GatewayARN"], arn);
        let allocated = send("AddCache", add, 400);
        assert_eq!(allocated["error"]["errorCode"], "DiskAlreadyAllocated");
        assert_eq!(allocated["message"], "Disk a is already allocated.");
        let out = send("ListLocalDisks", list, 200);
        for i in 0..2 {
            assert_eq!(out["Disks"][i]["DiskAllocationType"], "CACHE_STORAGE");
        }
        assert_eq!(out["Disks"][0]["DiskStatus"], "present");
    }
}
