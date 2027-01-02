//! Exercise the modeled JSON requests with a controllable SQLite fixture clock.
use super::*;

fn requests<'a>(
    db: &'a Connection,
    model: &str,
) -> impl FnMut(i64, &str, Value, u16) -> Value + use<'a> {
    let service = crate::load(model).unwrap().with_service_checks();
    let prefix = service.model().metadata.target_prefix.clone().unwrap();
    let version = if model == "workspaces" { "1.1" } else { "1.0" };
    let index = Index::new(vec![service]).unwrap();
    let mut entropy = Random(0);
    move |ms, op, input, status| {
        let req = Request::post("/")
            .header("x-amz-target", format!("{prefix}.{op}"))
            .header("content-type", format!("application/x-amz-json-{version}"))
            .body(input.to_string().into_bytes())
            .unwrap();
        let dispatcher = Dispatcher {
            index: &index,
            regions: &["us-east-1".into()],
            default_principal: "user",
        };
        let response = dispatcher.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH + time::Duration::milliseconds(ms),
                entropy: &mut entropy,
                policy: &mut Caller(true),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            response.status(),
            status,
            "{op}: {}",
            String::from_utf8_lossy(response.body())
        );
        serde_json::from_slice(response.body()).unwrap()
    }
}

#[cfg(any(feature = "all-services", feature = "service-compute-optimizer"))]
#[test]
fn regional_flag_is_idempotent() {
    let db = store::testing::db();
    let mut call = requests(&db, "compute-optimizer");
    let get = "GetEnrollmentStatus";
    let set = "UpdateEnrollmentStatus";
    call(50, set, json!({"status":"Inactive"}), 200);
    assert_eq!(
        call(100, get, json!({}), 200),
        json!({"status":"Inactive","memberAccountsEnrolled":false})
    );
    let active =
        json!({"status":"Active","memberAccountsEnrolled":false,"lastUpdatedTimestamp":1.25});
    assert_eq!(
        call(
            1250,
            set,
            json!({"status":"Active","includeMemberAccounts":false}),
            200
        ),
        json!({"status":"Active"})
    );
    assert_eq!(call(1500, get, json!({}), 200), active);
    call(2000, set, json!({"status":"Active"}), 200);
    for input in [
        json!({"status":"Failed"}),
        json!({"status":"Inactive","includeMemberAccounts":true}),
        json!({"status":"Active","includeMemberAccounts":true}),
    ] {
        assert_eq!(
            call(2100, set, input, 400)["__type"],
            "InvalidParameterValueException"
        );
    }
    assert_eq!(call(2200, get, json!({}), 200), active);
    call(2500, set, json!({"status":"Inactive"}), 200);
    assert_eq!(
        call(3000, get, json!({}), 200),
        json!({"status":"Inactive","memberAccountsEnrolled":false,"lastUpdatedTimestamp":2.5})
    );
}

#[cfg(any(feature = "all-services", feature = "service-workspaces"))]
#[test]
fn image_and_bundle_metadata_from_empty_store() {
    let db = store::testing::db();
    let mut call = requests(&db, "workspaces");
    let image = json!({"Ec2ImageId":"ami-0123456789abcdef0","IngestionProcess":"BYOL_REGULAR","ImageName":"sample","ImageDescription":"Example"});
    let import = "ImportWorkspaceImage";
    let images = "DescribeWorkspaceImages";
    let create = "CreateWorkspaceBundle";
    let bundles = "DescribeWorkspaceBundles";
    let delete = "DeleteWorkspaceImage";
    let id = call(250, import, image.clone(), 200)["ImageId"].clone();
    assert!(id.as_str().unwrap().starts_with("wsi-"));
    assert_eq!(
        call(300, import, image, 400)["__type"],
        "ResourceAlreadyExistsException"
    );
    let input = json!({"ImageId":id,"BundleName":"sample","BundleDescription":"Example","ComputeType":{"Name":"STANDARD"},"UserStorage":{"Capacity":"50"}});
    assert_eq!(
        call(2249, images, json!({}), 200)["Images"][0]["State"],
        "PENDING"
    );
    let pending = call(2249, create, input.clone(), 400);
    assert_eq!(pending["__type"], "ResourceUnavailableException");
    assert_eq!(pending["ResourceId"], id);
    call(2249, delete, json!({"ImageId":id}), 400);
    let list = call(2250, images, json!({"ImageIds":[id]}), 200);
    let item = &list["Images"][0];
    assert_eq!(item["State"], "AVAILABLE");
    assert_eq!(item["Created"], 0.25);
    assert!(item.get("Ec2ImageId").is_none());
    assert!(item.get("IngestionProcess").is_none());
    let mut bad = input.clone();
    bad["UserStorage"]["Capacity"] = "0".into();
    call(2250, create, bad, 400);
    let saved = call(2250, create, input.clone(), 200)["WorkspaceBundle"].clone();
    assert_eq!(saved["CreationTime"], 2.25);
    assert_eq!(saved["Owner"], "000000000000");
    assert_eq!(saved["ImageId"], id);
    let key = json!({"BundleId":saved["BundleId"]});
    call(2300, create, input, 400);
    assert_eq!(
        call(2400, bundles, json!({"BundleIds":[saved["BundleId"]]}), 200)["Bundles"],
        json!([saved])
    );
    assert_eq!(
        call(2500, delete, json!({"ImageId":id}), 400)["__type"],
        "ResourceAssociatedException"
    );
    call(2600, "DeleteWorkspaceBundle", key, 200);
    assert_eq!(call(2700, bundles, json!({}), 200)["Bundles"], json!([]));
    call(2800, delete, json!({"ImageId":id}), 200);
    assert_eq!(call(2900, images, json!({}), 200)["Images"], json!([]));
    assert_eq!(
        call(2950, delete, json!({"ImageId":id}), 400)["ResourceId"],
        id
    );
}

#[cfg(any(feature = "all-services", feature = "service-workspaces"))]
#[test]
fn image_page_and_referenced_bundle_guard() {
    let db = store::testing::db();
    // Existing synthetic foreign keys only. No desktop API is invoked.
    db.execute_batch("INSERT INTO aws_wsp_images VALUES
        ('us-east-1','wsi-000000001','one','PENDING',0,'{}'),
        ('us-east-1','wsi-000000002','two','PENDING',0,'{}'),
        ('us-west-2','wsi-000000003','other','PENDING',0,'{}');
        INSERT INTO aws_wsp_bundles VALUES ('us-east-1','wsb-000000001','sample','wsi-000000001','{}');
        INSERT INTO aws_wsp_directories VALUES ('us-east-1','fixture','REGISTERING',0,'{}');
        INSERT INTO aws_wsp_workspaces VALUES
        ('us-east-1','fixture','fixture','wsb-000000001','fixture','PENDING',0,'{}');").unwrap();
    let mut call = requests(&db, "workspaces");
    let images = "DescribeWorkspaceImages";
    let page = call(3000, images, json!({"MaxResults":1}), 200);
    assert_eq!(page["NextToken"], "wsp1.wsi-000000001");
    let last = call(3000, images, json!({"NextToken":page["NextToken"]}), 200);
    assert_eq!(last["Images"].as_array().unwrap().len(), 1);
    assert_eq!(last["Images"][0]["Name"], "two");
    assert!(last.get("NextToken").is_none());
    call(
        3000,
        "DeleteWorkspaceBundle",
        json!({"BundleId":"wsb-000000001"}),
        501,
    );
    assert_eq!(
        call(3000, "DescribeWorkspaceBundles", json!({}), 200)["Bundles"][0]["Name"],
        "sample"
    );
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_wsp_workspaces", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        1
    );
}
