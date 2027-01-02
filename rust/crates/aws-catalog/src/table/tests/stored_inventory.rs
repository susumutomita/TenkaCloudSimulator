use super::{storage::fixture, *};

fn seed(db: &Connection, model: &str, kind: &str, id: &str, seq: i64, document: Value) -> String {
    let (region, arn) = match model {
        "globalaccelerator" => (
            "aws-global",
            format!("arn:aws:globalaccelerator::000000000000:accelerator/{id}"),
        ),
        "storagegateway" => (
            "us-east-1",
            format!("arn:aws:storagegateway:us-east-1:000000000000:{kind}/{id}"),
        ),
        "fsx" => (
            "us-east-1",
            format!("arn:aws:fsx:us-east-1:000000000000:{kind}/{id}"),
        ),
        "interconnect" => (
            "us-east-1",
            format!("arn:aws:interconnect:us-east-1:000000000000:connection/{id}"),
        ),
        "appsync" => (
            "us-east-1",
            format!("arn:aws:appsync:us-east-1:000000000000:apis/{id}"),
        ),
        "eks" => (
            "us-east-1",
            format!("arn:aws:eks:us-east-1:000000000000:cluster/{id}"),
        ),
        _ => (
            "us-east-1",
            format!("arn:aws:elemental-inference:us-east-1:000000000000:{kind}/{id}"),
        ),
    };
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(
        &tx,
        &Row {
            service: model.into(),
            region: region.into(),
            kind: kind.into(),
            id: id.into(),
            name: id.into(),
            arn: arn.clone(),
            seq,
            document: crate::attach::document(&document).unwrap(),
            tags: BTreeMap::from([("team".into(), "blue".into())]),
            ..Row::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
    arn
}

fn get(service: &str, path: &str) -> Request<Vec<u8>> {
    Request::get(path)
        .header("x-simulator-service", service)
        .body(vec![])
        .unwrap()
}

#[test]
fn elemental_inventory_derives_display_status_without_changing_rows() {
    let db = store::testing::db();
    let model = "elementalinference";
    let mut dispatch = fixture(model, &db);
    let mut read = |path: &str| dispatch(get("elemental-inference", path), 200);
    let arn = seed(
        &db,
        model,
        "dictionary",
        "abc",
        1,
        json!({"name":"words","id":"abc","references":[{}],"status":"CREATING"}),
    );
    seed(
        &db,
        model,
        "function",
        "def",
        2,
        json!({"name":"example","status":"CREATING"}),
    );
    seed(
        &db,
        model,
        "feed",
        "ghi",
        3,
        json!({"name":"live","status":"CREATING"}),
    );
    seed(&db, model, "questionSet", "jkl", 4, json!({"name":"demo"}));
    assert_eq!(read("/v1/dictionary/abc")["status"], "REFERENCED");
    assert_eq!(
        read("/v1/dictionaries")["dictionaries"][0]["status"],
        "REFERENCED"
    );
    assert_eq!(read("/v1/functions")["functions"][0]["status"], "AVAILABLE");
    assert_eq!(read("/v1/feeds")["feeds"][0]["status"], "AVAILABLE");
    assert_eq!(read("/v1/question-sets")["questionSets"][0]["name"], "demo");
    let stored = store::read::find_arn(&db, model, &arn).unwrap();
    assert_eq!(crate::attach::text(&stored.document, "status"), "CREATING");
    let service = crate::load(model).unwrap().with_service_checks();
    for name in [
        "GetFeed",
        "ListScheduleActions",
        "GetFunction",
        "CreateDictionary",
    ] {
        assert!(!supported(&service, name));
    }
}

#[test]
fn appsync_inventory_and_tags() {
    let db = store::testing::db();
    let arn = seed(
        &db,
        "appsync",
        "graphqlApi",
        "abcdefghijklmnopqrstuvwxyz",
        1,
        json!({"name":"sample","apiType":"GRAPHQL"}),
    );
    seed(
        &db,
        "appsync",
        "api",
        "zyxwvutsrqponmlkjihgfedcba",
        2,
        json!({"name":"other"}),
    );
    let escaped = arn.replace(':', "%3A").replace('/', "%2F");
    let mut dispatch = fixture("appsync", &db);
    assert_eq!(
        dispatch(get("appsync", &format!("/v1/tags/{escaped}")), 200),
        json!({"tags":{"team":"blue"}})
    );
    for (path, member, name) in [
        (
            "/v1/apis/abcdefghijklmnopqrstuvwxyz",
            "graphqlApi",
            "sample",
        ),
        ("/v2/apis/zyxwvutsrqponmlkjihgfedcba", "api", "other"),
    ] {
        assert_eq!(dispatch(get("appsync", path), 200)[member]["name"], name);
    }
    assert_eq!(
        dispatch(get("appsync", "/v1/apis?apiType=GRAPHQL"), 200)["graphqlApis"][0]["name"],
        "sample"
    );
    assert_eq!(
        dispatch(get("appsync", "/v2/apis"), 200)["apis"][0]["name"],
        "other"
    );
    let path = format!("/v1/tags/{escaped}");
    for (key, status) in [("stage", 200), ("aws:reserved", 400), ("bad!", 400)] {
        dispatch(
            Request::post(&path)
                .header("x-simulator-service", "appsync")
                .header("content-type", "application/json")
                .body(json!({"tags":{(key):"dev"}}).to_string().into_bytes())
                .unwrap(),
            status,
        );
    }
    assert_eq!(
        dispatch(get("appsync", &path), 200)["tags"],
        json!({"team":"blue","stage":"dev"})
    );
    dispatch(
        Request::delete(format!("{path}?tagKeys=stage"))
            .header("x-simulator-service", "appsync")
            .body(vec![])
            .unwrap(),
        200,
    );
    assert_eq!(
        dispatch(get("appsync", &path), 200)["tags"],
        json!({"team":"blue"})
    );
    let service = crate::load("appsync").unwrap().with_service_checks();
    assert!(!supported(&service, "CreateApi"));
}

#[test]
fn accelerator_inventory_uses_global_rows() {
    let db = store::testing::db();
    let model = "globalaccelerator";
    let mut dispatch = fixture(model, &db);
    let mut send = |name: &str, body: Value| {
        dispatch(
            Request::post("/")
                .header(
                    "x-amz-target",
                    format!("GlobalAccelerator_V20180706.{name}"),
                )
                .header("x-simulator-region", "us-west-2")
                .header("content-type", "application/x-amz-json-1.1")
                .body(body.to_string().into_bytes())
                .unwrap(),
            200,
        )
    };
    for (seq, kind, prefix) in [
        (1, "accelerator", ""),
        (2, "customRoutingAccelerator", "CustomRouting"),
    ] {
        let arn = seed(&db, model, kind, kind, seq, json!({"Name":kind}));
        assert_eq!(
            send(&format!("List{prefix}Accelerators"), json!({}))["Accelerators"][0]["Name"],
            kind
        );
        assert_eq!(
            send(
                &format!("Describe{prefix}Accelerator"),
                json!({"AcceleratorArn":arn})
            )["Accelerator"]["Name"],
            kind
        );
        assert_eq!(
            send("ListTagsForResource", json!({"ResourceArn":arn}))["Tags"],
            json!([{"Key":"team","Value":"blue"}])
        );
        send(
            "TagResource",
            json!({"ResourceArn":arn,"Tags":[{"Key":"team","Value":"red"}]}),
        );
        assert_eq!(
            send("ListTagsForResource", json!({"ResourceArn":arn}))["Tags"][0]["Value"],
            "red"
        );
        send(
            "UntagResource",
            json!({"ResourceArn":arn,"TagKeys":["team"]}),
        );
        assert_eq!(
            send("ListTagsForResource", json!({"ResourceArn":arn}))["Tags"],
            json!([])
        );
    }
    assert!(!supported(&crate::load(model).unwrap(), "DescribeListener"));
}

#[test]
fn cluster_names_page_past_expired_records() {
    let db = store::testing::db();
    seed(&db, "eks", "cluster", "a", 1, json!({}));
    seed(
        &db,
        "eks",
        "cluster",
        "b",
        3,
        json!({"simulatorDeleteAt":"1969-12-31T23:59:55Z"}),
    );
    seed(
        &db,
        "eks",
        "cluster",
        "c",
        7,
        json!({"simulatorDeleteAt":"1969-12-31T23:59:56Z"}),
    );
    let mut send = fixture("eks", &db);
    let page = send(get("eks", "/clusters?include=all&maxResults=1"), 200);
    assert_eq!(page["clusters"], json!(["a"]));
    let token = page["nextToken"].as_str().unwrap();
    assert_eq!(
        send(get("eks", &format!("/clusters?nextToken={token}")), 200),
        json!({"clusters":["c"]})
    );
    for (kind, path, key) in [
        ("nodegroup", "node-groups", "nodegroups"),
        ("fargateProfile", "fargate-profiles", "fargateProfileNames"),
    ] {
        let tx = db.unchecked_transaction().unwrap();
        let row = Row {
            service: "eks".into(),
            region: "us-east-1".into(),
            kind: kind.into(),
            parent: "a".into(),
            id: "demo".into(),
            name: "demo".into(),
            arn: format!("arn:aws:eks:us-east-1:000000000000:{kind}/a/demo"),
            seq: if kind == "nodegroup" { 8 } else { 9 },
            ..Row::default()
        };
        write::insert_row(&tx, &row).unwrap();
        tx.commit().unwrap();
        assert_eq!(
            send(get("eks", &format!("/clusters/a/{path}")), 200)[key],
            json!(["demo"])
        );
        send(get("eks", &format!("/clusters/b/{path}")), 404);
    }
    send(get("eks", "/clusters?include=other"), 400);
    send(get("eks", "/clusters?nextToken=bad"), 400);
}

fn json_service<'a>(
    db: &'a Connection,
    model: &str,
    prefix: &'static str,
) -> impl FnMut(&str, Value, u16) -> Value + 'a {
    let mut send = fixture(model, db);
    move |name, body, status| {
        send(
            Request::post("/")
                .header("x-amz-target", format!("{prefix}.{name}"))
                .header("content-type", "application/x-amz-json-1.0")
                .body(body.to_string().into_bytes())
                .unwrap(),
            status,
        )
    }
}

#[test]
fn workspace_metadata_uses_stored_rows_and_scoped_cursors() {
    let db = store::testing::db();
    for (seq, created, deleted) in [
        (1, -4000, None),
        (3, -3000, None),
        (4, -1000, None),
        (5, -5000000, Some(-3603000)),
        (6, -5000000, Some(-3000)),
    ] {
        db.execute(
            "INSERT INTO aws_wsi_instances VALUES('us-east-1',?,?,?,?,?)",
            rusqlite::params![
                format!("wsinst-{seq:08}"),
                seq,
                created,
                deleted,
                r#"[{"Key":"team","Value":"blue"}]"#
            ],
        )
        .unwrap();
    }
    let mut send = json_service(&db, "workspaces-instances", "EUCMIFrontendAPIService");
    let first = send("ListRegions", json!({"MaxResults":2}), 200);
    assert_eq!(first["Regions"][0]["RegionName"], "us-east-1");
    let rest = send("ListRegions", json!({"NextToken":first["NextToken"]}), 200);
    assert_eq!(rest["Regions"].as_array().unwrap().len(), 18);
    send(
        "ListWorkspaceInstances",
        json!({"NextToken":first["NextToken"]}),
        400,
    );
    let first = send(
        "ListWorkspaceInstances",
        json!({"MaxResults":1,"ProvisionStates":["ALLOCATED"]}),
        200,
    );
    let next = &first["NextToken"];
    send("ListWorkspaceInstances", json!({"NextToken":next}), 400);
    let rest = send(
        "ListWorkspaceInstances",
        json!({"NextToken":next,"ProvisionStates":["ALLOCATED"]}),
        200,
    );
    assert_eq!(
        rest,
        json!({"WorkspaceInstances":[{"WorkspaceInstanceId":"wsinst-00000003","ProvisionState":"ALLOCATED"}]})
    );
    let id = json!({"WorkspaceInstanceId":"wsinst-00000004"});
    assert_eq!(
        send("GetWorkspaceInstance", id.clone(), 200)["ProvisionState"],
        "ALLOCATING"
    );
    assert_eq!(
        send("ListTagsForResource", id, 200)["Tags"][0]["Value"],
        "blue"
    );
    let missing = send(
        "GetWorkspaceInstance",
        json!({"WorkspaceInstanceId":"wsinst-00000005"}),
        404,
    );
    assert_eq!(missing["ResourceId"], "wsinst-00000005");
    assert_eq!(missing["ResourceType"], "WorkspaceInstance");
    assert_eq!(
        send(
            "GetWorkspaceInstance",
            json!({"WorkspaceInstanceId":"wsinst-00000006"}),
            200
        )["ProvisionState"],
        "DEALLOCATED"
    );
}

#[test]
fn optimizer_reads_regional_enrollment_timestamp() {
    let db = store::testing::db();
    let mut send = json_service(&db, "compute-optimizer", "ComputeOptimizerService");
    assert_eq!(
        send("GetEnrollmentStatus", json!({}), 200),
        json!({"status":"Inactive","memberAccountsEnrolled":false})
    );
    db.execute(
        "INSERT INTO aws_co_enrollment VALUES('us-east-1','Active',1793970000250)",
        [],
    )
    .unwrap();
    assert_eq!(
        send("GetEnrollmentStatus", json!({}), 200),
        json!({"status":"Active","memberAccountsEnrolled":false,"lastUpdatedTimestamp":1793970000.25})
    );
}

#[test]
fn connection_summaries_apply_stored_filters() {
    let db = store::testing::db();
    let mut arns = Vec::new();
    for seq in [1, 2] {
        let id = format!("link{seq}");
        arns.push(seed(
            &db,
            "interconnect",
            "connection",
            &id,
            seq,
            json!({
                "id": id, "state": "requested", "description": "test",
                "ownerAccount": "000000000000",
                "environmentId": format!("cloud-{seq}"),
                "provider": {"cloudServiceProvider": "Example Cloud"}
            }),
        ));
    }
    let mut send = json_service(&db, "interconnect", "Interconnect");
    let result = send(
        "ListConnections",
        json!({"environmentId":"cloud-1","provider":{"cloudServiceProvider":"Example Cloud"}}),
        200,
    );
    assert_eq!(result["connections"].as_array().unwrap().len(), 1);
    assert_eq!(result["connections"][0]["description"], "test");
    assert_eq!(result["connections"][0]["id"], "link1");
    assert!(result["connections"][0].get("ownerAccount").is_none());
    assert!(result["connections"][0].get("activationKey").is_none());

    let service = crate::load("interconnect").unwrap();
    assert!(!supported(&service, "GetConnection"));
    let stored = store::read::find_arn(&db, "interconnect", &arns[0]).unwrap();
    let document = crate::raw::Raw::Object(stored.document);
    let Some(crate::raw::Raw::Object(detail)) =
        crate::value::project(service.model(), "Connection", &document, 0)
    else {
        panic!("expected a connection detail");
    };
    assert_eq!(crate::attach::text(&detail, "ownerAccount"), "000000000000");
}

#[test]
fn xray_group_tags_exclude_default_sampling_rule() {
    let db = store::testing::db();
    let arn = "arn:aws:xray:us-east-1:000000000000:group/demo/00000000000000000000000000000000";
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(
        &tx,
        &Row {
            service: "xray".into(),
            region: "us-east-1".into(),
            kind: "group".into(),
            name: "demo".into(),
            id: "demo".into(),
            seq: 1,
            arn: arn.into(),
            tags: BTreeMap::from([("team".into(), "blue".into())]),
            ..Row::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
    let mut dispatch = fixture("xray", &db);
    let mut send = |arn: &str, status| {
        dispatch(
            Request::post("/ListTagsForResource")
                .header("x-simulator-service", "xray")
                .header("content-type", "application/json")
                .body(json!({"ResourceARN":arn}).to_string().into_bytes())
                .unwrap(),
            status,
        )
    };
    assert_eq!(
        send(arn, 200)["Tags"],
        json!([{"Key":"team","Value":"blue"}])
    );
    send(
        "arn:aws:xray:us-east-1:000000000000:sampling-rule/Default",
        400,
    );
}

#[test]
fn recovery_reads_panel_scoped_pages_and_stored_control_state() {
    let db = store::testing::db();
    let model = "route53-recovery-cluster";
    let mut send = json_service(&db, model, "ToggleCustomerAPI");
    let panel = "arn:aws:route53-recovery-control::000000000000:controlpanel/Panel1";
    db.execute(
        "INSERT INTO aws_arc_control_panels VALUES(?,'Panel1','demo','Panel',0,'{}',1)",
        [panel],
    )
    .unwrap();
    for i in [1, 3] {
        let name = format!("control{i}");
        let arn = format!("{panel}/routingcontrol/{name}");
        db.execute(
            "INSERT INTO aws_arc_routing_controls VALUES(?1,?2,?3,?2,'On',?4)",
            rusqlite::params![arn, name, panel, i],
        )
        .unwrap();
    }
    let page = send(
        "ListRoutingControls",
        json!({"ControlPanelArn":panel,"MaxResults":1}),
        200,
    );
    assert_eq!(page["RoutingControls"][0]["RoutingControlName"], "control1");
    let token = &page["NextToken"];
    send("ListRoutingControls", json!({"NextToken":token}), 400);
    let last = send(
        "ListRoutingControls",
        json!({"ControlPanelArn":panel,"NextToken":token}),
        200,
    );
    let item = &last["RoutingControls"][0];
    assert_eq!(item["RoutingControlName"], "control3");
    assert_eq!(
        send(
            "GetRoutingControlState",
            json!({"RoutingControlArn":item["RoutingControlArn"]}),
            200
        )["RoutingControlState"],
        "On"
    );
    send(
        "GetRoutingControlState",
        json!({"RoutingControlArn":panel}),
        400,
    );
    let missing = format!("{panel}/routingcontrol/absent");
    let error = send(
        "GetRoutingControlState",
        json!({"RoutingControlArn":missing}),
        400,
    );
    assert_eq!(error["resourceId"], missing);
    assert_eq!(error["resourceType"], "RoutingControl");
    assert!(!supported(
        &crate::load(model).unwrap().with_service_checks(),
        "UpdateRoutingControlState"
    ));
}

#[test]
fn shift_inventory_uses_request_clock_filters_and_bound_pages() {
    let db = store::testing::db();
    db.execute(
        "INSERT INTO aws_elb_load_balancers VALUES('example1','us-east-1','demo','{}')",
        [],
    )
    .unwrap();
    for (seq, expires, canceled) in [(1, 0, 0), (2, 1500, 0), (4, 0, 1), (7, 2500, 0)] {
        db.execute(
            "INSERT INTO aws_arc_zonal_shifts
             VALUES(?1,?2,'us-east-1','example1','us-east-1a','demo',-500,?3,?4)",
            rusqlite::params![seq, format!("shift{seq}"), expires, canceled],
        )
        .unwrap();
    }
    let mut dispatch = fixture("arc-zonal-shift", &db);
    let mut list = |query: &str, status| {
        dispatch(
            get("arc-zonal-shift", &format!("/zonalshifts?{query}")),
            status,
        )
    };
    let first = list("status=ACTIVE&maxResults=1", 200);
    assert_eq!(first["items"][0]["expiryTime"], 1.5);
    let token = first["nextToken"].as_str().unwrap();
    let last = list(&format!("status=ACTIVE&nextToken={token}"), 200);
    assert_eq!(last["items"][0]["zonalShiftId"], "shift7");
    assert_eq!(
        list(&format!("nextToken={token}"), 400)["reason"],
        "InvalidToken"
    );
    assert_eq!(
        list("status=EXPIRED", 200)["items"][0]["zonalShiftId"],
        "shift1"
    );
    assert_eq!(
        list("status=CANCELED&resourceIdentifier=example1", 200)["items"][0]["zonalShiftId"],
        "shift4"
    );
}

#[test]
fn fsx_lists_use_stored_filters_and_project_cache_fields() {
    let db = store::testing::db();
    let mut send = json_service(&db, "fsx", "AWSSimbaAPIService_v20180301");
    let arn = seed(
        &db,
        "fsx",
        "backup",
        "backup-0123456789abcdef0",
        1,
        json!({"BackupId":"backup-0123456789abcdef0","FileSystem":{"FileSystemType":"OPENZFS"},"Type":"USER_INITIATED"}),
    );
    seed(
        &db,
        "fsx",
        "snapshot",
        "fsap-0123456789abcdef0",
        2,
        json!({"Name":"demo","SimulatorFileSystemId":"fs-0123456789abcdef0"}),
    );
    seed(
        &db,
        "fsx",
        "fileCache",
        "fc-0123456789abcdef0",
        3,
        json!({"FileCacheId":"fc-0123456789abcdef0","LustreConfiguration":{},"ResourceARN":"arn:aws:fsx:us-east-1:000000000000:file-cache/fc-0123456789abcdef0"}),
    );
    assert_eq!(
        send("DescribeDataRepositoryAssociations", json!({}), 200)["Associations"],
        json!([])
    );
    let filter = |key: &str, v: &str| json!({"Filters":[{"Name":key,"Values":[v]}]});
    assert_eq!(
        send(
            "DescribeBackups",
            filter("file-system-type", "OPENZFS"),
            200
        )["Backups"][0]["Type"],
        "USER_INITIATED"
    );
    assert_eq!(
        send(
            "DescribeBackups",
            filter("file-system-type", "WINDOWS"),
            200
        )["Backups"],
        json!([])
    );
    let mut explicit = filter("file-system-type", "WINDOWS");
    explicit["BackupIds"] = json!(["backup-0123456789abcdef0"]);
    assert_eq!(
        send("DescribeBackups", explicit, 200)["Backups"][0]["Type"],
        "USER_INITIATED"
    );
    assert_eq!(
        send(
            "DescribeSnapshots",
            filter("file-system-id", "fs-0123456789abcdef0"),
            200
        )["Snapshots"][0]["Name"],
        "demo"
    );
    send("DescribeSnapshots", filter("other", "bad"), 400);
    send(
        "DescribeDataRepositoryAssociations",
        filter("data-repository-type", "bad"),
        400,
    );
    assert_eq!(
        send("DescribeFileCaches", json!({}), 200)["FileCaches"][0]["DNSName"],
        "fc-0123456789abcdef0.fsx.us-east-1.amazonaws.com"
    );
    send(
        "TagResource",
        json!({"ResourceARN":arn,"Tags":[{"Key":"team","Value":"red"}]}),
        200,
    );
    assert_eq!(
        send("ListTagsForResource", json!({"ResourceARN":arn}), 200)["Tags"][0]["Value"],
        "red"
    );
    send(
        "UntagResource",
        json!({"ResourceARN":arn,"TagKeys":["team"]}),
        200,
    );
    assert_eq!(
        send("ListTagsForResource", json!({"ResourceARN":arn}), 200)["Tags"],
        json!([])
    );
    assert!(!supported(
        &crate::load("fsx").unwrap().with_service_checks(),
        "CreateVolume"
    ));
}

#[test]
fn question_set_drafts_and_immutable_versions() {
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
    let draft = json!({"name":"demo","yesNo":[{"name":"goal","question":"Is there a goal?"}]});
    call("POST", "/v1/question-set", json!({"name":"empty"}), 400);
    let duplicate = json!({"name":"demo","chooseOne":[{"name":"letter","question":"Which letter?","options":[{"name":"first","text":"İ"},{"name":"second","text":"i"}]}]});
    call("POST", "/v1/question-set", duplicate, 400);
    let created = call("POST", "/v1/question-set", draft, 200);
    let path = format!("/v1/question-set/{}", created["id"].as_str().unwrap());
    let versions = format!("{path}/versions");
    let get = call("GET", &path, Value::Null, 200);
    assert_eq!(get["version"], "DRAFT");
    assert_eq!(get["sha256"].as_str().unwrap().len(), 64);
    for _ in 0..2 {
        assert_eq!(call("POST", &versions, json!({}), 200)["version"], "1");
    }
    call("PATCH", &path, json!({"name":"revised"}), 200);
    let second = call("GET", &path, Value::Null, 200);
    assert_ne!(get["sha256"], second["sha256"]);
    assert_eq!(
        call(
            "GET",
            &format!("{path}?questionSetVersion=1"),
            Value::Null,
            200
        )["name"],
        "demo"
    );
    assert_eq!(call("POST", &versions, json!({}), 200)["version"], "2");
    let page = call("GET", &format!("{versions}?maxResults=1"), Value::Null, 200);
    assert_eq!(page["versions"][0]["version"], "DRAFT");
    assert!(page["versions"][0]["lastModifiedAt"].is_number());
    assert!(page["versions"][0].get("yesNo").is_none());
    let token = page["nextToken"].as_str().unwrap();
    let rest = call(
        "GET",
        &format!("{versions}?nextToken={token}"),
        Value::Null,
        200,
    );
    assert_eq!(rest["versions"][0]["version"], "2");
    assert!(rest["versions"][0]["lastModifiedAt"].is_number());
    assert_eq!(rest["versions"][1]["version"], "1");
    call("DELETE", &format!("{versions}/1"), Value::Null, 200);
    call(
        "GET",
        &format!("{path}?questionSetVersion=1"),
        Value::Null,
        404,
    );
    call("DELETE", &path, Value::Null, 200);
    call("GET", &path, Value::Null, 404);
}

#[test]
fn stored_job_pages_are_scoped_to_type_and_filter() {
    let db = store::testing::db();
    let mut send = json_service(&db, "comprehendmedical", "ComprehendMedical_20181030");
    for (i, kind) in [
        "EntitiesDetectionV2",
        "PHIDetection",
        "ICD10CMInference",
        "RxNormInference",
        "SNOMEDCTInference",
    ]
    .into_iter()
    .enumerate()
    {
        let list = format!("List{kind}Jobs");
        let describe = format!("Describe{kind}Job");
        for n in 1..=2 {
            let id = format!("{n:032}");
            db.execute("INSERT INTO aws_comprehendmedical_jobs(region,job_type,job_id,seq,name,status,message,submit_ms,input_bucket,output_bucket,role,language,fingerprint) VALUES('us-east-1',?,?,?,?,'FAILED','synthetic',?,'example-input','example-output','example','en','demo')",rusqlite::params![kind,id,2*i as i64+n,kind,n*1000]).unwrap();
            let detail = send(&describe, json!({"JobId":id}), 200);
            assert_eq!(
                detail["ComprehendMedicalAsyncJobProperties"]["JobName"],
                kind
            );
        }
        let first = send(
            &list,
            json!({"Filter":{"SubmitTimeAfter":0},"MaxResults":1}),
            200,
        );
        let key = "ComprehendMedicalAsyncJobPropertiesList";
        assert_eq!(first[key][0]["SubmitTime"], 2.0);
        let token = first["NextToken"].as_str().unwrap();
        assert_eq!(
            send(
                &list,
                json!({"Filter":{"SubmitTimeAfter":0},"NextToken":token}),
                200
            )[key][0]["SubmitTime"],
            1.0
        );
        send(&list, json!({"NextToken":token}), 400);
        send(
            &list,
            json!({"Filter":{"JobStatus":"FAILED","JobName":kind}}),
            400,
        );
        send(&describe, json!({"JobId":"missing"}), 400);
    }
}

#[test]
fn local_notification_settings_round_trip() {
    let db = store::testing::db();
    let mut dispatch = fixture("notifications", &db);
    let mut send = |method: &str, path: &str, body: Value, status| {
        dispatch(
            Request::builder()
                .method(method)
                .uri(path)
                .header("x-simulator-service", "notifications")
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
    let root = "/notification-configurations";
    send(
        "POST",
        root,
        json!({"name":"demo","description":"local"}),
        400,
    );
    let created = send(
        "POST",
        root,
        json!({"name":"demo","description":"local","aggregationDuration":"NONE"}),
        201,
    );
    let arn = created["arn"].as_str().unwrap();
    let escaped = arn.replace(':', "%3A").replace('/', "%2F");
    let path = format!("{root}/{escaped}");
    assert_eq!(send("GET", &path, Value::Null, 200)["status"], "INACTIVE");
    send("PUT", &path, json!({"name":"changed"}), 200);
    assert_eq!(
        send(
            "GET",
            "/notification-configurations?status=INACTIVE",
            Value::Null,
            200
        )["notificationConfigurations"][0]["name"],
        "changed"
    );
    assert_eq!(
        send(
            "GET",
            &format!("/channels?notificationConfigurationArn={escaped}"),
            Value::Null,
            200
        )["channels"],
        json!([])
    );
    let tags = format!("/tags/{escaped}");
    send("POST", &tags, json!({"tags":{"team":"blue"}}), 200);
    assert_eq!(send("GET", &tags, Value::Null, 200)["tags"]["team"], "blue");
    send("DELETE", &format!("{tags}?tagKeys=team"), Value::Null, 200);
    assert_eq!(send("GET", &tags, Value::Null, 200)["tags"], json!({}));
    let event = "arn:aws:notifications:us-east-1:000000000000:configuration/aaaaaaaaaaaaaaaaaaaaaaaaaaa/event/bbbbbbbbbbbbbbbbbbbbbbbbbbb";
    let content = json!({"sourceEventMetadata":{"source":"aws.codecommit","eventOriginRegion":"us-east-1","eventType":"CodeCommit Repository State Change"},"textParts":{"headline":{"textByLocale":{"en_US":"sample"}}},"notificationType":"INFORMATIONAL","eventStatus":"HEALTHY","schemaVersion":"v1.0","aggregationEventType":"NONE"});
    db.execute("INSERT INTO aws_notifications_events(arn,region,config,source,created_ms,content,seq) VALUES(?,'us-east-1',?,'aws.codecommit',-1000,?,1)",rusqlite::params![event,arn,content.to_string()]).unwrap();
    let path_event = format!(
        "/notification-events/{}",
        event.replace(':', "%3A").replace('/', "%2F")
    );
    assert_eq!(send("GET", &path_event, Value::Null, 200)["arn"], event);
    assert_eq!(
        send("GET", "/notification-events", Value::Null, 200)["notificationEvents"][0]["notificationEvent"]
            ["messageComponents"]["headline"],
        "sample"
    );
    send("DELETE", &path, Value::Null, 200);
    assert_eq!(send("GET", &path, Value::Null, 404)["resourceId"], arn);
}

#[test]
fn datasync_location_summaries_and_ordered_tags() {
    let db = store::testing::db();
    let mut send = json_service(&db, "datasync", "FmrsService");
    let arn = "arn:aws:datasync:us-east-1:000000000000:location/loc-0123456789abcdef0";
    db.execute("INSERT INTO aws_datasync_locations(arn,region,bucket,subdirectory,storage_class,role_arn,created_ms,tags) VALUES(?,'us-east-1','example','/source','STANDARD','example',1000,'[]')",[arn]).unwrap();
    assert_eq!(
        send(
            "ListLocations",
            json!({"Filters":[{"Name":"LocationUri","Operator":"Contains","Values":["source"]}]}),
            200
        )["Locations"][0]["LocationUri"],
        "s3://example/source/"
    );
    send(
        "TagResource",
        json!({"ResourceArn":arn,"Tags":[{"Key":"z","Value":"one"},{"Key":"a","Value":"two"}]}),
        200,
    );
    send(
        "TagResource",
        json!({"ResourceArn":arn,"Tags":[{"Key":"z","Value":"three"}]}),
        200,
    );
    let page = send(
        "ListTagsForResource",
        json!({"ResourceArn":arn,"MaxResults":1}),
        200,
    );
    assert_eq!(page["Tags"][0]["Value"], "three");
    assert_eq!(
        send(
            "ListTagsForResource",
            json!({"ResourceArn":arn,"NextToken":page["NextToken"]}),
            200
        )["Tags"][0]["Key"],
        "a"
    );
    send(
        "UntagResource",
        json!({"ResourceArn":arn,"Keys":["z"]}),
        200,
    );
    assert_eq!(
        send("ListTagsForResource", json!({"ResourceArn":arn}), 200)["Tags"],
        json!([{"Key":"a","Value":"two"}])
    );
    let s = crate::load("datasync").unwrap().with_service_checks();
    assert!(!supported(&s, "ListTasks"));
}
mod changes;
