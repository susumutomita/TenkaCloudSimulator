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
        send("ListTagsForResource", target, 200)["Tags"],
        json!([{"Key":"stage","Value":"dev"},{"Key":"team","Value":"blue"}])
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
