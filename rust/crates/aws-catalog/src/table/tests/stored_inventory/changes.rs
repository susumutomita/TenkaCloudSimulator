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
fn dictionary_entry_replacement_and_cleanup() {
    let db = store::testing::db();
    let mut dispatch = fixture("elementalinference", &db);
    let mut call = |method: &str, path: &str, body: Value, status| {
        dispatch(
            Request::builder()
                .method(method)
                .uri(path)
                .header("x-simulator-service", "elemental-inference")
                .header("content-type", "application/json")
                .body(if body.is_null() {
                    vec![]
                } else {
                    body.to_string().into_bytes()
                })
                .unwrap(),
            status,
        )
    };
    let entries = json!([{"content":"𠀀".repeat(21000),"sounds_like":["test"]}]).to_string();
    let created = call(
        "POST",
        "/v1/dictionary",
        json!({"name":"terms","language":"eng","entries":entries}),
        202,
    );
    let path = format!("/v1/dictionary/{}", created["id"].as_str().unwrap());
    let export = format!("{path}/entries/export");
    for text in [r#"[{"content":1,"content":"ok"}]"#, r#"[{},{"content":1}]"#] {
        let error = call("PATCH", &path, json!({"entries":text}), 400);
        assert!(
            error["message"]
                .as_str()
                .unwrap()
                .contains("expected a JSON array")
        );
    }
    for entries in [
        r#"[["wrong",[]]]"#,
        r#"[{"content":"ok","sounds_like":["д"]}]"#,
        "null",
    ] {
        call("PATCH", &path, json!({"entries":entries}), 400);
    }
    call("PATCH", &path, json!({"language":"ara"}), 400);
    assert_eq!(call("GET", &export, Value::Null, 200)["entries"], entries);
    let replacement = json!([{"content":"ok","sounds_like":["ب"]}]).to_string();
    call(
        "PATCH",
        &path,
        json!({"language":"ara","entries":replacement}),
        200,
    );
    assert_eq!(
        call("GET", &export, Value::Null, 200)["entries"],
        replacement
    );
    assert_eq!(
        call("DELETE", &path, Value::Null, 202)["status"],
        "DELETING"
    );
    call("GET", &export, Value::Null, 404);
    assert!(
        store::read::list_region(&db, "elementalinference", "us-east-1", "dictionaryEntries")
            .unwrap()
            .is_empty()
    );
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
        for (id, reason) in [
            ("missing", "DiskDoesNotExist"),
            ("a", "DiskAlreadyAllocated"),
        ] {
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
        assert_eq!(
            send("AddCache", add, 400)["error"]["errorCode"],
            "DiskAlreadyAllocated"
        );
        let out = send("ListLocalDisks", list, 200);
        for i in 0..2 {
            assert_eq!(out["Disks"][i]["DiskAllocationType"], "CACHE_STORAGE");
        }
        assert_eq!(out["Disks"][0]["DiskStatus"], "present");
    }
}
