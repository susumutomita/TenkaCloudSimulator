use super::{storage::fixture, *};

fn seed(db: &Connection, model: &str, kind: &str, id: &str, seq: i64, document: Value) -> String {
    let (region, arn) = match model {
        "gameliftstreams" if kind == "streamGroup" => (
            "us-east-1",
            format!("arn:aws:gameliftstreams:us-east-1:000000000000:streamgroup/{id}"),
        ),
        "gameliftstreams" | "mediatailor" => (
            "us-east-1",
            format!("arn:aws:{model}:us-east-1:000000000000:{kind}/{id}"),
        ),
        "codeguru-reviewer" => (
            "us-east-1",
            format!("arn:aws:codeguru-reviewer:us-east-1:000000000000:association:{id}"),
        ),
        "datazone" => (
            "us-east-1",
            format!("arn:aws:datazone:us-east-1:000000000000:domain/{id}"),
        ),
        "imagebuilder" => {
            let label = match kind {
                "imageRecipe" => "image-recipe",
                "imagePipeline" => "image-pipeline",
                "infrastructureConfiguration" => "infrastructure-configuration",
                _ => unreachable!(),
            };
            (
                "us-east-1",
                format!("arn:aws:imagebuilder:us-east-1:000000000000:{label}/{id}"),
            )
        }
        "medialive" => (
            "us-east-1",
            format!("arn:aws:medialive:us-east-1:000000000000:channel:{id}"),
        ),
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
        "resiliencehub" => (
            "us-east-1",
            format!("arn:aws:resiliencehub:us-east-1:000000000000:app-assessment/{id}"),
        ),
        "grafana" => (
            "us-east-1",
            format!("arn:aws:grafana:us-east-1:000000000000:/workspaces/{id}"),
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
    assert!(supported(&service, "CreateDictionary"));
    for name in ["GetFeed", "ListScheduleActions", "GetFunction"] {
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

fn rest<'a>(
    db: &'a Connection,
    model: &str,
    signing: &'static str,
) -> impl FnMut(&str, &str, Value, u16) -> Value + 'a {
    let mut dispatch = fixture(model, db);
    move |method: &str, path: &str, body: Value, status| {
        dispatch(
            Request::builder()
                .method(method)
                .uri(path)
                .header("x-simulator-service", signing)
                .header("content-type", "application/json")
                .body(if body.is_null() {
                    vec![]
                } else {
                    body.to_string().into_bytes()
                })
                .unwrap(),
            status,
        )
    }
}

#[test]
fn question_set_drafts_and_immutable_versions() {
    let db = store::testing::db();
    let mut call = rest(&db, "elementalinference", "elemental-inference");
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

#[test]
fn medialive_saved_channels_show_summary_and_detail() {
    let db = store::testing::db();
    let mut send = fixture("medialive", &db);
    let list = || get("medialive", "/prod/channels");
    let detail = || get("medialive", "/prod/channels/1234567");
    send(detail(), 404);
    let arn = seed(
        &db,
        "medialive",
        "channel",
        "1234567",
        1,
        json!({"Name":"example","Id":"1234567","Arn":"arn:aws:medialive:us-east-1:000000000000:channel:1234567","State":"IDLE","LogLevel":"INFO"}),
    );
    let row = send(detail(), 200);
    assert_eq!(row["arn"], arn);
    assert_eq!(row["logLevel"], "INFO");
    let summary = send(list(), 200);
    assert_eq!(summary["channels"][0]["name"], "example");
    assert_eq!(summary["channels"][0]["state"], "IDLE");
}

#[test]
fn location_local_resource_lifecycle() {
    let db = store::testing::db();
    let mut call = metadata_http(&db, "location", "geo");
    for (prefix, plural, key, input, provider) in [
        (
            "places",
            "indexes",
            "IndexName",
            json!({"IndexName":"demo","DataSource":"Here","DataSourceConfiguration":{}}),
            "Here",
        ),
        (
            "routes",
            "calculators",
            "CalculatorName",
            json!({"CalculatorName":"demo","DataSource":"Grab"}),
            "Grab",
        ),
    ] {
        let collection = format!("/{prefix}/v0/{plural}");
        let list = format!("/{prefix}/v0/list-{plural}");
        let item = format!("{collection}/demo");
        let mut invalid = input.clone();
        invalid["DataSource"] = json!("Unknown");
        call("POST", &collection, invalid, 400);
        assert_eq!(call("POST", &collection, input, 200)[key], "demo");
        let original = call("GET", &item, Value::Null, 200);
        assert_eq!(original["DataSource"], provider);
        if prefix == "places" {
            assert_eq!(
                original["DataSourceConfiguration"]["IntendedUse"],
                "SingleUse"
            );
        }
        call(
            "PATCH",
            &item,
            json!({"PricingPlan":"Legacy","Description":"refused"}),
            400,
        );
        assert_eq!(call("GET", &item, Value::Null, 200), original);
        call("PATCH", &item, json!({"Description":"updated"}), 200);
        assert_eq!(
            call("GET", &item, Value::Null, 200)["Description"],
            "updated"
        );
        assert_eq!(
            call("POST", &list, json!({}), 200)["Entries"][0][key],
            "demo"
        );
        call("DELETE", &item, Value::Null, 200);
        call("GET", &item, Value::Null, 404);
    }
}

fn metadata_http<'a>(
    db: &'a Connection,
    model: &str,
    endpoint: &'static str,
) -> impl FnMut(&str, &str, Value, u16) -> Value + use<'a> {
    let mut send = inventory_bytes(db, crate::load(model).unwrap().with_service_checks());
    move |method: &str, path: &str, body: Value, status| {
        let reply = send(
            Request::builder()
                .method(method)
                .uri(path)
                .header("x-simulator-service", endpoint)
                .header("content-type", "application/json")
                .body(if body.is_null() {
                    vec![]
                } else {
                    body.to_string().into_bytes()
                })
                .unwrap(),
            status,
        );
        if reply.is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(&reply).unwrap()
        }
    }
}

#[test]
fn datazone_projects_require_a_domain_and_refuse_in_use_deletion() {
    let db = store::testing::db();
    let mut call = metadata_http(&db, "datazone", "datazone");
    let domain = "dzd_12345678901234";
    let list = format!("/v2/domains/{domain}/projects");
    call("POST", &list, json!({"name":"one"}), 404);
    seed(
        &db,
        "datazone",
        "domain",
        domain,
        1,
        json!({"name":"docs","id":domain,"status":"AVAILABLE"}),
    );
    call(
        "POST",
        &list,
        json!({"name":"one","domainUnitId":"demo"}),
        400,
    );
    let made = call("POST", &list, json!({"name":"one"}), 201);
    let id = made["id"].as_str().unwrap();
    let path = format!("{list}/{id}");
    assert_eq!(made["domainId"], domain);
    call("PATCH", &path, json!({"description":"metadata"}), 200);
    assert_eq!(
        call("GET", &path, Value::Null, 200)["description"],
        "metadata"
    );
    let arn = format!("arn:aws:datazone:us-east-1:000000000000:domain/{domain}/project/{id}");
    db.execute("INSERT INTO aws_datazone_asset_types(domain,name,project,description,created_ms,created_by,seq) VALUES(?,'sample',?,'',0,'demo',1)",[domain,&arn]).unwrap();
    let error = call("DELETE", &path, Value::Null, 400);
    assert!(
        error.to_string().contains("still has asset types"),
        "{error}"
    );
    assert_eq!(call("GET", &list, Value::Null, 200)["items"][0]["id"], id);
    db.execute(
        "DELETE FROM aws_datazone_asset_types WHERE project=?",
        [arn],
    )
    .unwrap();
    call("DELETE", &path, Value::Null, 204);
    call("GET", &path, Value::Null, 404);
}

#[test]
fn imagebuilder_lists_local_summaries_only() {
    let db = store::testing::db();
    let mut call = metadata_http(&db, "imagebuilder", "imagebuilder");
    for (n, (kind, path, key)) in [
        ("imagePipeline", "/ListImagePipelines", "imagePipelineList"),
        ("imageRecipe", "/ListImageRecipes", "imageRecipeSummaryList"),
        (
            "infrastructureConfiguration",
            "/ListInfrastructureConfigurations",
            "infrastructureConfigurationSummaryList",
        ),
    ]
    .into_iter()
    .enumerate()
    {
        seed(
            &db,
            "imagebuilder",
            kind,
            "demo",
            n as i64 + 1,
            json!({"name":"demo"}),
        );
        let page = call("POST", path, json!({}), 200);
        assert_eq!(page[key][0]["name"], "demo", "{page}");
        let error = call(
            "POST",
            path,
            json!({"filters":[{"name":"name","values":["demo"]}]}),
            400,
        );
        assert!(
            error
                .to_string()
                .contains("list filters are not implemented"),
            "{error}"
        );
    }
    call("POST", "/ListImageRecipes", json!({"owner":"Amazon"}), 400);
}

#[test]
fn association_inventory_combines_filters() {
    let db = store::testing::db();
    let model = "codeguru-reviewer";
    for (id, name, old) in [
        (1, "sample", false),
        (2, "other", false),
        (3, "sample", true),
    ] {
        seed(
            &db,
            model,
            "association",
            &id.to_string(),
            id,
            json!({"Name":name,"State":"Associated","ProviderType":"CodeCommit","Owner":"demo","olderThanListed":old}),
        );
    }
    let mut send = fixture(model, &db);
    let matches = send(
        get(
            model,
            "/associations?Name=sample&ProviderType=CodeCommit&Owner=demo&State=Associated",
        ),
        200,
    );
    let rows = matches["RepositoryAssociationSummaries"]
        .as_array()
        .unwrap();
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0]["Name"], "sample");
    assert_eq!(
        send(get(model, "/associations?Name=sample&Owner=someone"), 200)["RepositoryAssociationSummaries"],
        json!([])
    );
}

#[test]
fn location_names_and_collection_count_are_local() {
    let db = store::testing::db();
    let mut call = metadata_http(&db, "location", "geo");
    for (path, list, key) in [
        (
            "/geofencing/v0/collections",
            "/geofencing/v0/list-collections",
            "CollectionName",
        ),
        (
            "/tracking/v0/trackers",
            "/tracking/v0/list-trackers",
            "TrackerName",
        ),
    ] {
        let item = format!("{path}/demo");
        let created = call("POST", path, json!({(key):"demo"}), 200);
        assert_eq!(created[key], "demo");
        call("PATCH", &item, json!({"Description":"saved"}), 200);
        let before = call("GET", &item, Value::Null, 200);
        assert_eq!(before["Description"], "saved");
        assert_eq!(
            call("POST", list, json!({}), 200)["Entries"][0][key],
            "demo"
        );
        if key == "CollectionName" {
            assert_eq!(before["GeofenceCount"], 0);
            db.execute("INSERT INTO aws_location_geofences(collection,id,geometry,properties,created,updated) VALUES(?,'demo','{}','{}',0,0)",[created["CollectionArn"].as_str().unwrap()]).unwrap();
            assert_eq!(call("GET", &item, Value::Null, 200)["GeofenceCount"], 1);
        }
        call("DELETE", &item, Value::Null, 200);
        let missing = call("GET", &item, Value::Null, 404);
        if key == "CollectionName" {
            assert!(
                missing
                    .to_string()
                    .contains("Geofence collection demo does not exist."),
                "{missing}"
            );
        }
    }
}
mod changes;

#[test]
fn local_circle_definitions_replace_page_and_delete() {
    let db = store::testing::db();
    let mut call = metadata_http(&db, "location", "geo");
    let base = "/geofencing/v0/collections";
    let collection = format!("{base}/synthetic");
    let item = format!("{collection}/geofences/a");
    let list = format!("{collection}/list-geofences");
    let geometry = |radius: i32| json!({"Circle":{"Center":[0.0,0.0],"Radius":radius}});
    call("GET", &item, Value::Null, 404);
    for name in ["synthetic", "other"] {
        call("POST", base, json!({"CollectionName":name}), 200);
    }
    let put = call(
        "PUT",
        &item,
        json!({"Geometry":geometry(1),"GeofenceProperties":{"label":"test"}}),
        200,
    );
    assert_eq!(put["GeofenceId"], "a");
    assert_eq!(
        call("GET", &item, Value::Null, 200)["GeofenceProperties"]["label"],
        "test"
    );
    call("PUT", &item, json!({"Geometry":geometry(100001)}), 400);
    call(
        "PUT",
        &item,
        json!({"Geometry":{"Polygon":[[[0,0],[1,0],[0,1],[0,0]]]}}),
        501,
    );
    assert_eq!(
        call("GET", &item, Value::Null, 200)["Geometry"]["Circle"]["Radius"].as_f64(),
        Some(1.0)
    );
    db.execute(
        "UPDATE aws_location_geofences SET created=-1000 WHERE id='a'",
        [],
    )
    .unwrap();
    let updated = call("PUT", &item, json!({"Geometry":geometry(100000)}), 200);
    assert_ne!(updated["CreateTime"], updated["UpdateTime"]);
    let detail = call("GET", &item, Value::Null, 200);
    assert_eq!(detail["CreateTime"], updated["CreateTime"]);
    assert!(detail.get("GeofenceProperties").is_none());
    let batch = format!("{collection}/put-geofences");
    let result = call(
        "POST",
        &batch,
        json!({"Entries":[{"GeofenceId":"b","Geometry":geometry(2)},{"GeofenceId":"c","Geometry":geometry(0)}]}),
        200,
    );
    assert_eq!(result["Successes"][0]["GeofenceId"], "b");
    assert_eq!(result["Errors"][0]["Error"]["Code"], "ValidationError");
    assert_eq!(
        call("GET", &collection, Value::Null, 200)["GeofenceCount"],
        2
    );
    let first = call("POST", &list, json!({"MaxResults":1}), 200);
    assert_eq!(first["Entries"][0], detail);
    let token = first["NextToken"].as_str().unwrap();
    call(
        "POST",
        &format!("{base}/other/list-geofences"),
        json!({"NextToken":token}),
        400,
    );
    let remove = format!("{collection}/delete-geofences");
    let deleted = call("POST", &remove, json!({"GeofenceIds":["a","c"]}), 200);
    assert_eq!(
        deleted["Errors"][0]["Error"]["Code"],
        "ResourceNotFoundError"
    );
    call("GET", &item, Value::Null, 404);
    let next = call("POST", &list, json!({"NextToken":token}), 200);
    assert_eq!(next["Entries"][0]["GeofenceId"], "b");
    assert!(next.get("NextToken").is_none());
    call("DELETE", &collection, Value::Null, 200);
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_location_geofences", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}

#[test]
fn local_device_pools_remain_scoped_to_their_project() {
    let db = store::testing::db();
    let mut send = fixture("devicefarm", &db);
    let mut call = |op: &str, input: Value, code| {
        send(
            Request::post("/")
                .header("x-amz-target", format!("DeviceFarm_20150623.{op}"))
                .header("x-simulator-region", "us-west-2")
                .header("content-type", "application/x-amz-json-1.1")
                .body(input.to_string().into_bytes())
                .unwrap(),
            code,
        )
    };
    let project = call("CreateProject", json!({"name":"local"}), 200)["project"]["arn"].clone();
    let other = call("CreateProject", json!({"name":"other"}), 200)["project"]["arn"].clone();
    let rules = json!([{"attribute":"PLATFORM","operator":"EQUALS","value":"\"ANDROID\""}]);
    let created = call(
        "CreateDevicePool",
        json!({"name":"sample","rules":rules,"projectArn":project,"maxDevices":3}),
        200,
    );
    let arn = &created["devicePool"]["arn"];
    assert_eq!(created["devicePool"]["type"], "PRIVATE");
    assert_eq!(created["devicePool"]["rules"], rules);
    let selector = json!({"arn":arn});
    let error = call(
        "UpdateDevicePool",
        json!({"arn":arn,"name":"refused","maxDevices":1,"clearMaxDevices":false}),
        400,
    );
    assert!(
        error
            .to_string()
            .contains("cannot be used in the same request"),
        "{error}"
    );
    call(
        "UpdateDevicePool",
        json!({"arn":arn,"rules":[{"attribute":"PLATFORM","operator":"CONTAINS","value":"abc"}]}),
        400,
    );
    assert_eq!(call("GetDevicePool", selector.clone(), 200), created);
    let updated = call(
        "UpdateDevicePool",
        json!({"arn":arn,"name":"renamed","description":"local","clearMaxDevices":true}),
        200,
    );
    assert_eq!(updated["devicePool"]["name"], "renamed");
    assert!(updated["devicePool"].get("maxDevices").is_none());
    assert_eq!(call("GetDevicePool", selector.clone(), 200), updated);
    assert_eq!(
        call("ListDevicePools", json!({"arn":other}), 200)["devicePools"],
        json!([])
    );
    assert_eq!(
        call(
            "ListDevicePools",
            json!({"arn":project,"type":"CURATED"}),
            200
        )["devicePools"],
        json!([])
    );
    for n in 1..=50 {
        call(
            "CreateDevicePool",
            json!({"name":format!("pool-{n}"),"projectArn":project,"rules":rules}),
            200,
        );
    }
    let first = call("ListDevicePools", json!({"arn":project}), 200);
    assert_eq!(first["devicePools"].as_array().unwrap().len(), 50);
    assert_eq!(first["devicePools"][0], updated["devicePool"]);
    let token = first["nextToken"].as_str().unwrap();
    call(
        "ListDevicePools",
        json!({"arn":other,"nextToken":token}),
        400,
    );
    call("DeleteDevicePool", selector.clone(), 200);
    call("GetDevicePool", selector, 400);
    let second = call(
        "ListDevicePools",
        json!({"arn":project,"nextToken":token}),
        200,
    );
    assert_eq!(second["devicePools"][0]["name"], "pool-50");
    assert!(second.get("nextToken").is_none());
}

#[test]
fn local_environment_state_and_deletion_use_saved_timestamps() {
    let db = store::testing::db();
    let mut call = metadata_http(&db, "appconfig", "appconfig");
    let application = call("POST", "/applications", json!({"Name":"sample"}), 201);
    let app = application["Id"].as_str().unwrap();
    let list = format!("/applications/{app}/environments");
    let created = call("POST", &list, json!({"Name":"local"}), 201);
    let id = created["Id"].as_str().unwrap();
    let detail = format!("{list}/{id}");
    let arn =
        format!("arn:aws:appconfig:us-east-1:000000000000:application/{app}/environment/{id}");
    assert_eq!(
        call("GET", &detail, Value::Null, 200)["State"],
        "READY_FOR_DEPLOYMENT"
    );
    call("PATCH", &detail, json!({"Description":"updated"}), 200);
    assert_eq!(
        call("GET", &detail, Value::Null, 200)["Description"],
        "updated"
    );
    let strategy = "abc1234";
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(
        &tx,
        &Row {
            service: "appconfig".into(),
            region: "us-east-1".into(),
            kind: "deploymentStrategy".into(),
            id: strategy.into(),
            arn: format!("arn:aws:appconfig:us-east-1:000000000000:deploymentstrategy/{strategy}"),
            name: "demo".into(),
            seq: write::next_seq(&tx).unwrap(),
            document: crate::attach::document(&json!({"Id":strategy,"Name":"demo"})).unwrap(),
            ..Default::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
    // The bundled service model spells this DELETE route differently.
    let remove = format!("/deployementstrategies/{strategy}");
    db.execute("INSERT INTO aws_appconfig_deployments(environment,number,profile_id,strategy_id,config_name,version,description,duration,growth_type,growth,bake,started_ms)
        VALUES(?,1,'demo',?,'local',1,'',1,'LINEAR',10,1,-60000)",[&arn,strategy]).unwrap();
    assert_eq!(
        call("GET", &list, Value::Null, 200)["Items"][0]["State"],
        "DEPLOYING"
    );
    call("DELETE", &detail, Value::Null, 409);
    // DeleteDeploymentStrategy lacks ConflictException and uses the validation fallback.
    call("DELETE", &remove, Value::Null, 400);
    db.execute(
        "UPDATE aws_appconfig_deployments SET started_ms=-120000 WHERE environment=?",
        [&arn],
    )
    .unwrap();
    assert_eq!(
        call("GET", &detail, Value::Null, 200)["State"],
        "READY_FOR_DEPLOYMENT"
    );
    for (stop, state) in [("rolledBack", "ROLLED_BACK"), ("reverted", "REVERTED")] {
        db.execute(
            "UPDATE aws_appconfig_deployments SET stop=?,stopped_ms=0 WHERE environment=?",
            [stop, &arn],
        )
        .unwrap();
        assert_eq!(call("GET", &detail, Value::Null, 200)["State"], state);
    }
    call("DELETE", &remove, Value::Null, 204);
    call("DELETE", &detail, Value::Null, 204);
    call("GET", &detail, Value::Null, 404);
}

#[test]
fn local_domain_description_and_name_preserve_status() {
    let db = store::testing::db();
    let mut call = metadata_http(&db, "datazone", "datazone");
    let domain = "dzd_12345678901234";
    let path = format!("/v2/domains/{domain}");
    call("PUT", &path, json!({"name":"demo"}), 404);
    seed(
        &db,
        "datazone",
        "domain",
        domain,
        1,
        json!({"id":domain,"name":"old","status":"AVAILABLE"}),
    );
    let reply = call(
        "PUT",
        &path,
        json!({"name":"demo","description":"local"}),
        200,
    );
    assert_eq!(reply["name"], "demo");
    assert_eq!(reply["description"], "local");
    let saved = call("GET", &path, Value::Null, 200);
    assert_eq!(saved["name"], "demo");
    assert_eq!(saved["status"], "AVAILABLE");
    assert_eq!(saved["description"], "local");
}

#[test]
fn hosted_profile_metadata_roundtrips_without_versions() {
    let db = store::testing::db();
    let mut call = metadata_http(&db, "appconfig", "appconfig");
    let body = json!({"Name":"settings","LocationUri":"hosted","Type":"AWS.Freeform"});
    call(
        "POST",
        "/applications/abc1234/configurationprofiles",
        body.clone(),
        404,
    );
    let app = call("POST", "/applications", json!({"Name":"demo"}), 201);
    let app = app["Id"].as_str().unwrap();
    let profiles = format!("/applications/{app}/configurationprofiles");
    call(
        "POST",
        &profiles,
        json!({"Name":"flags","LocationUri":"hosted","Type":"AWS.AppConfig.FeatureFlags"}),
        501,
    );
    let profile = call("POST", &profiles, body, 201);
    let id = profile["Id"].as_str().unwrap();
    assert_eq!(profile["ApplicationId"], app);
    let path = format!("{profiles}/{id}");
    let edited = call(
        "PATCH",
        &path,
        json!({"Name":"renamed","Description":"local"}),
        200,
    );
    assert_eq!(edited["Id"], id);
    assert_eq!(edited["LocationUri"], "hosted");
    call("PATCH", &path, json!({"Name":""}), 400);
    let saved = call("GET", &path, Value::Null, 200);
    assert_eq!(saved["Description"], "local");
    assert_eq!(saved["Name"], "renamed");
    assert_eq!(saved["Type"], "AWS.Freeform");
    let items = call("GET", &profiles, Value::Null, 200);
    assert_eq!(items["Items"].as_array().unwrap().len(), 1);
    assert_eq!(items["Items"][0]["Id"], id);
    call("DELETE", &path, Value::Null, 204);
    call("GET", &path, Value::Null, 404);
    call("PATCH", &path, json!({"Name":"missing"}), 404);
    call("DELETE", &path, Value::Null, 404);
}

#[test]
fn hosted_profile_deletion_checks_the_owning_application() {
    let db = store::testing::db();
    let mut call = metadata_http(&db, "appconfig", "appconfig");
    let mut create_app = |name: &str| {
        call("POST", "/applications", json!({"Name":name}), 201)["Id"]
            .as_str()
            .unwrap()
            .to_owned()
    };
    let app = create_app("app-one");
    let other = create_app("app-two");
    let profiles = format!("/applications/{app}/configurationprofiles");
    let profile = call(
        "POST",
        &profiles,
        json!({"Name":"example","LocationUri":"hosted"}),
        201,
    );
    let id = profile["Id"].as_str().unwrap();
    let path = format!("{profiles}/{id}");
    for owner in [&app, &other] {
        let env = call(
            "POST",
            &format!("/applications/{owner}/environments"),
            json!({"Name":"sample"}),
            201,
        );
        let env = env["Id"].as_str().unwrap();
        let arn = format!(
            "arn:aws:appconfig:us-east-1:000000000000:application/{owner}/environment/{env}"
        );
        db.execute(
            "INSERT INTO aws_appconfig_deployments(environment,number,profile_id,strategy_id,config_name,version,description,duration,growth_type,growth,bake,started_ms)
             VALUES(?,1,?,'abc1234','example',1,'',1,'LINEAR',10,1,-60000)",
            [&arn,id],
        ).unwrap();
        if owner == &app {
            call("DELETE", &path, Value::Null, 409);
            assert_eq!(call("GET", &path, Value::Null, 200)["Id"], id);
            db.execute(
                "UPDATE aws_appconfig_deployments SET started_ms=-120000 WHERE environment=?",
                [&arn],
            )
            .unwrap();
        }
    }
    call("DELETE", &path, Value::Null, 204);
}

#[test]
fn hosted_profile_writes_preserve_unsupported_metadata_and_version_rows() {
    let db = store::testing::db();
    let mut call = metadata_http(&db, "appconfig", "appconfig");
    let app = call("POST", "/applications", json!({"Name":"demo"}), 201);
    let app = app["Id"].as_str().unwrap();
    let profiles = format!("/applications/{app}/configurationprofiles");
    let profile = call(
        "POST",
        &profiles,
        json!({"Name":"original","LocationUri":"hosted","Type":"AWS.Freeform"}),
        201,
    );
    let id = profile["Id"].as_str().unwrap();
    let path = format!("{profiles}/{id}");
    let arn = format!(
        "arn:aws:appconfig:us-east-1:000000000000:application/{app}/configurationprofile/{id}"
    );
    // A zero-length placeholder proves deletion cannot cascade into a version.
    db.execute(
        "INSERT INTO aws_appconfig_versions(profile,number,description,content_type,content,created_ms)
         VALUES(?,1,'','text/plain',X'',0)",
        [&arn],
    ).unwrap();
    call("DELETE", &path, Value::Null, 501);
    assert_eq!(
        db.query_row(
            "SELECT count(*) FROM aws_appconfig_versions WHERE profile=?",
            [&arn],
            |r| r.get::<_, i64>(0)
        )
        .unwrap(),
        1
    );
    db.execute(
        "UPDATE aws_catalog_resources SET document=json_set(document,'$.Type','AWS.AppConfig.FeatureFlags') WHERE arn=?",
        [&arn],
    ).unwrap();
    call("PATCH", &path, json!({"Name":"replacement"}), 501);
    call("DELETE", &path, Value::Null, 501);
    let saved = call("GET", &path, Value::Null, 200);
    assert_eq!(saved["Type"], "AWS.AppConfig.FeatureFlags");
    assert_eq!(saved["Name"], "original");
}

#[test]
fn ground_station_saved_profile_tags() {
    let id = "0f1e2d3c-aaaa-4bbb-8ccc-111122223333";
    let arn = format!("arn:aws:groundstation:us-east-1:000000000000:mission-profile/{id}");
    let db = super::stored_inventory(
        "groundstation",
        &[(
            "missionProfile",
            id,
            "",
            json!({"name":"sample","missionProfileId":id,"missionProfileArn":arn,"arn":arn}),
        )],
    );
    let mut call = metadata_http(&db, "groundstation", "groundstation");
    let tags = format!("/tags/{}", arn.replace('/', "%2F"));
    call("POST", &tags, json!({"tags":{"team":"local"}}), 200);
    assert_eq!(
        call("GET", &tags, Value::Null, 200)["tags"]["team"],
        "local"
    );
    call("DELETE", &format!("{tags}?tagKeys=team"), Value::Null, 200);
    assert!(
        call("GET", &tags, Value::Null, 200)["tags"]
            .get("team")
            .is_none()
    );
}

#[test]
fn appfabric_bundle_has_a_regional_limit_and_rejects_dependents() {
    let db = store::testing::db();
    let mut call = metadata_http(&db, "appfabric", "appfabric");
    let created = call(
        "POST",
        "/appbundles",
        json!({"tags":[{"key":"team","value":"local"}]}),
        201,
    );
    let arn = created["appBundle"]["arn"].as_str().unwrap();
    let path = format!("/appbundles/{}", arn.replace('/', "%2F"));
    call("POST", "/appbundles", json!({}), 402);
    assert_eq!(
        call("GET", &path, Value::Null, 200)["appBundle"]["arn"],
        arn
    );
    call("DELETE", &path, Value::Null, 204);
    assert_eq!(
        call("GET", "/appbundles", Value::Null, 200)["appBundleSummaryList"],
        json!([])
    );
    let id = arn.rsplit('/').next().unwrap();
    let child = "0f1e2d3c-aaaa-4bbb-8ccc-111122223333";
    let seeded = super::stored_inventory(
        "appfabric",
        &[
            ("appBundle", id, "", json!({"arn":arn})),
            (
                "ingestion",
                child,
                id,
                json!({"arn":format!("{arn}/ingestion/{child}"),"state":"disabled"}),
            ),
        ],
    );
    let mut saved = metadata_http(&seeded, "appfabric", "appfabric");
    saved("DELETE", &path, Value::Null, 409);
    assert_eq!(
        saved("GET", &path, Value::Null, 200)["appBundle"]["arn"],
        arn
    );
}

#[test]
fn connect_health_settings_use_the_saved_parent() {
    let id = "dom-12345678901234567";
    let arn = format!("arn:aws:health-agent:us-east-1:000000000000:domain/{id}");
    let child = "sub-123456789012345678901";
    let db = super::stored_inventory(
        "connecthealth",
        &[
            (
                "domain",
                id,
                "",
                json!({"name":"local","status":"ACTIVE","domainId":id,"arn":arn,"createdAt":"1970-01-01T00:00:00Z"}),
            ),
            (
                "subscription",
                child,
                id,
                json!({"domainId":id,"subscriptionId":child,"arn":format!("{arn}/subscription/{child}"),"status":"INACTIVE","createdAt":"1970-01-01T00:00:00Z","lastUpdatedAt":"1970-01-01T00:00:00Z"}),
            ),
        ],
    );
    let mut call = metadata_http(&db, "connecthealth", "health-agent");
    assert_eq!(
        call("GET", &format!("/domain/{id}"), Value::Null, 200)["name"],
        "local"
    );
    let tags = format!("/tags/{}", arn.replace('/', "%2F"));
    call("POST", &tags, json!({"tags":{"extra":"x"}}), 204);
    assert_eq!(call("GET", &tags, Value::Null, 200)["tags"]["extra"], "x");
    call("DELETE", &format!("{tags}?tagKeys=extra"), Value::Null, 204);
    assert_eq!(
        call("GET", &tags, Value::Null, 200)["tags"],
        json!({"team":"blue"})
    );
    let list = format!("/domains/{id}/subscriptions");
    let detail = format!("{list}/{child}");
    assert_eq!(
        call("GET", &detail, Value::Null, 200)["subscription"]["status"],
        "INACTIVE"
    );
    assert_eq!(
        call("GET", &list, Value::Null, 200)["subscriptions"][0]["status"],
        "INACTIVE"
    );
    let child_tags = format!("{tags}%2Fsubscription%2F{child}");
    call("POST", &child_tags, json!({"tags":{"extra":"no"}}), 400);
    call(
        "DELETE",
        &format!("{child_tags}?tagKeys=team"),
        Value::Null,
        400,
    );
}

#[test]
fn catalog_settings_gamelift_definitions_survive_rejected_edits() {
    let db = store::testing::db();
    let mut send = fixture("gamelift", &db);
    let mut call = |op: &str, input: Value, status| {
        send(
            Request::post("/")
                .header("x-amz-target", format!("GameLift.{op}"))
                .header("content-type", "application/x-amz-json-1.1")
                .body(input.to_string().into_bytes())
                .unwrap(),
            status,
        )
    };
    let alias = call(
        "CreateAlias",
        json!({"Name":"retired","RoutingStrategy":{"Type":"TERMINAL","Message":"Ended"}}),
        200,
    );
    let id = &alias["Alias"]["AliasId"];
    assert!(id.as_str().unwrap().starts_with("alias-"));
    let updated = call(
        "UpdateAlias",
        json!({"AliasId":alias["Alias"]["AliasArn"],"Description":"old"}),
        200,
    );
    assert_eq!(updated["Alias"]["Description"], "old");
    call(
        "UpdateAlias",
        json!({"AliasId":id,"RoutingStrategy":{"Type":"SIMPLE"}}),
        400,
    );
    assert_eq!(
        call("DescribeAlias", json!({"AliasId":id}), 200)["Alias"]["RoutingStrategy"]["Message"],
        "Ended"
    );

    let queue = call("CreateGameSessionQueue", json!({"Name":"lobby"}), 200);
    assert_eq!(queue["GameSessionQueue"]["TimeoutInSeconds"], 600);
    call(
        "UpdateGameSessionQueue",
        json!({"Name":"lobby","TimeoutInSeconds":120}),
        200,
    );
    let queues = call("DescribeGameSessionQueues", json!({"Names":["lobby"]}), 200);
    assert_eq!(queues["GameSessionQueues"][0]["TimeoutInSeconds"], 120);
    assert_eq!(queues["GameSessionQueues"][0]["Destinations"], json!([]));

    for malformed in ["{}", "[]"] {
        let error = call(
            "CreateMatchmakingRuleSet",
            json!({"Name":"duel","RuleSetBody":malformed}),
            400,
        );
        assert_eq!(error["__type"], "InvalidRequestException");
        assert_eq!(
            error["Message"],
            "RuleSetBody must be a JSON object with ruleLanguageVersion and teams."
        );
    }
    let body =
        r#"{"ruleLanguageVersion":"1.0","teams":[{"name":"side","minPlayers":1,"maxPlayers":2}]}"#;
    call(
        "CreateMatchmakingRuleSet",
        json!({"Name":"duel","RuleSetBody":body}),
        200,
    );
    let rules = call(
        "DescribeMatchmakingRuleSets",
        json!({"Names":["duel"]}),
        200,
    );
    assert_eq!(rules["RuleSets"][0]["RuleSetBody"], body);
    call("DeleteMatchmakingRuleSet", json!({"Name":"duel"}), 200);
    call("DeleteGameSessionQueue", json!({"Name":"lobby"}), 200);
    call("DeleteAlias", json!({"AliasId":id}), 200);
}

#[test]
fn catalog_settings_saved_application_description_and_labels() {
    let id = "a-123456789";
    let arn = format!("arn:aws:gameliftstreams:us-east-1:000000000000:application/{id}");
    let db = store::testing::db();
    seed(
        &db,
        "gameliftstreams",
        "application",
        id,
        1,
        json!({"Id":id,"Arn":arn,"Status":"INITIALIZED","Description":"original"}),
    );
    let mut call = metadata_http(&db, "gameliftstreams", "gameliftstreams");
    let path = format!("/applications/{id}");
    let saved = call("PATCH", &path, json!({"Description":"local"}), 200);
    call("PATCH", &path, json!({}), 501);
    assert_eq!(saved["Status"], "INITIALIZED");
    assert_eq!(saved["Arn"], arn);
    assert_eq!(call("GET", &path, Value::Null, 200)["Description"], "local");
    let tags = format!("/tags/{}", arn.replace('/', "%2F"));
    call("POST", &tags, json!({"Tags":{"stage":"dev"}}), 200);
    assert_eq!(call("GET", &tags, Value::Null, 200)["Tags"]["stage"], "dev");
    call("DELETE", &format!("{tags}?tagKeys=stage"), Value::Null, 200);
    assert_eq!(
        call("GET", &tags, Value::Null, 200)["Tags"],
        json!({"team":"blue"})
    );
}

#[test]
fn catalog_settings_mediatailor_reserved_tags_leave_the_channel_unchanged() {
    let arn = "arn:aws:mediatailor:us-east-1:000000000000:channel/local";
    let db = store::testing::db();
    seed(
        &db,
        "mediatailor",
        "channel",
        "local",
        1,
        json!({"Arn":arn,"ChannelName":"local","ChannelState":"STOPPED"}),
    );
    let mut call = metadata_http(&db, "mediatailor", "mediatailor");
    let path = format!("/tags/{}", arn.replace('/', "%2F"));
    call("POST", &path, json!({"tags":{"stage":"dev"}}), 204);
    call(
        "POST",
        &path,
        json!({"tags":{"AwS:owner":"x","stage":"wrong"}}),
        400,
    );
    assert_eq!(
        call("GET", &path, Value::Null, 200)["tags"],
        json!({"team":"blue","stage":"dev"})
    );
}

#[test]
fn catalog_settings_project_tags_are_scoped() {
    let db = store::testing::db();
    let mut send = fixture("devicefarm", &db);
    let mut call = |op: &str, input: Value, status| {
        send(
            Request::post("/")
                .header("x-amz-target", format!("DeviceFarm_20150623.{op}"))
                .header("x-simulator-region", "us-west-2")
                .header("content-type", "application/x-amz-json-1.1")
                .body(input.to_string().into_bytes())
                .unwrap(),
            status,
        )
    };
    let project = call("CreateProject", json!({"name":"local"}), 200)["project"]["arn"].clone();
    let other = call("CreateProject", json!({"name":"other"}), 200)["project"]["arn"].clone();
    let labels = json!([{"Key":"team","Value":"local"}]);
    call(
        "TagResource",
        json!({"ResourceARN":project,"Tags":labels}),
        200,
    );
    assert_eq!(
        call("ListTagsForResource", json!({"ResourceARN":project}), 200)["Tags"],
        labels
    );
    assert_eq!(
        call("ListTagsForResource", json!({"ResourceARN":other}), 200)["Tags"],
        json!([])
    );
    call(
        "UntagResource",
        json!({"ResourceARN":project,"TagKeys":["team"]}),
        200,
    );
    assert_eq!(
        call("ListTagsForResource", json!({"ResourceARN":project}), 200)["Tags"],
        json!([])
    );
}

#[test]
fn local_prefetch_metadata_preserves_dependencies_and_scope() {
    let db = store::testing::db();
    let mut call = metadata_http(&db, "mediatailor", "mediatailor");
    let config = "/playbackConfiguration/demo";
    let list = "/prefetchSchedule/demo";
    let schedule = "/prefetchSchedule/demo/morning";
    let windows = json!({
        "StreamId":"synthetic",
        "Retrieval":{"EndTime":1795996800},
        "Consumption":{"EndTime":1796083200}
    });
    call("POST", schedule, windows.clone(), 404);
    for (seq, name) in [(1, "demo"), (2, "other")] {
        seed(
            &db,
            "mediatailor",
            "playbackConfiguration",
            name,
            seq,
            json!({"Name":name}),
        );
    }
    call("POST", schedule, json!({"ScheduleType":"RECURRING"}), 501);
    call(
        "POST",
        schedule,
        json!({"Retrieval":{},"Consumption":{"EndTime":1796083200}}),
        400,
    );
    let saved = call("POST", schedule, windows.clone(), 200);
    assert_eq!(saved["Name"], "morning");
    assert_eq!(saved["ScheduleType"], "SINGLE");
    assert_eq!(saved["PlaybackConfigurationName"], "demo");
    assert_eq!(
        saved["Arn"],
        "arn:aws:mediatailor:us-east-1:000000000000:prefetchSchedule/demo/morning"
    );
    call("DELETE", config, Value::Null, 409);
    let detail = call("GET", schedule, Value::Null, 200);
    assert_eq!(detail["Retrieval"]["EndTime"].as_f64(), Some(1795996800.0));
    let filtered = call(
        "POST",
        list,
        json!({"StreamId":"synthetic","ScheduleType":"SINGLE"}),
        200,
    );
    assert_eq!(filtered["Items"].as_array().unwrap().len(), 1);
    call("GET", "/prefetchSchedule/other/morning", Value::Null, 404);
    call("DELETE", schedule, Value::Null, 204);
    call("DELETE", config, Value::Null, 204);
    call("POST", schedule, windows, 404);
    // Only a synthetic association marker, with no viewer or media data.
    db.execute(
        "INSERT INTO aws_mediatailor_sessions
         (region,id,config,config_seq,asset,mode,variants,created_ms,expires_ms)
         VALUES('us-east-1','marker','other',2,'','server','[]',0,1000)",
        [],
    )
    .unwrap();
    call("DELETE", "/playbackConfiguration/other", Value::Null, 501);
    let retained: i64 = db
        .query_row(
            "SELECT count(*) FROM aws_catalog_resources
         WHERE service='mediatailor' AND kind='playbackConfiguration' AND name='other'",
            [],
            |r| r.get(0),
        )
        .unwrap();
    assert_eq!(retained, 1);
}

#[test]
fn saved_stream_group_expiry_is_projected_without_changing_storage() {
    let db = store::testing::db();
    let mut call = metadata_http(&db, "gameliftstreams", "gameliftstreams");
    let list = "/streamgroups";
    assert_eq!(call("GET", list, Value::Null, 200)["Items"], json!([]));
    call("GET", "/streamgroups/sg-000000000", Value::Null, 404);
    for (seq, id, expiry) in [
        (1, "sg-111111111", "1970-01-01T00:00:00Z"),
        (2, "sg-222222222", "1970-01-01T00:00:00.001Z"),
    ] {
        let arn = format!("arn:aws:gameliftstreams:us-east-1:000000000000:streamgroup/{id}");
        seed(
            &db,
            "gameliftstreams",
            "streamGroup",
            id,
            seq,
            json!({
                "Arn":arn,"Id":id,"Status":"ACTIVE","StreamClass":"gen4n_high","ExpiresAt":expiry,
                "AssociatedApplications":[],"LocationStates":[]
            }),
        );
    }
    let page = call("GET", "/streamgroups?MaxResults=1", Value::Null, 200);
    assert_eq!(page["Items"][0]["Status"], "EXPIRED");
    assert!(page["Items"][0].get("LocationStates").is_none());
    let token = page["NextToken"].as_str().unwrap();
    let next = call(
        "GET",
        &format!("{list}?MaxResults=1&NextToken={token}"),
        Value::Null,
        200,
    );
    assert_eq!(next["Items"][0]["Id"], "sg-222222222");
    assert_eq!(next["Items"][0]["Status"], "ACTIVE");
    assert!(next.get("NextToken").is_none());
    let detail = call("GET", "/streamgroups/sg-111111111", Value::Null, 200);
    assert_eq!(detail["Status"], "EXPIRED");
    assert_eq!(detail["AssociatedApplications"], json!([]));
    let arn = detail["Arn"].as_str().unwrap();
    let stored = store::read::find_arn(&db, "gameliftstreams", arn).unwrap();
    assert_eq!(crate::attach::text(&stored.document, "Status"), "ACTIVE");
    let tags = format!("/tags/{}", arn.replace('/', "%2F"));
    call("POST", &tags, json!({"Tags":{"stage":"demo"}}), 200);
    assert_eq!(
        call("GET", &tags, Value::Null, 200)["Tags"]["stage"],
        "demo"
    );
    call("DELETE", &format!("{tags}?tagKeys=stage"), Value::Null, 200);
    assert_eq!(
        call("GET", &tags, Value::Null, 200)["Tags"],
        json!({"team":"blue"})
    );
}

#[test]
fn elemental_dictionary_entries() {
    let db = store::testing::db();
    let model = "elementalinference";
    let mut call = rest(&db, model, "elemental-inference");
    let root = "/v1/dictionary";
    let create = |entries: &str| json!({"name":"terms","language":"eng","entries":entries,"tags":{"team":"a"}});
    let mut reserved = create("[]");
    reserved["tags"] = json!({"AWS:bad":"x"});
    call("POST", root, reserved, 400);
    for bad in [
        "{}",
        "null",
        "[1]",
        r#"[{"content":" "}]"#,
        r#"[{"content":1,"content":"word"}]"#,
        r#"[{"content":"word","sounds_like":42,"sounds_like":[]}]"#,
        r#"[{"content":"a","sounds_like":[1]}]"#,
        r#"[{"content":"a","sounds_like":[" "]}]"#,
        r#"[{"content":"a","sounds_like":["д"]}]"#,
    ] {
        call("POST", root, create(bad), 400);
    }
    let mut long = json!([{"content":"<𠀀".repeat(20450),"sounds_like":["café"]}]).to_string();
    long.push_str(&" ".repeat(40960 - long.chars().count()));
    call("POST", root, create(&format!("{long} ")), 400);
    let created = call("POST", root, create(&long), 202);
    assert_eq!(created["status"], "CREATING");
    assert_eq!(created["references"], json!([]));
    let id = created["id"].as_str().unwrap();
    let path = format!("{root}/{id}");
    let export = format!("{path}/entries/export");
    let parts = || {
        store::read::list(&db, model, "us-east-1", "dictionaryEntries", id)
            .unwrap()
            .len()
    };
    assert_eq!(parts(), 4);
    let saved = call("GET", &path, Value::Null, 200);
    assert_eq!(saved["status"], "AVAILABLE");
    assert_eq!(saved["tags"]["team"], "a");
    assert!(saved.get("entries").is_none());
    call("PATCH", &path, json!({"name":"updated"}), 200);
    call("PATCH", &path, json!({"language":"ara"}), 400);
    assert_eq!(call("GET", &path, Value::Null, 200)["language"], "eng");
    assert_eq!(
        call("GET", &export, Value::Null, 200)["entries"].as_str(),
        Some(long.as_str())
    );
    let replacement = r#"[{"content":"b","sounds_like":["ب"]}]"#;
    call(
        "PATCH",
        &path,
        json!({"language":"ara","entries":replacement}),
        200,
    );
    assert_eq!(parts(), 1);
    assert_eq!(
        call("GET", &export, Value::Null, 200)["entries"],
        replacement
    );
    call("PATCH", &path, json!({"entries":""}), 200);
    assert_eq!(parts(), 0);
    assert_eq!(call("GET", &export, Value::Null, 200)["entries"], "");
    call("PATCH", &path, json!({"entries":"[]"}), 200);
    assert_eq!(
        call("GET", "/v1/dictionaries", Value::Null, 200)["dictionaries"][0]["name"],
        "updated"
    );
    assert_eq!(
        call("DELETE", &path, Value::Null, 202)["status"],
        "DELETING"
    );
    assert_eq!(parts(), 0);
    call("GET", &export, Value::Null, 404);
    for _ in 0..10 {
        call("POST", root, create("[]"), 202);
    }
    call("POST", root, create("[]"), 402);
    assert_eq!(
        store::read::list_region(&db, model, "us-east-1", "dictionaryEntries")
            .unwrap()
            .len(),
        10
    );
}

#[test]
fn elemental_dictionary_references() {
    let db = store::testing::db();
    let model = "elementalinference";
    seed(
        &db,
        model,
        "dictionary",
        "abc",
        1,
        json!({"name":"words","id":"abc","language":"eng","references":["feed"],"status":"CREATING"}),
    );
    let mut call = rest(&db, model, "elemental-inference");
    let path = "/v1/dictionary/abc";
    call("PATCH", path, json!({"language":"fra"}), 400);
    call("DELETE", path, Value::Null, 409);
    assert_eq!(call("GET", path, Value::Null, 200)["status"], "REFERENCED");
}

#[test]
fn chime_standalone_meetings() {
    let db = store::testing::db();
    let service = crate::load("chime-sdk-meetings")
        .unwrap()
        .with_service_checks();
    assert_eq!(
        crate::describe::advertised(&service).0,
        ["CreateMeeting", "GetMeeting", "DeleteMeeting"]
    );
    let mut send = inventory_bytes(&db, service);
    let mut call = |method: &str, path: &str, body: &Value, status| {
        let req = Request::builder()
            .method(method)
            .uri(path)
            .header("x-simulator-service", "chime")
            .header("content-type", "application/json")
            .body(if body.is_null() {
                vec![]
            } else {
                body.to_string().into_bytes()
            })
            .unwrap();
        let bytes = send(req, status);
        if bytes.is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(&bytes).unwrap()
        }
    };
    let root = "/meetings";
    let input = json!({"ClientRequestToken":"sample-1","MediaRegion":"eu-west-1","ExternalMeetingId":"standup","MeetingHostId":"host-1","TenantIds":["tenant-a"],"MeetingFeatures":{"Video":{"MaxResolution":"FHD"}}});
    for (key, bad) in [
        ("MediaRegion", json!("il-central-1")),
        ("ExternalMeetingId", json!("AWS:reserved")),
        ("MeetingHostId", json!("host?")),
        ("TenantIds", json!(["aaaa"])),
        ("TenantIds", json!(["tenant:x"])),
        (
            "MeetingFeatures",
            json!({"Content":{"MaxResolution":"UHD"},"Attendee":{"MaxCount":26}}),
        ),
        ("MediaPlacementNetworkType", json!("DualStack")),
        ("Tags", json!([{"Key":"team","Value":"a"}])),
    ] {
        let mut invalid = input.clone();
        invalid[key] = bad;
        call("POST", root, &invalid, 400);
    }
    let created = call("POST", root, &input, 200);
    let m = &created["Meeting"];
    let id = m["MeetingId"].as_str().unwrap();
    let path = format!("{root}/{id}");
    assert_eq!(
        m["MeetingArn"],
        format!("arn:aws:chime:us-east-1:000000000000:meeting/{id}")
    );
    for key in [
        "ExternalMeetingId",
        "MediaRegion",
        "MeetingHostId",
        "TenantIds",
        "MeetingFeatures",
    ] {
        assert_eq!(m[key], input[key]);
    }
    assert!(m.get("MediaPlacement").is_none());
    assert!(m.get("ClientRequestToken").is_none());
    assert_eq!(
        db.query_row(
            "SELECT max_attendees FROM aws_chime_meetings WHERE id=?",
            [id],
            |r| r.get::<_, i64>(0)
        )
        .unwrap(),
        25
    );
    assert_eq!(call("POST", root, &input, 200), created);
    let mut changed = input.clone();
    changed["ExternalMeetingId"] = json!("other");
    call("POST", root, &changed, 400);
    assert_eq!(call("GET", &path, &Value::Null, 200), created);
    db.execute(
        "UPDATE aws_chime_meetings SET created_ms=-86400000 WHERE id=?",
        [id],
    )
    .unwrap();
    let fresh = call("POST", root, &changed, 200);
    assert_ne!(fresh["Meeting"]["MeetingId"], id);
    // The catalog projects the empty output as {} before HTTP transport.
    assert_eq!(call("DELETE", &path, &Value::Null, 204), json!({}));
    call("GET", &path, &Value::Null, 404);
    call("DELETE", &path, &Value::Null, 404);
    let live = fresh["Meeting"]["MeetingId"].as_str().unwrap();
    // Synthetic occupancy only. No usable attendee credential.
    db.execute("INSERT INTO aws_chime_attendees(meeting,id,external_user_id,external_key,join_token) VALUES(?,'example','team','team','')",[live]).unwrap();
    call("DELETE", &format!("{root}/{live}"), &Value::Null, 501);
    assert_eq!(
        call("GET", &format!("{root}/{live}"), &Value::Null, 200),
        fresh
    );
}

#[test]
fn chime_regional_capacity_and_replay() {
    let db = store::testing::db();
    let mut dispatch = fixture("chime-sdk-meetings", &db);
    let mut create = |token: &str, status| {
        let body = json!({"ClientRequestToken":token,"MediaRegion":"us-east-1","ExternalMeetingId":"local"});
        let request = Request::post("/meetings")
            .header("x-simulator-service", "chime")
            .header("content-type", "application/json")
            .body(body.to_string().into_bytes())
            .unwrap();
        dispatch(request, status)
    };
    db.execute_batch("WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<250)
        INSERT INTO aws_chime_meetings SELECT 'sample-'||n,CASE WHEN n=250 THEN 'us-west-2' ELSE 'us-east-1' END,'local',NULL,'us-east-1','{}','[]',250,'seed-'||n,'',0 FROM seq;").unwrap();
    let last = create("last", 200);
    assert_eq!(create("last", 200), last);
    create("over", 400);
    assert_eq!(
        db.query_row(
            "SELECT count(*) FROM aws_chime_meetings WHERE region='us-east-1'",
            [],
            |r| r.get::<_, i64>(0)
        )
        .unwrap(),
        250
    );
}

#[test]
fn chime_meeting_checks_the_requested_resource_before_lookup() {
    struct Denied;
    impl Policy for Denied {
        fn decide(
            &mut self,
            _: &str,
            action: &str,
            target: &str,
        ) -> std::result::Result<String, Failure> {
            match action {
                "chime:CreateMeeting" => assert_eq!(target, "*"),
                "chime:GetMeeting" | "chime:DeleteMeeting" => assert_eq!(
                    target,
                    "arn:aws:chime:us-east-1:000000000000:meeting/11111111-1111-4111-8111-111111111111"
                ),
                _ => panic!("unexpected action {action}"),
            }
            Ok("explicit-deny".into())
        }
    }
    let db = store::testing::db();
    let index = Index::new(vec![
        crate::load("chime-sdk-meetings")
            .unwrap()
            .with_service_checks(),
    ])
    .unwrap();
    let dispatcher = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let mut random = Random(0);
    let missing = "/meetings/11111111-1111-4111-8111-111111111111";
    for (method, path) in [("POST", "/meetings"), ("GET", missing), ("DELETE", missing)] {
        let body = if method == "POST" {
            json!({"ClientRequestToken":"local-2","MediaRegion":"us-east-1","ExternalMeetingId":"standup"}).to_string().into_bytes()
        } else {
            vec![]
        };
        let request = Request::builder()
            .method(method)
            .uri(path)
            .header("x-simulator-service", "chime")
            .header("content-type", "application/json")
            .body(body)
            .unwrap();
        let reply = dispatcher.serve(
            &request,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut random,
                policy: &mut Denied,
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(reply.status(), 403);
    }
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_chime_meetings", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}

#[test]
fn license_configuration_and_empty_usage() {
    let db = store::testing::db();
    let service = crate::load("license-manager")
        .unwrap()
        .with_service_checks();
    let mut call = inventory_dispatch(&db, service, "AWSLicenseManager");
    let key = call(
        "CreateLicenseConfiguration",
        json!({"Name":"ordinary","LicenseCountingType":"Instance","LicenseCount":1,"LicenseCountHardLimit":true}),
        200,
    );
    let arn = &key["LicenseConfigurationArn"];
    assert!(arn.is_string());
    call(
        "UpdateLicenseConfiguration",
        json!({"LicenseConfigurationArn":arn,"Description":"edited"}),
        200,
    );
    let got = call("GetLicenseConfiguration", key.clone(), 200);
    assert_eq!(got["Description"], "edited");
    assert_eq!(got["ConsumedLicenses"], 0);
    assert_eq!(
        call("ListUsageForLicenseConfiguration", key.clone(), 200)["LicenseConfigurationUsageList"],
        json!([])
    );
    call("DeleteLicenseConfiguration", key, 200);
    assert_eq!(
        call("ListLicenseConfigurations", json!({}), 200)["LicenseConfigurations"],
        json!([])
    );
}

#[test]
fn resiliencehub_local_app_versions() {
    let db = store::testing::db();
    let mut dispatch = fixture("resiliencehub", &db);
    let mut call = |path: &str, body: Value, status| {
        dispatch(
            Request::post(path)
                .header("x-simulator-service", "resiliencehub")
                .header("content-type", "application/json")
                .body(body.to_string().into_bytes())
                .unwrap(),
            status,
        )
    };
    call(
        "/create-app",
        json!({"name":"ordinary","assessmentSchedule":"Daily"}),
        400,
    );
    call(
        "/create-app",
        json!({"name":"ordinary","permissionModel":{"type":"LegacyIAMUser"}}),
        501,
    );
    let created = call("/create-app", json!({"name":"ordinary"}), 200);
    assert_eq!(created["app"]["assessmentSchedule"], "Disabled");
    let arn = &created["app"]["appArn"];
    assert!(arn.is_string());
    let key = json!({"appArn":arn});
    assert_eq!(
        call(
            "/update-app",
            json!({"appArn":arn,"description":"edited"}),
            200
        )["app"]["description"],
        "edited"
    );
    call("/publish-app-version", key.clone(), 400);
    let put = "/put-draft-app-version-template";
    for body in [
        r#"{"version":1,"version":2}"#,
        r#"{"resources":[{}]}"#,
        r#"{"additionalInfo":{"x":1}}"#,
    ] {
        call(put, json!({"appArn":arn,"appTemplateBody":body}), 400);
    }
    let original = r#" { "resources": [{"logicalResourceId":{"identifier":"example"},"type":"sample","name":"demo"}],"version":1 } "#;
    for (i, body) in [original, "{}"].into_iter().enumerate() {
        assert_eq!(
            call(put, json!({"appArn":arn,"appTemplateBody":body}), 200)["appVersion"],
            "draft"
        );
        assert_eq!(
            call(
                "/publish-app-version",
                json!({"appArn":arn,"versionName":"fixture"}),
                200
            )["identifier"],
            i + 1
        );
    }
    for (version, expected) in [("1", original), ("release", "{}"), ("draft", "{}")] {
        assert_eq!(
            call(
                "/describe-app-version-template",
                json!({"appArn":arn,"appVersion":version}),
                200
            )["appTemplateBody"],
            expected
        );
    }
    let first = call(
        "/list-app-versions",
        json!({"appArn":arn,"maxResults":1}),
        200,
    );
    assert_eq!(first["appVersions"][0]["appVersion"], "1");
    assert!(first["nextToken"].is_string());
    let next = call(
        "/list-app-versions",
        json!({"appArn":arn,"nextToken":first["nextToken"]}),
        200,
    );
    assert_eq!(next["appVersions"][0]["appVersion"], "release");
    assert_eq!(next["appVersions"][0]["versionName"], "fixture");
    call("/delete-app", key.clone(), 200);
    call("/list-app-versions", key, 404);
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_resiliencehub_versions", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}

#[test]
fn local_definition_registration() {
    let service = crate::load("license-manager")
        .unwrap()
        .with_service_checks();
    let (active, held) = crate::describe::advertised(&service);
    assert_eq!(active.len(), 9);
    assert_eq!(held.len(), 3);
    for op in [
        "UpdateLicenseSpecificationsForResource",
        "ListLicenseSpecificationsForResource",
        "ListAssociationsForLicenseConfiguration",
    ] {
        assert!(held.contains(&op));
    }
    let app = crate::load("resiliencehub").unwrap().with_service_checks();
    let (active, held) = crate::describe::advertised(&app);
    assert_eq!(active.len(), 17);
    assert_eq!(
        held,
        [
            "StartAppAssessment",
            "DescribeAppAssessment",
            "ListAppAssessments",
            "DeleteAppAssessment",
            "ListAppComponentCompliances"
        ]
    );
}

#[test]
fn resiliencehub_deletion_preserves_existing_assessments() {
    let db = store::testing::db();
    let mut dispatch = fixture("resiliencehub", &db);
    let mut call = |path: &str, body: Value, status| {
        dispatch(
            Request::post(path)
                .header("x-simulator-service", "resiliencehub")
                .header("content-type", "application/json")
                .body(body.to_string().into_bytes())
                .unwrap(),
            status,
        )
    };
    let app = call("/create-app", json!({"name":"ordinary"}), 200);
    let key = json!({"appArn":app["app"]["appArn"]});
    let assessment = seed(
        &db,
        "resiliencehub",
        "assessment",
        "11111111-1111-4111-8111-111111111111",
        99,
        key.clone(),
    );
    call("/delete-app", key.clone(), 501);
    call("/describe-app", key, 200);
    assert!(store::read::find_arn(&db, "resiliencehub", &assessment).is_ok());
}

#[test]
fn definition_group_sampling() {
    let db = store::testing::db();
    let mut dispatch = fixture("xray", &db);
    let mut call = |op: &str, body: Value, status| {
        dispatch(
            Request::post(format!("/{op}"))
                .header("x-simulator-service", "xray")
                .header("content-type", "application/json")
                .body(body.to_string().into_bytes())
                .unwrap(),
            status,
        )
    };
    let create = json!({"SamplingRule":{"RuleName":"sample","ResourceARN":"*","Priority":2,"FixedRate":0.5,"ReservoirSize":1,"ServiceName":"*","ServiceType":"*","Host":"*","HTTPMethod":"*","URLPath":"*","Version":1}});
    let made = call("CreateSamplingRule", create.clone(), 200);
    let arn = &made["SamplingRuleRecord"]["SamplingRule"]["RuleARN"];
    assert!(arn.is_string());
    call("CreateSamplingRule", create, 400);
    call(
        "TagResource",
        json!({"ResourceARN":arn,"Tags":[{"Key":"team","Value":"demo"}]}),
        200,
    );
    assert_eq!(
        call("ListTagsForResource", json!({"ResourceARN":arn}), 200)["Tags"][0]["Value"],
        "demo"
    );
    call(
        "UntagResource",
        json!({"ResourceARN":arn,"TagKeys":["team"]}),
        200,
    );
    assert_eq!(
        call("ListTagsForResource", json!({"ResourceARN":arn}), 200)["Tags"],
        json!([])
    );
    call(
        "UpdateSamplingRule",
        json!({"SamplingRuleUpdate":{"RuleARN":arn,"Priority":3}}),
        200,
    );
    call(
        "UpdateSamplingRule",
        json!({"SamplingRuleUpdate":{"RuleName":"Default","Priority":3}}),
        400,
    );
    let rules = call("GetSamplingRules", json!({}), 200);
    assert_eq!(
        rules["SamplingRuleRecords"][0]["SamplingRule"]["Priority"],
        3
    );
    assert_eq!(
        rules["SamplingRuleRecords"][1]["SamplingRule"]["RuleName"],
        "Default"
    );
    call("DeleteSamplingRule", json!({"RuleName":"Default"}), 400);
    call("DeleteSamplingRule", json!({"RuleName":"sample"}), 200);
    assert_eq!(
        call("GetSamplingRules", json!({}), 200)["SamplingRuleRecords"]
            .as_array()
            .unwrap()
            .len(),
        1
    );
}

#[test]
fn definition_group_dashboard() {
    let db = store::testing::db();
    seed(
        &db,
        "grafana",
        "workspace",
        "g-1234567890",
        1,
        json!({"id":"g-1234567890","grafanaVersion":"09.04.0"}),
    );
    let mut send = inventory_bytes(&db, crate::load("grafana").unwrap().with_service_checks());
    let mut call = |path: &str, body: Value, status| {
        let mut req = if body.is_null() {
            Request::get(path)
        } else {
            Request::put(path)
        };
        req = req
            .header("x-simulator-service", "grafana")
            .header("content-type", "application/json");
        let data = send(
            req.body(if body.is_null() {
                vec![]
            } else {
                body.to_string().into_bytes()
            })
            .unwrap(),
            status,
        );
        if data.is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(&data).unwrap()
        }
    };
    let path = "/workspaces/g-1234567890/configuration";
    assert_eq!(call(path, Value::Null, 200)["configuration"], "{}");
    let versions = call(
        "/versions?workspace-id=g-1234567890&maxResults=1",
        Value::Null,
        200,
    );
    assert_eq!(versions["grafanaVersions"], json!(["10.4"]));
    assert!(versions["nextToken"].is_string());
    let config = r#" { "unifiedAlerting": {"enabled":false} } "#;
    call(
        path,
        json!({"configuration":config,"grafanaVersion":"10.4"}),
        202,
    );
    call(
        path,
        json!({"configuration":"{}","grafanaVersion":"9.4"}),
        400,
    );
    call(
        path,
        json!({"configuration":r#"{"plugins":{},"plugins":{}}"#}),
        400,
    );
    call(
        path,
        json!({"configuration":r#"{"plugins":{"pluginAdminEnabled":true}}"#}),
        501,
    );
    let saved = call(path, Value::Null, 200);
    assert_eq!(saved["configuration"], config);
    assert_eq!(saved["grafanaVersion"], "10.4");
}

#[test]
fn definition_group_applications() {
    let db = store::testing::db();
    let service = crate::load("elasticbeanstalk")
        .unwrap()
        .with_service_checks();
    let mut send = inventory_bytes(&db, service);
    let mut call = |body: &str, status| {
        let req = Request::post("/")
            .header("x-simulator-service", "elasticbeanstalk")
            .header("content-type", "application/x-www-form-urlencoded")
            .body(format!("Version=2010-12-01&Action={body}").into_bytes())
            .unwrap();
        String::from_utf8(send(req, status)).unwrap()
    };
    call("CreateApplication&ApplicationName=a%2Fb", 400);
    let created = call(
        "CreateApplication&ApplicationName=sample&Tags.member.1.Key=team&Tags.member.1.Value=demo",
        200,
    );
    assert!(
        created.contains("<ApplicationName>sample</ApplicationName>"),
        "{created}"
    );
    call(
        "UpdateApplication&ApplicationName=sample&Description=edited",
        200,
    );
    assert!(call("DescribeApplications", 200).contains("<Description>edited</Description>"));
    let tags = call(
        "ListTagsForResource&ResourceArn=arn:aws:elasticbeanstalk:us-east-1:000000000000:application/sample",
        200,
    );
    assert!(tags.contains("<Value>demo</Value>"), "{tags}");
    call(
        "CreateApplicationVersion&ApplicationName=sample&VersionLabel=v1&Process=true",
        400,
    );
    call(
        "CreateApplicationVersion&ApplicationName=sample&VersionLabel=v1&Process=false",
        200,
    );
    call("DescribeApplicationVersions", 400);
    assert!(
        call("DescribeApplicationVersions&ApplicationName=sample", 200)
            .contains("<VersionLabel>v1</VersionLabel>")
    );
    call(
        "DeleteApplication&ApplicationName=sample&TerminateEnvByForce=true",
        501,
    );
    call(
        "DeleteApplicationVersion&ApplicationName=sample&VersionLabel=v1",
        200,
    );
    assert!(
        !call("DescribeApplicationVersions&ApplicationName=sample", 200).contains("<VersionLabel>")
    );
    call("DeleteApplication&ApplicationName=sample", 200);
    assert!(!call("DescribeApplications", 200).contains("<ApplicationName>"));
}

#[test]
fn owned_catalog_package_metadata() {
    let service = crate::load("codeartifact").unwrap().with_service_checks();
    assert_eq!(crate::describe::advertised(&service).0.len(), 17);
    let db = store::testing::db();
    let mut call = metadata_http(&db, "codeartifact", "codeartifact");
    call("POST", "/v1/domain?domain=demo", json!({}), 200);
    let repo = call(
        "POST",
        "/v1/repository?domain=demo&repository=docs",
        json!({}),
        200,
    );
    let arn = repo["repository"]["arn"].as_str().unwrap();
    let base = "domain=demo&repository=docs";
    call(
        "POST",
        &format!("/v1/packages?{base}&domain-owner=111111111111"),
        Value::Null,
        400,
    );
    let pkg = format!("{base}&format=generic&namespace=team&package=item");
    let version = format!("{pkg}&version=1");
    assert_eq!(
        call("POST", &format!("/v1/packages?{base}"), Value::Null, 200)["packages"],
        json!([])
    );
    db.execute("INSERT INTO aws_codeartifact_packages VALUES(1,?,'us-east-1','demo','generic','team','item')",[arn]).unwrap();
    db.execute("INSERT INTO aws_codeartifact_versions VALUES(1,1,'1','r1',1000,'Archived'),(2,1,'2','r2',2000,'Published')",[]).unwrap();
    db.execute("INSERT INTO aws_codeartifact_assets VALUES(1,1,'us-east-1','empty',0,'a','b','c','d',zeroblob(0))",[]).unwrap();
    let list = call(
        "POST",
        &format!("/v1/packages?{base}&namespace=te&package-prefix=it"),
        Value::Null,
        200,
    );
    assert_eq!(list["packages"][0]["package"], "item");
    assert_eq!(
        call("GET", &format!("/v1/package?{pkg}"), Value::Null, 200)["package"]["name"],
        "item"
    );
    let rows = call(
        "POST",
        &format!("/v1/package/versions?{pkg}"),
        Value::Null,
        200,
    );
    assert_eq!(rows["versions"][0]["version"], "2");
    assert_eq!(rows["versions"][1]["status"], "Archived");
    call(
        "POST",
        &format!("/v1/package/versions?{pkg}&max-results=1"),
        Value::Null,
        501,
    );
    call(
        "POST",
        &format!("/v1/package/versions?{pkg}&status=Deleted"),
        Value::Null,
        400,
    );
    let info = call(
        "GET",
        &format!("/v1/package/version?{version}"),
        Value::Null,
        200,
    );
    assert_eq!(info["packageVersion"]["revision"], "r1");
    assert_eq!(info["packageVersion"]["publishedTime"].as_f64(), Some(1.0));
    let assets = call(
        "POST",
        &format!("/v1/package/version/assets?{version}"),
        Value::Null,
        200,
    );
    assert_eq!(assets["assets"][0]["name"], "empty");
    assert_eq!(assets["assets"][0]["hashes"]["SHA-256"], "c");
    assert!(assets["assets"][0].get("body").is_none());
    call(
        "GET",
        "/v1/package?domain=demo&repository=other&format=generic&namespace=team&package=item",
        Value::Null,
        404,
    );
    call(
        "GET",
        "/v1/package?domain=demo&repository=docs&format=generic&package=item",
        Value::Null,
        400,
    );
}

#[test]
fn owned_catalog_private_asset_revisions() {
    let db = store::testing::db();
    let service = crate::load("datazone").unwrap().with_service_checks();
    assert_eq!(crate::describe::advertised(&service).0.len(), 20);
    let mut call = metadata_http(&db, "datazone", "datazone");
    let domain = "dzd_12345678901234";
    seed(
        &db,
        "datazone",
        "domain",
        domain,
        1,
        json!({"name":"docs","id":domain,"status":"AVAILABLE"}),
    );
    let base = format!("/v2/domains/{domain}");
    let project = call(
        "POST",
        &format!("{base}/projects"),
        json!({"name":"ordinary"}),
        201,
    );
    let owner = &project["id"];
    let types = format!("{base}/asset-types");
    let ty = format!("{types}/Example");
    let create = json!({"name":"Example","owningProjectIdentifier":owner,"formsInput":{}});
    let made = call("POST", &types, create.clone(), 201);
    assert_eq!(made["owningProjectId"], *owner);
    assert_eq!(made["revision"], "1");
    call("POST", &types, create, 409);
    assert_eq!(call("GET", &ty, Value::Null, 200)["name"], "Example");
    call("GET", &format!("{ty}?revision=2"), Value::Null, 404);
    let assets = format!("{base}/assets");
    let made = call(
        "POST",
        &assets,
        json!({"name":"First","typeIdentifier":"Example","owningProjectIdentifier":owner}),
        201,
    );
    let asset = format!("{assets}/{}", made["id"].as_str().unwrap());
    assert_eq!(made["revision"], "1");
    call("DELETE", &ty, Value::Null, 409);
    let revisions = format!("{asset}/revisions");
    let revised = call(
        "POST",
        &revisions,
        json!({"name":"Second","description":"local"}),
        200,
    );
    assert_eq!(revised["revision"], "2");
    assert_eq!(
        call("GET", &format!("{asset}?revision=1"), Value::Null, 200)["name"],
        "First"
    );
    assert_eq!(call("GET", &asset, Value::Null, 200)["name"], "Second");
    assert_eq!(
        call("GET", &revisions, Value::Null, 200)["items"][1]["revision"],
        "2"
    );
    call(
        "GET",
        &format!("{revisions}?maxResults=1"),
        Value::Null,
        501,
    );
    for i in 3..=32 {
        assert_eq!(
            call(
                "POST",
                &revisions,
                json!({"name":format!("revision{i}")}),
                200
            )["revision"],
            i.to_string()
        );
    }
    call("POST", &revisions, json!({"name":"extra"}), 409);
    assert_eq!(call("GET", &asset, Value::Null, 200)["revision"], "32");
    call("DELETE", &asset, Value::Null, 204);
    call("GET", &asset, Value::Null, 404);
    call("DELETE", &ty, Value::Null, 204);
    call("GET", &ty, Value::Null, 404);
}

#[test]
fn owned_catalog_asset_scope() {
    let db = store::testing::db();
    let domain = "dzd_12345678901234";
    let arn = seed(
        &db,
        "datazone",
        "domain",
        domain,
        1,
        json!({"name":"docs","id":domain,"status":"AVAILABLE"}),
    );
    let project = "12345678901234";
    let project_arn = format!("{arn}/project/{project}");
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(
        &tx,
        &Row {
            service: "datazone".into(),
            region: "us-east-1".into(),
            kind: "project".into(),
            parent: domain.into(),
            id: project.into(),
            name: "other".into(),
            arn: project_arn.clone(),
            seq: 2,
            document: crate::attach::document(
                &json!({"createdBy":"another","id":project,"domainId":domain}),
            )
            .unwrap(),
            ..Row::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
    db.execute(
        "INSERT INTO aws_datazone_asset_types VALUES(?,'Other',?,'',0,'another',1)",
        [&arn, &project_arn],
    )
    .unwrap();
    let mut call = metadata_http(&db, "datazone", "datazone");
    let base = format!("/v2/domains/{domain}");
    call(
        "GET",
        &format!("{base}/asset-types/Other"),
        Value::Null,
        403,
    );
    call(
        "DELETE",
        &format!("{base}/asset-types/Other"),
        Value::Null,
        403,
    );
    call(
        "POST",
        &format!("{base}/assets"),
        json!({"name":"First","typeIdentifier":"Other","owningProjectIdentifier":project}),
        403,
    );
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_datazone_assets", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_datazone_asset_types", [], |r| r
            .get::<_, i64>(
            0
        ))
        .unwrap(),
        1
    );
}

#[test]
fn developer_metadata_custom_configs() {
    let db = store::testing::db();
    let service = crate::load("codedeploy").unwrap().with_service_checks();
    let mut call = inventory_dispatch(&db, service, "CodeDeploy_20141006");
    let app = call(
        "CreateApplication",
        json!({"applicationName":"sample","tags":[{"Key":"stage","Value":"one"}]}),
        200,
    );
    assert!(app["applicationId"].is_string());
    let arn = "arn:aws:codedeploy:us-east-1:000000000000:application:sample";
    call(
        "TagResource",
        json!({"ResourceArn":arn,"Tags":[{"Key":"stage","Value":"two"}]}),
        200,
    );
    call(
        "TagResource",
        json!({"ResourceArn":arn,"Tags":[{"Key":"stage","Value":"old"},{"Key":"stage","Value":"new"}]}),
        400,
    );
    assert_eq!(
        store::read::find_arn(&db, "codedeploy", arn).unwrap().tags["stage"],
        "two"
    );
    call(
        "CreateApplication",
        json!({"applicationName":"other","computePlatform":"Lambda"}),
        501,
    );
    let legacy = "arn:aws:codedeploy:us-east-1:000000000000:deploymentconfig:legacy";
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(
        &tx,
        &Row {
            service: "codedeploy".into(),
            region: "us-east-1".into(),
            kind: "deploymentConfig".into(),
            name: "legacy".into(),
            id: "fixture".into(),
            arn: legacy.into(),
            seq: 99,
            document: crate::attach::document(
                &json!({"deploymentConfigName":"legacy","computePlatform":"Lambda"}),
            )
            .unwrap(),
            ..Row::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
    call(
        "TagResource",
        json!({"ResourceArn":legacy,"Tags":[{"Key":"stage","Value":"demo"}]}),
        501,
    );
    for op in ["GetDeploymentConfig", "DeleteDeploymentConfig"] {
        call(op, json!({"deploymentConfigName":"legacy"}), 501);
    }
    assert!(
        store::read::find_arn(&db, "codedeploy", legacy)
            .unwrap()
            .tags
            .is_empty()
    );
    let key = json!({"deploymentConfigName":"ordinary"});
    call("CreateDeploymentConfig", key.clone(), 400);
    call(
        "GetDeploymentConfig",
        json!({"deploymentConfigName":"CodeDeployDefault.AllAtOnce"}),
        400,
    );
    let made = call(
        "CreateDeploymentConfig",
        json!({"deploymentConfigName":"ordinary","minimumHealthyHosts":{"type":"HOST_COUNT","value":1}}),
        200,
    );
    let info = call("GetDeploymentConfig", key.clone(), 200);
    let config = &info["deploymentConfigInfo"];
    assert!(made["deploymentConfigId"].is_string());
    assert_eq!(config["deploymentConfigId"], made["deploymentConfigId"]);
    assert_eq!(config["computePlatform"], "Server");
    assert_eq!(config["minimumHealthyHosts"]["value"], 1);
    call("DeleteDeploymentConfig", key.clone(), 200);
    call("GetDeploymentConfig", key, 400);
}

#[test]
fn developer_metadata_association_tags() {
    let db = store::testing::db();
    let model = "codeguru-reviewer";
    let arn = seed(
        &db,
        model,
        "association",
        "11111111-1111-4111-8111-111111111111",
        1,
        json!({"Name":"fixture","State":"Associated","ProviderType":"CodeCommit"}),
    );
    let path = format!("/tags/{arn}");
    let mut call = metadata_http(&db, model, model);
    call("POST", &path, json!({"Tags":{"stage":"demo"}}), 200);
    assert_eq!(
        call("GET", &path, Value::Null, 200)["Tags"],
        json!({"team":"blue","stage":"demo"})
    );
    call("DELETE", &format!("{path}?tagKeys=stage"), Value::Null, 200);
    assert_eq!(
        call("GET", &path, Value::Null, 200)["Tags"],
        json!({"team":"blue"})
    );
    call(
        "GET",
        &path.replace("us-east-1", "us-west-2"),
        Value::Null,
        404,
    );
    let tags: serde_json::Map<String, Value> =
        (0..50).map(|i| (format!("key{i}"), json!("x"))).collect();
    call("POST", &path, json!({"Tags":tags}), 400);
    assert_eq!(
        call("GET", &path, Value::Null, 200)["Tags"],
        json!({"team":"blue"})
    );
}

#[test]
fn developer_metadata_branch_references() {
    let db = store::testing::db();
    let service = crate::load("codecommit").unwrap().with_service_checks();
    let mut call = inventory_dispatch(&db, service, "CodeCommit_20150413");
    let repo = json!({"repositoryName":"sample"});
    call("ListBranches", repo.clone(), 400);
    let made = call("CreateRepository", repo.clone(), 200);
    let arn = made["repositoryMetadata"]["Arn"].as_str().unwrap();
    assert_eq!(
        call("ListBranches", repo.clone(), 200)["branches"],
        json!([])
    );
    // An empty placeholder satisfies the schema FK. No object is read.
    let tip = "1234567890123456789012345678901234567890";
    db.execute("INSERT INTO aws_codecommit_objects(repository,oid,kind,body) VALUES(?,?,'commit',zeroblob(0))",[arn,tip]).unwrap();
    let seed_ref = |name: &str| {
        db.execute(
            "INSERT INTO aws_codecommit_branches(repository,name,tip) VALUES(?,?,?)",
            [arn, name, tip],
        )
        .unwrap()
    };
    seed_ref("stable");
    seed_ref("demo/one");
    assert_eq!(
        call("ListBranches", repo.clone(), 200)["branches"],
        json!(["stable", "demo/one"])
    );
    let query = |name: &str| json!({"repositoryName":"sample","branchName":name});
    assert_eq!(
        call("GetBranch", query("demo/one"), 200)["branch"],
        json!({"branchName":"demo/one","commitId":tip})
    );
    call("GetBranch", query("missing"), 400);
    call("GetBranch", query("HEAD"), 400);
    for i in 0..9 {
        seed_ref(&format!("test-{i}"));
    }
    call("ListBranches", repo, 501);
}

#[test]
fn developer_metadata_registration() {
    for (model, active) in [
        ("codedeploy", 11),
        ("codeguru-reviewer", 5),
        ("codecommit", 10),
    ] {
        let service = crate::load(model).unwrap().with_service_checks();
        let (registered, missing) = crate::describe::advertised(&service);
        assert_eq!(
            registered.len(),
            active,
            "{model} {registered:?} {missing:?}"
        );
    }
}

#[test]
fn inert_development_facets() {
    let db = store::testing::db();
    let model = "clouddirectory";
    let arn = "arn:aws:clouddirectory:us-east-1:000000000000:schema/development/local";
    let service = crate::load(model).unwrap().with_service_checks();
    for op in ["PublishSchema", "CreateDirectory", "CreateObject"] {
        assert!(!supported(&service, op));
    }
    let mut dispatch = fixture(model, &db);
    let schema = dispatch(
        Request::put("/amazonclouddirectory/2017-01-11/schema/create")
            .header("x-simulator-service", model)
            .header("content-type", "application/json")
            .body(json!({"Name":"local"}).to_string().into_bytes())
            .unwrap(),
        200,
    );
    assert_eq!(schema["SchemaArn"], arn);
    let mut send = |method: &str, path: &str, v: Value, status| {
        dispatch(
            Request::builder()
                .method(method)
                .uri(format!("/amazonclouddirectory/2017-01-11/facet{path}"))
                .header("x-simulator-service", model)
                .header("x-amz-data-partition", arn)
                .header("content-type", "application/json")
                .body(v.to_string().into_bytes())
                .unwrap(),
            status,
        )
    };
    let attr = |n: &str| json!({"Name":n,"AttributeDefinition":{"Type":"STRING"}});
    let name = json!({"Name":"Item"});
    send(
        "PUT",
        "/create",
        json!({"Name":"Duplicate","Attributes":[attr("Title"),attr("Title")]}),
        400,
    );
    send(
        "PUT",
        "/create",
        json!({"Name":"Unsupported","Attributes":[{"Name":"Title","AttributeDefinition":{"Type":"STRING","DefaultValue":{"StringValue":"default"}}}]}),
        501,
    );
    send(
        "PUT",
        "/create",
        json!({"Name":"Item","ObjectType":"NODE","Attributes":[attr("Title"),attr("Code")]}),
        200,
    );
    assert_eq!(
        send("POST", "", name.clone(), 200)["Facet"],
        json!({"Name":"Item","ObjectType":"NODE"})
    );
    assert_eq!(
        send("POST", "/list", json!({}), 200)["FacetNames"],
        json!(["Item"])
    );
    let first = send(
        "POST",
        "/attributes",
        json!({"Name":"Item","MaxResults":1}),
        200,
    );
    assert_eq!(first["Attributes"], json!([attr("Title")]));
    let next = json!({"Name":"Item","NextToken":first["NextToken"]});
    assert_eq!(
        send("POST", "/attributes", next.clone(), 200)["Attributes"],
        json!([attr("Code")])
    );
    send(
        "PUT",
        "",
        json!({"Name":"Item","AttributeUpdates":[{"Action":"DELETE","Attribute":{"Name":"Code"}},{"Action":"CREATE_OR_UPDATE","Attribute":attr("Label")}]}),
        200,
    );
    send("POST", "/attributes", next, 400);
    send(
        "PUT",
        "",
        json!({"Name":"Item","AttributeUpdates":[{"Action":"DELETE","Attribute":{"Name":"Missing"}}]}),
        400,
    );
    assert_eq!(
        send("POST", "/attributes", name.clone(), 200)["Attributes"],
        json!([attr("Title"), attr("Label")])
    );
    send("PUT", "/delete", name, 200);
    assert_eq!(
        send("POST", "/list", json!({}), 200)["FacetNames"],
        json!([])
    );
}

#[test]
fn inert_configured_table() {
    let db = store::testing::db();
    let service = crate::load("cleanrooms").unwrap().with_service_checks();
    for op in [
        "CreateConfiguredTableAnalysisRule",
        "CreateConfiguredTableAssociation",
        "StartProtectedQuery",
    ] {
        assert!(!supported(&service, op));
    }
    let mut dispatch = inventory_http(&db, service);
    let mut send = |method: &str, path: &str, v: Value, status| {
        dispatch(
            Request::builder()
                .method(method)
                .uri(path)
                .header("x-simulator-service", "cleanrooms")
                .header("content-type", "application/json")
                .body(if v.is_null() {
                    vec![]
                } else {
                    v.to_string().into_bytes()
                })
                .unwrap(),
            status,
        )
    };
    let path = "/configuredTables";
    let reference =
        json!({"athena":{"databaseName":"demo","tableName":"items","workGroup":"local"}});
    let cols: Vec<_> = (0..101).map(|n| format!("col{n}")).collect();
    send(
        "POST",
        path,
        json!({"name":"items","tableReference":reference,"allowedColumns":cols,"analysisMethod":"DIRECT_QUERY"}),
        402,
    );
    let created = send(
        "POST",
        path,
        json!({"name":"items","tableReference":reference,"allowedColumns":["label"],"analysisMethod":"DIRECT_QUERY"}),
        200,
    );
    let id = created["configuredTable"]["id"].as_str().unwrap();
    let item = format!("{path}/{id}");
    assert_eq!(
        send("GET", &item, Value::Null, 200)["configuredTable"]["tableReference"],
        reference
    );
    send("PATCH", &item, json!({"allowedColumns":["extra"]}), 501);
    send("PATCH", &item, json!({"name":"   "}), 400);
    assert_eq!(
        send(
            "PATCH",
            &item,
            json!({"name":"catalog","description":"stored"}),
            200
        )["configuredTable"]["name"],
        "catalog"
    );
    assert_eq!(
        send("GET", path, Value::Null, 200)["configuredTableSummaries"][0]["name"],
        "catalog"
    );
    db.execute("INSERT INTO aws_catalog_resources VALUES('cleanrooms','us-east-1','configuredTableAssociation','local','sample','sample','arn:aws:cleanrooms:us-east-1:000000000000:membership/local/configuredtableassociation/sample',?,'{}',100,1)",[json!({"configuredTableId":id,"membershipId":"local"}).to_string()]).unwrap();
    send("DELETE", &item, Value::Null, 409);
    assert_eq!(
        send("GET", &item, Value::Null, 200)["configuredTable"]["allowedColumns"],
        json!(["label"])
    );
    db.execute("DELETE FROM aws_catalog_resources WHERE service='cleanrooms' AND kind='configuredTableAssociation' AND id='sample'",[]).unwrap();
    assert_eq!(send("DELETE", &item, Value::Null, 204), json!({}));
    assert_eq!(
        send("GET", path, Value::Null, 200)["configuredTableSummaries"],
        json!([])
    );
}

fn metadata_call(service: &str, method: &str, path: &str, body: Value) -> Request<Vec<u8>> {
    Request::builder()
        .method(method)
        .uri(path)
        .header("x-simulator-service", service)
        .header("content-type", "application/json")
        .body(if body.is_null() {
            vec![]
        } else {
            body.to_string().into_bytes()
        })
        .unwrap()
}

#[test]
fn scoped_appsync_sources() {
    let db = store::testing::db();
    let api = "abcdefghijklmnopqrstuvwxyz";
    let arn = seed(
        &db,
        "appsync",
        "graphqlApi",
        api,
        10,
        json!({"apiType":"GRAPHQL","name":"local"}),
    );
    let path = format!("/v1/apis/{api}/datasources");
    let item = format!("{path}/sample");
    let mut dispatch = fixture("appsync", &db);
    let mut send = |method: &str, path: &str, v: Value, status| {
        dispatch(metadata_call("appsync", method, path, v), status)
    };
    let source = json!({"name":"sample","type":"NONE","description":"before"});
    assert_eq!(
        send("POST", &path, source.clone(), 200)["dataSource"]["dataSourceArn"],
        format!("{arn}/datasources/sample")
    );
    assert_eq!(
        send("GET", &item, Value::Null, 200)["dataSource"]["description"],
        "before"
    );
    send("POST", &item, json!({"type":"HTTP"}), 501);
    send(
        "POST",
        &item,
        json!({"type":"NONE","description":"a\0b"}),
        400,
    );
    assert_eq!(
        send("GET", &item, Value::Null, 200)["dataSource"]["description"],
        "before"
    );
    send(
        "POST",
        &item,
        json!({"type":"NONE","description":"after"}),
        200,
    );
    assert_eq!(
        send("GET", &path, Value::Null, 200)["dataSources"][0]["description"],
        "after"
    );
    send("DELETE", &item, Value::Null, 200);
    assert_eq!(
        send("GET", &path, Value::Null, 200)["dataSources"],
        json!([])
    );
    send("POST", &path, source, 200);
    db.execute("INSERT INTO aws_appsync_resolvers(api,type_name,field_name,data_source,document) VALUES(?,'Query','field','sample','{}')",[arn]).unwrap();
    send("DELETE", &item, Value::Null, 400);
    send("POST", &item, json!({"type":"NONE"}), 501);
    assert_eq!(
        send("GET", &item, Value::Null, 200)["dataSource"]["description"],
        "before"
    );
}

#[test]
fn scoped_opensearch_mapping() {
    let db = store::testing::db();
    db.execute("INSERT INTO aws_catalog_resources VALUES('opensearch','us-east-1','domain','','demo','demo','arn:aws:es:us-east-1:000000000000:domain/demo',?,'{}',55,1)",[json!({"EngineVersion":"OpenSearch_2.17"}).to_string()]).unwrap();
    let path = "/2021-01-01/opensearch/domain/demo/index";
    let item = format!("{path}/sample");
    let mut dispatch = fixture("opensearch", &db);
    let mut send = |method: &str, path: &str, v: Value, status| {
        dispatch(metadata_call("es", method, path, v), status)
    };
    let schema = json!({"mappings":{"dynamic":"strict","properties":{"title":{"type":"text"}}}});
    assert_eq!(
        send(
            "POST",
            path,
            json!({"IndexName":"sample","IndexSchema":schema}),
            200
        )["Status"],
        "CREATED"
    );
    assert_eq!(send("GET", &item, Value::Null, 200)["IndexSchema"], schema);
    let patch =
        |key: &str| json!({"IndexSchema":{"mappings":{"properties":{(key):{"type":"keyword"}}}}});
    assert_eq!(send("PUT", &item, patch("label"), 200)["Status"], "UPDATED");
    send("PUT", &item, patch("title"), 400);
    let extra: std::collections::BTreeMap<_, _> = (0..15)
        .map(|i| (format!("field{i}"), json!({"type":"keyword"})))
        .collect();
    send(
        "PUT",
        &item,
        json!({"IndexSchema":{"mappings":{"properties":extra}}}),
        400,
    );
    send("PUT", &item, json!({"IndexSchema":{"settings":{}}}), 400);
    let got = send("GET", &item, Value::Null, 200);
    assert_eq!(
        got["IndexSchema"]["mappings"],
        json!({"dynamic":"strict","properties":{"title":{"type":"text"},"label":{"type":"keyword"}}})
    );
    db.execute(
        "UPDATE aws_catalog_resources SET seq=56 WHERE service='opensearch'",
        [],
    )
    .unwrap();
    // The OpenSearch model maps ResourceNotFoundException to HTTP 409.
    assert_eq!(
        send("GET", &item, Value::Null, 409)["message"],
        "The index sample does not exist in domain demo."
    );
    assert!(!supported(
        &crate::load("opensearch").unwrap().with_service_checks(),
        "DeleteIndex"
    ));
}

#[test]
fn scoped_opensearch_syntax_before_missing_domain() {
    let db = store::testing::db();
    let path = "/2021-01-01/opensearch/domain/demo/index";
    let item = format!("{path}/sample");
    let mut dispatch = fixture("opensearch", &db);
    let mut send = |method: &str, path: &str, v: Value, status| {
        dispatch(metadata_call("es", method, path, v), status)
    };
    for (schema, message) in [
        (
            json!({"settings":{}}),
            "Index settings are not supported by the simulator: no shard, replica or analysis setting has an effect.",
        ),
        (
            json!({"extra":{}}),
            r#"Index member "extra" is not supported by the simulator; only mappings is."#,
        ),
        (
            json!({"mappings":{"dynamic":true}}),
            r#"mappings.dynamic is accepted only as "strict": dynamic mapping is not implemented and every index refuses unmapped fields."#,
        ),
        (
            json!({"mappings":{"properties":{"a.b":{}}}}),
            r#"Field name "a.b" is not supported: the simulator serves top-level fields named by 1 to 64 letters, digits, _ and -, beginning with a letter or digit."#,
        ),
        (
            json!({"mappings":{"properties":{"count":{"type":"long"}}}}),
            "Field count must have type text or keyword; other field types are not supported by the simulator.",
        ),
        (
            json!({"mappings":{"properties":{"title":{"analyzer":"basic"}}}}),
            r#"Field title parameter "analyzer" is not supported by the simulator; only type is."#,
        ),
    ] {
        assert_eq!(
            send(
                "POST",
                path,
                json!({"IndexName":"sample","IndexSchema":schema}),
                400
            )["message"],
            message
        );
    }
    assert_eq!(
        send(
            "POST",
            path,
            json!({"IndexName":"Bad","IndexSchema":{}}),
            400
        )["message"],
        r#"IndexName must be 1 to 255 bytes of UTF-8, lowercase, not . or .., not begin with _ or -, and contain no space, control character or any of , : " + / * \ | ? # > <."#
    );
    assert_eq!(
        send("PUT", &item, json!({"IndexSchema":{"settings":{}}}), 400)["message"],
        "Index settings cannot be updated; delete and recreate the index."
    );
    assert_eq!(
        send("PUT", &item, json!({"IndexSchema":{}}), 409)["message"],
        "The domain demo does not exist."
    );
    db.execute("INSERT INTO aws_catalog_resources VALUES('opensearch','us-east-1','domain','','demo','demo','arn:aws:es:us-east-1:000000000000:domain/demo',?,'{}',55,1)",[json!({"EngineVersion":"OpenSearch_0.0"}).to_string()]).unwrap();
    assert_eq!(
        send("GET", &item, Value::Null, 400)["message"],
        "The domain demo was stored with an engine version the simulator does not serve; indexes and the endpoint are not available for it."
    );
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_opensearch_indexes", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}
