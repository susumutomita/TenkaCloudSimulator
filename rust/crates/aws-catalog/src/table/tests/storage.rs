use super::*;

pub(super) fn fixture<'a>(
    model: &str,
    db: &'a Connection,
) -> impl FnMut(Request<Vec<u8>>, u16) -> Value + 'a {
    let service = crate::load(model).unwrap().with_service_checks();
    let index = Index::new(vec![service]).unwrap();
    let mut random = Random(0);
    move |req, status| {
        let dispatcher = Dispatcher {
            index: &index,
            regions: &["us-east-1".into(), "us-west-2".into()],
            default_principal: "user",
        };
        let reply = dispatcher.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut random,
                policy: &mut Caller(true),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            reply.status(),
            status,
            "{}",
            String::from_utf8_lossy(reply.body())
        );
        serde_json::from_slice(reply.body()).unwrap()
    }
}

#[test]
fn pool_retention_and_named_inventory() {
    let db = store::testing::db();
    let mut dispatch = fixture("storagegateway", &db);
    let mut send = |name: &str, input: Value, status| {
        dispatch(
            Request::post("/")
                .header("x-amz-target", format!("StorageGateway_20130630.{name}"))
                .header("content-type", "application/x-amz-json-1.1")
                .body(input.to_string().into_bytes())
                .unwrap(),
            status,
        )
    };
    let mut pool = json!({"PoolName":"archive","StorageClass":"GLACIER","RetentionLockType":"GOVERNANCE","Tags":[{"Key":"team","Value":"blue"}]});
    send("CreateTapePool", pool.clone(), 400);
    pool["RetentionLockTimeInDays"] = json!(10);
    let arn = send("CreateTapePool", pool.clone(), 200)["PoolARN"].clone();
    let listed = send("ListTapePools", json!({"PoolARNs":[arn]}), 200);
    assert_eq!(listed["PoolInfos"][0]["PoolName"], "archive");
    assert_eq!(listed["PoolInfos"][0]["RetentionLockTimeInDays"], 10);
    assert_eq!(
        send("ListTagsForResource", json!({"ResourceARN":arn}), 200),
        json!({"Tags":pool["Tags"]})
    );
    let target = json!({"ResourceARN":arn});
    for tags in [
        json!([{"Key":"AwS:stage","Value":"dev"}]),
        json!([{"Key":"stage","Value":"bad\nvalue"}]),
        json!([{"Key":"stage","Value":"dev"},{"Key":"stage","Value":"test"}]),
    ] {
        let error = send(
            "AddTagsToResource",
            json!({"ResourceARN":arn,"Tags":tags}),
            400,
        );
        assert_eq!(error["error"]["errorCode"], "InvalidParameters");
    }
    assert_eq!(
        send("ListTagsForResource", target.clone(), 200)["Tags"],
        pool["Tags"]
    );
    send(
        "AddTagsToResource",
        json!({"ResourceARN":arn,"Tags":[{"Key":"stage","Value":"dev"}]}),
        200,
    );
    assert_eq!(
        send("ListTagsForResource", target.clone(), 200)["Tags"],
        json!([{"Key":"stage","Value":"dev"},{"Key":"team","Value":"blue"}])
    );
    send(
        "RemoveTagsFromResource",
        json!({"ResourceARN":arn,"TagKeys":["stage"]}),
        200,
    );
    assert_eq!(
        send("ListTagsForResource", target, 200)["Tags"],
        pool["Tags"]
    );
    pool["RetentionLockType"] = json!("NONE");
    send("CreateTapePool", pool, 400);
    assert_eq!(
        send("ListTapePools", json!({}), 200)["PoolInfos"]
            .as_array()
            .unwrap()
            .len(),
        1
    );
    send(
        "ListTapePools",
        json!({"PoolARNs":["arn:aws:storagegateway:us-east-1:000000000000:tapepool/pool-00000000"]}),
        400,
    );
}

#[test]
fn efs_preferences_reject_short_ids_and_keep_long_ids() {
    let db = store::testing::db();
    let mut dispatch = fixture("efs", &db);
    let mut send = |method: &str, body: &str, status| {
        dispatch(
            Request::builder()
                .method(method)
                .uri("/2015-02-01/account-preferences")
                .header("x-simulator-service", "elasticfilesystem")
                .header("content-type", "application/json")
                .body(body.as_bytes().to_vec())
                .unwrap(),
            status,
        )
    };
    let expected = json!({"ResourceIdPreference":{"ResourceIdType":"LONG_ID","Resources":["FILE_SYSTEM","MOUNT_TARGET"]}});
    assert_eq!(
        send("PUT", r#"{"ResourceIdType":"LONG_ID"}"#, 200),
        expected
    );
    let saved =
        || store::read::find(&db, "efs", "us-east-1", "accountPreferences", "", "default").unwrap();
    let before = saved();
    assert_eq!(
        crate::attach::text(&before.document, "ResourceIdType"),
        "LONG_ID"
    );
    send("PUT", r#"{"ResourceIdType":"SHORT_ID"}"#, 400);
    assert_eq!(saved().generation, before.generation);
    assert_eq!(send("GET", "", 200), expected);
}

#[test]
fn gateway_inventory_projects_stored_rows() {
    let db = store::testing::db();
    let mut dispatch = fixture("storagegateway", &db);
    let mut send = |name: &str, body: Value, status| {
        dispatch(
            Request::post("/")
                .header("x-amz-target", format!("StorageGateway_20130630.{name}"))
                .header("content-type", "application/x-amz-json-1.1")
                .body(body.to_string().into_bytes())
                .unwrap(),
            status,
        )
    };
    let arn = "arn:aws:storagegateway:us-east-1:000000000000:gateway/sgw-01234567";
    let cached = "arn:aws:storagegateway:us-east-1:000000000000:gateway/sgw-FFFFFFF2";
    let files = "arn:aws:storagegateway:us-east-1:000000000000:gateway/sgw-FFFFFFF3";
    let tx = db.unchecked_transaction().unwrap();
    for (seq, kind, id, parent, doc) in [
        (
            1,
            "gateway",
            arn,
            "",
            json!({"GatewayARN":arn,"GatewayName":"example","GatewayType":"VTL","GatewayState":"RUNNING"}),
        ),
        (2, "tape", "tape-1", arn, json!({"TapeBarcode":"TEST0001"})),
        (3, "tape", "tape-2", arn, json!({"TapeBarcode":"TEST0002"})),
        (
            4,
            "gateway",
            cached,
            "",
            json!({"GatewayARN":cached,"GatewayName":"cache","GatewayType":"CACHED","GatewayState":"RUNNING"}),
        ),
        (
            5,
            "fileShare",
            "share-1",
            files,
            json!({"FileShareARN":"share-1"}),
        ),
        (
            6,
            "fileShare",
            "share-2",
            files,
            json!({"FileShareARN":"share-2"}),
        ),
    ] {
        write::insert_row(
            &tx,
            &Row {
                service: "storagegateway".into(),
                kind: kind.into(),
                region: "us-east-1".into(),
                arn: id.into(),
                id: id.into(),
                name: id.into(),
                parent: parent.into(),
                seq,
                document: crate::attach::document(&doc).unwrap(),
                ..Row::default()
            },
        )
        .unwrap();
    }
    tx.commit().unwrap();
    assert_eq!(
        send("ListGateways", json!({}), 200)["Gateways"][0]["GatewayName"],
        "example"
    );
    let gw = json!({"GatewayARN":arn});
    assert_eq!(
        send("DescribeGatewayInformation", gw.clone(), 200)["GatewayType"],
        "VTL"
    );
    assert_eq!(send("ListLocalDisks", gw.clone(), 200)["Disks"], json!([]));
    assert_eq!(
        send("DescribeTapes", gw.clone(), 200)["Tapes"]
            .as_array()
            .unwrap()
            .len(),
        2
    );
    let first = send("ListTapes", json!({"Limit":1}), 200);
    let marker = &first["Marker"];
    assert_eq!(
        send("ListTapes", json!({"Marker":marker}), 200)["TapeInfos"][0]["TapeBarcode"],
        "TEST0002"
    );
    send("ListGateways", json!({"Marker":marker}), 400);
    assert_eq!(
        send("ListVolumes", json!({}), 200)["VolumeInfos"],
        json!([])
    );
    assert_eq!(
        send("ListFileShares", json!({}), 200)["FileShareInfoList"]
            .as_array()
            .unwrap()
            .len(),
        2
    );
    send("ListFileShares", gw, 400);
    let volumes = send("ListVolumes", json!({"GatewayARN":cached}), 200);
    assert_eq!(volumes, json!({"GatewayARN":cached,"VolumeInfos":[]}));
    let first = send("ListFileShares", json!({"Limit":1}), 200);
    assert!(first.get("Marker").is_none());
    let rest = send("ListFileShares", json!({"Marker":first["NextMarker"]}), 200);
    assert_eq!(rest["Marker"], first["NextMarker"]);
    assert_eq!(rest["FileShareInfoList"][0]["FileShareARN"], "share-2");
}

#[test]
fn efs_tag_replacement_and_pagination() {
    let db = store::testing::db();
    let mut dispatch = fixture("efs", &db);
    let mut send = |method: &str, path: &str, body: &str, status| {
        dispatch(
            Request::builder()
                .method(method)
                .uri(path)
                .header("x-simulator-service", "elasticfilesystem")
                .header("content-type", "application/json")
                .body(body.as_bytes().to_vec())
                .unwrap(),
            status,
        )
    };
    let id = "fs-0123456789abcdef0";
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(
        &tx,
        &Row {
            service: "efs".into(),
            region: "us-east-1".into(),
            kind: "fileSystem".into(),
            id: id.into(),
            name: id.into(),
            arn: format!("arn:aws:elasticfilesystem:us-east-1:000000000000:file-system/{id}"),
            seq: 1,
            ..Row::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
    let path = format!("/2015-02-01/resource-tags/{id}");
    send(
        "POST",
        &path,
        r#"{"Tags":[{"Key":"z","Value":"last"},{"Key":"a","Value":"first"}]}"#,
        200,
    );
    send(
        "POST",
        &path,
        r#"{"Tags":[{"Key":"Aws:key","Value":"invalid"}]}"#,
        400,
    );
    let first = send("GET", &format!("{path}?MaxResults=1"), "", 200);
    assert_eq!(first["Tags"][0]["Key"], "a");
    let token = first["NextToken"].as_str().unwrap();
    assert_eq!(
        send("GET", &format!("{path}?NextToken={token}"), "", 200)["Tags"][0]["Key"],
        "z"
    );
    send("DELETE", &format!("{path}?tagKeys=z"), "", 200);
    assert_eq!(
        send("GET", &path, "", 200)["Tags"],
        json!([{"Key":"a","Value":"first"}])
    );
}
