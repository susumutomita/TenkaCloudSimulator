use super::*;

fn rest<'a>(
    db: &'a Connection,
    model: &str,
) -> impl FnMut(&str, Option<Value>, u16) -> Value + use<'a> {
    let service = crate::load(model).unwrap().with_service_checks();
    let name = service.model().metadata.endpoint_prefix.clone();
    let mut send = inventory_http(db, service);
    move |path, body, status| {
        let req = if body.is_some() {
            Request::post(path)
        } else {
            Request::get(path)
        };
        let req = req
            .header("x-simulator-service", &name)
            .header("content-type", "application/json")
            .body(body.map_or_else(Vec::new, |v| v.to_string().into_bytes()))
            .unwrap();
        send(req, status)
    }
}

#[test]
fn graph_headers_use_the_clock_and_filter_snapshot_pages() {
    let db = store::testing::db();
    let mut get = rest(&db, "neptune-graph");
    for (n, when) in [(1, -2000), (2, -1999)] {
        db.execute("INSERT INTO aws_ng_graphs(region,id,seq,name,status,changed_ms,memory,public,replicas,dimension,protection,tags,created_ms,data)
            VALUES('us-east-1',?, ?,?,'CREATING',?,32,0,1,10,1,'{}',-2000,'{}')",
            rusqlite::params![format!("g-{n:010}"),n,format!("demo{n}"),when]).unwrap();
        db.execute("INSERT INTO aws_ng_snapshots(region,id,seq,name,source_graph,status,changed_ms,memory,tags,created_ms,data)
            VALUES('us-east-1',?,?,?,?,'CREATING',?,32,'{}',-2000,'{}')",
            rusqlite::params![format!("gs-{n:010}"),n,format!("snap{n}"),format!("g-{n:010}"),when]).unwrap();
    }
    let detail = get("/graphs/g-0000000001", None, 200);
    assert_eq!(detail["status"], "AVAILABLE");
    assert_eq!(detail["vectorSearchConfiguration"]["dimension"], 10);
    assert!(detail.get("data").is_none());
    let first = get("/graphs?maxResults=1", None, 200);
    assert_eq!(first["graphs"][0]["name"], "demo1");
    let token = first["nextToken"].as_str().unwrap();
    let next = get(&format!("/graphs?nextToken={token}"), None, 200);
    assert_eq!(next["graphs"][0]["status"], "CREATING");
    assert_eq!(
        get("/snapshots/gs-0000000001", None, 200)["status"],
        "AVAILABLE"
    );
    let filtered = get("/snapshots?graphIdentifier=g-0000000002", None, 200);
    assert_eq!(filtered["graphSnapshots"].as_array().unwrap().len(), 1);
    assert_eq!(filtered["graphSnapshots"][0]["name"], "snap2");
    get("/graphs/g-0000000009", None, 404);
    get(&format!("/snapshots?nextToken={token}"), None, 400);
}

#[test]
fn deployment_pages_filter_stored_summaries() {
    let db = store::testing::db();
    let mut post = rest(&db, "launch-wizard");
    for (i, workload, status) in [
        (1, "a", "FAILED"),
        (2, "b", "FAILED"),
        (3, "a", "DELETED"),
        (4, "a", "FAILED"),
    ] {
        db.execute("INSERT INTO aws_lw_deployments(region,id,name,workload,pattern,specifications,tags,status,created_ms)
            VALUES('us-east-1',?,?,?,'demo','{}','{}',?,1000)",rusqlite::params![format!("item-{i}"),format!("test-{i}"),workload,status]).unwrap();
    }
    let filters = json!([{"name":"WORKLOAD_NAME","values":["a"]},{"name":"DEPLOYMENT_STATUS","values":["FAILED"]}]);
    let page = post(
        "/listDeployments",
        Some(json!({"maxResults":1,"filters":filters})),
        200,
    );
    assert_eq!(page["deployments"][0]["id"], "item-1");
    let token = page["nextToken"].as_str().unwrap();
    let last = post(
        "/listDeployments",
        Some(json!({"filters":filters,"nextToken":token})),
        200,
    );
    assert_eq!(last["deployments"].as_array().unwrap().len(), 1);
    assert_eq!(last["deployments"][0]["name"], "test-4");
    assert!(last["deployments"][0].get("specifications").is_none());
    post("/listDeployments", Some(json!({"nextToken":token})), 400);
    post("/listDeployments", Some(json!({"filters":[{}]})), 400);
}

#[test]
fn pipeline_ids_page_without_reading_runs() {
    let db = store::testing::db();
    let service = crate::load("datapipeline").unwrap().with_service_checks();
    assert!(!supported(&service, "DescribePipelines"));
    let mut send = inventory_dispatch(&db, service, "DataPipeline");
    for i in 0..27 {
        let region = if i == 0 { "us-west-2" } else { "us-east-1" };
        db.execute("INSERT INTO aws_dp_pipelines(region,id,name,unique_id,created_ms) VALUES(?,?,?,'sample',0)",
            rusqlite::params![region,format!("df-{i:019}"),format!("pipeline-{i}")]).unwrap();
    }
    let first = send("ListPipelines", json!({}), 200);
    assert_eq!(first["pipelineIdList"].as_array().unwrap().len(), 25);
    assert_eq!(first["hasMoreResults"], true);
    let next = send("ListPipelines", json!({"marker":first["marker"]}), 200);
    assert_eq!(next["pipelineIdList"][0]["name"], "pipeline-26");
    assert_eq!(next["hasMoreResults"], false);
    assert!(next.get("marker").is_none());
    send("ListPipelines", json!({"marker":"invalid"}), 400);
}

#[test]
fn collections_distinguish_no_key_from_a_key_without_values() {
    let db = store::testing::db();
    let mut get = rest(&db, "devops-guru");
    let path = "/resource-collections/AWS_TAGS";
    assert_eq!(
        get(path, None, 200)["ResourceCollection"]["Tags"],
        json!([])
    );
    db.execute(
        "INSERT INTO aws_devopsguru_tag_key VALUES('us-east-1','team')",
        [],
    )
    .unwrap();
    assert_eq!(
        get(path, None, 200)["ResourceCollection"]["Tags"],
        json!([{"AppBoundaryKey":"team","TagValues":[]}])
    );
    for i in 0..501 {
        db.execute(
            "INSERT INTO aws_devopsguru_stacks(region,name) VALUES('us-east-1',?)",
            [format!("stack-{i}")],
        )
        .unwrap();
    }
    let stacks = "/resource-collections/AWS_CLOUD_FORMATION";
    let first = get(stacks, None, 200);
    let token = first["NextToken"].as_str().unwrap();
    let next = get(&format!("{stacks}?NextToken={token}"), None, 200);
    assert_eq!(
        next["ResourceCollection"]["CloudFormation"]["StackNames"],
        json!(["stack-500"])
    );
    get(&format!("{path}?NextToken={token}"), None, 400);
    get("/resource-collections/AWS_SERVICE", None, 400);
}

#[test]
fn index_field_metadata_distinguishes_pending_and_deployed_options() {
    let db = store::testing::db();
    let service = crate::load("cloudsearch").unwrap().with_service_checks();
    assert!(!supported(&service, "IndexDocuments"));
    let mut send = inventory_bytes(&db, service);
    let tx = db.unchecked_transaction().unwrap();
    let domain = Row {
        service: "cloudsearch".into(),
        region: "us-east-1".into(),
        kind: "domain".into(),
        name: "movies".into(),
        id: "movies".into(),
        arn: "arn:aws:cloudsearch:us-east-1:000000000000:domain/movies".into(),
        seq: write::next_seq(&tx).unwrap(),
        generation: 1,
        ..Row::default()
    };
    write::insert_row(&tx, &domain).unwrap();
    for (name, new) in [("title", true), ("author", false)] {
        let field = json!({"IndexFieldName":name,"IndexFieldType":"text"}).to_string();
        tx.execute(
            "INSERT INTO aws_cloudsearch_fields VALUES('us-east-1',?,?,?,?,0,1000,2)",
            rusqlite::params![
                domain.seq,
                name,
                new.then_some(&field),
                (!new).then_some(&field)
            ],
        )
        .unwrap();
    }
    tx.commit().unwrap();
    let mut call = |query: &str, status| {
        let req = Request::post("/")
            .header("x-simulator-service", "cloudsearch")
            .header("content-type", "application/x-www-form-urlencoded")
            .body(
                format!("Action=DescribeIndexFields&Version=2013-01-01&DomainName={query}")
                    .into_bytes(),
            )
            .unwrap();
        String::from_utf8(send(req, status)).unwrap()
    };
    let pending = call("movies&FieldNames.member.1=author", 200);
    assert!(pending.contains("<PendingDeletion>true</PendingDeletion>"));
    assert!(pending.contains("<State>RequiresIndexDocuments</State>"));
    assert!(!pending.contains("<IndexFieldName>title</IndexFieldName>"));
    let active = call("movies&Deployed=true", 200);
    assert!(active.contains("<IndexFieldName>author</IndexFieldName>"));
    assert!(active.contains("<State>Active</State>"));
    assert!(!active.contains("<IndexFieldName>title</IndexFieldName>"));
    assert!(call("missing", 409).contains("<Code>ResourceNotFound</Code>"));
}

#[test]
fn trail_metadata_checks_names_and_organization_before_storage() {
    let db = store::testing::db();
    let service = crate::load("cloudtrail").unwrap().with_service_checks();
    assert!(!supported(&service, "StartLogging"));
    assert!(!supported(&service, "StopLogging"));
    let mut send = inventory_dispatch(
        &db,
        service,
        "com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101",
    );
    for name in ["ab", "a.-b", "abc_", "-abc", "192.0.2.1", &"a".repeat(129)] {
        let err = send(
            "CreateTrail",
            json!({"Name":name,"S3BucketName":"sample-bucket"}),
            400,
        );
        assert_eq!(err["__type"], "InvalidTrailNameException");
    }
    let name = "sample.a_b-c";
    let input = json!({"Name":name,"S3BucketName":"sample-bucket"});
    let mut org = input.clone();
    org["IsOrganizationTrail"] = json!(true);
    assert_eq!(
        send("CreateTrail", org.clone(), 400)["__type"],
        "OrganizationsNotInUseException"
    );
    let created = send("CreateTrail", input.clone(), 200);
    assert_eq!(created["Name"], name);
    send("CreateTrail", input, 400);
    assert_eq!(
        send("UpdateTrail", org, 400)["__type"],
        "OrganizationsNotInUseException"
    );
    send(
        "UpdateTrail",
        json!({"Name":name,"S3KeyPrefix":"sample"}),
        200,
    );
    let trail = send("GetTrail", json!({"Name":name}), 200);
    assert_eq!(trail["Trail"]["S3KeyPrefix"], "sample");
    assert_eq!(trail["Trail"]["S3BucketName"], "sample-bucket");
    assert_eq!(
        send("ListTrails", json!({}), 200)["Trails"]
            .as_array()
            .unwrap()
            .len(),
        1
    );
    assert_eq!(
        send("DescribeTrails", json!({}), 200)["trailList"][0]["TrailARN"],
        created["TrailARN"]
    );
}

#[test]
fn stream_metadata_checks_capacity_and_resolves_arn() {
    let db = store::testing::db();
    let service = crate::load("kinesis").unwrap().with_service_checks();
    assert!(!supported(&service, "PutRecord"));
    let mut send = inventory_dispatch(&db, service, "Kinesis_20131202");
    let name = json!({"StreamName":"sample"});
    let mode = json!({"StreamMode":"ON_DEMAND"});
    for input in [
        name.clone(),
        json!({"StreamName":"sample","ShardCount":1,"StreamModeDetails":mode}),
    ] {
        assert_eq!(
            send("CreateStream", input, 400)["__type"],
            "InvalidArgumentException"
        );
    }
    send(
        "CreateStream",
        json!({"StreamName":"sample","ShardCount":2}),
        200,
    );
    let summary = send("DescribeStreamSummary", name.clone(), 200);
    let details = &summary["StreamDescriptionSummary"];
    assert_eq!(details["OpenShardCount"], 2);
    let arn = json!({"StreamARN":details["StreamARN"]});
    assert_eq!(send("DescribeStreamSummary", arn.clone(), 200), summary);
    for op in ["DescribeStreamSummary", "DeleteStream"] {
        assert_eq!(
            send(
                op,
                json!({"StreamARN":details["StreamARN"],"StreamName":"other"}),
                400
            )["__type"],
            "InvalidArgumentException"
        );
    }
    assert_eq!(
        send("ListStreams", json!({}), 200)["StreamNames"],
        json!(["sample"])
    );
    let resource = &details["StreamARN"];
    let list = json!({"ResourceARN":resource});
    send(
        "TagResource",
        json!({"ResourceARN":resource,"Tags":{"owner":"sample"}}),
        200,
    );
    assert_eq!(
        send("ListTagsForResource", list.clone(), 200)["Tags"],
        json!([{"Key":"owner","Value":"sample"}])
    );
    send(
        "UntagResource",
        json!({"ResourceARN":resource,"TagKeys":["owner"]}),
        200,
    );
    assert_eq!(send("ListTagsForResource", list, 200)["Tags"], json!([]));
    send("DeleteStream", arn, 200);
    send(
        "CreateStream",
        json!({"StreamName":"sample","StreamModeDetails":mode}),
        200,
    );
    assert_eq!(
        send("DescribeStreamSummary", name, 200)["StreamDescriptionSummary"]["StreamModeDetails"],
        mode
    );
}

#[test]
fn batch_service_environment_stores_disabled_capacity() {
    let db = store::testing::db();
    let mut send = rest(&db, "batch");
    let capacity = |n| json!([{"capacityUnit":"NUM_INSTANCES","maxCapacity":n}]);
    let create = |name| {
        Some(
            json!({"serviceEnvironmentName":name,"serviceEnvironmentType":"SAGEMAKER_TRAINING","state":"DISABLED","capacityLimits":capacity(1)}),
        )
    };
    send("/v1/createserviceenvironment", create("bad.name"), 400);
    send("/v1/createserviceenvironment", create("sample"), 200);
    send(
        "/v1/updateserviceenvironment",
        Some(json!({"serviceEnvironment":"sample","capacityLimits":capacity(2)})),
        200,
    );
    let result = send("/v1/describeserviceenvironments", Some(json!({})), 200);
    let row = &result["serviceEnvironments"][0];
    assert_eq!(row["state"], "DISABLED");
    assert_eq!(row["capacityLimits"], capacity(2));
    send(
        "/v1/deleteserviceenvironment",
        Some(json!({"serviceEnvironment":"sample"})),
        200,
    );
    assert_eq!(
        send("/v1/describeserviceenvironments", Some(json!({})), 200)["serviceEnvironments"],
        json!([])
    );
}

#[test]
fn wireless_profile_tags_reject_reserved_prefix_without_replacing_tags() {
    let arn = "arn:aws:iotwireless:us-east-1:000000000000:ServiceProfile/123";
    let db = record(
        "iotwireless",
        "serviceProfile",
        "123",
        arn,
        json!({"Id":"123","Arn":arn,"Name":"sample"}),
    );
    let service = crate::load("iotwireless").unwrap().with_service_checks();
    let mut send = inventory_bytes(&db, service);
    let path = format!("/tags?resourceArn={arn}");
    let req = |builder: http::request::Builder, body: Value| {
        builder
            .header("x-simulator-service", "iotwireless")
            .header("content-type", "application/json")
            .body(if body.is_null() {
                vec![]
            } else {
                body.to_string().into_bytes()
            })
            .unwrap()
    };
    let tags = json!({"Tags":[{"Key":"owner","Value":"sample"}]});
    send(req(Request::post(&path), tags.clone()), 204);
    let bad = json!({"Tags":[{"Key":"AwS:owner","Value":"bad"}]});
    let err = send(req(Request::post(&path), bad), 400);
    assert!(
        String::from_utf8_lossy(&err)
            .contains("Tag keys must not start with the reserved prefix aws:.")
    );
    let read = req(Request::get(&path), Value::Null);
    assert_eq!(
        serde_json::from_slice::<Value>(&send(read.clone(), 200)).unwrap(),
        tags
    );
    send(
        req(
            Request::delete(format!("{path}&tagKeys=owner")),
            Value::Null,
        ),
        204,
    );
    assert_eq!(
        serde_json::from_slice::<Value>(&send(read, 200)).unwrap(),
        json!({"Tags":[]})
    );
}

#[test]
fn batch_scheduling_policy_rejects_invalid_reservation_without_mutation() {
    let db = store::testing::db();
    let mut send = rest(&db, "batch");
    let created = send(
        "/v1/createschedulingpolicy",
        Some(json!({"name":"sample"})),
        200,
    );
    let arn = created["arn"].as_str().unwrap();
    let update = |n| Some(json!({"arn":arn,"fairsharePolicy":{"computeReservation":n}}));
    send("/v1/updateschedulingpolicy", update(99), 200);
    send("/v1/updateschedulingpolicy", update(100), 400);
    let described = send(
        "/v1/describeschedulingpolicies",
        Some(json!({"arns":[arn]})),
        200,
    );
    assert_eq!(
        described["schedulingPolicies"][0]["fairsharePolicy"]["computeReservation"],
        99
    );
    assert_eq!(
        send("/v1/listschedulingpolicies", Some(json!({})), 200)["schedulingPolicies"][0]["arn"],
        arn
    );
    send("/v1/deleteschedulingpolicy", Some(json!({"arn":arn})), 200);
    assert_eq!(
        send("/v1/listschedulingpolicies", Some(json!({})), 200)["schedulingPolicies"],
        json!([])
    );
}

#[test]
fn batch_consumable_resource_starts_fully_available_on_recreation() {
    let db = store::testing::db();
    let mut send = rest(&db, "batch");
    let create = |n| Some(json!({"consumableResourceName":"sample","totalQuantity":n}));
    send("/v1/createconsumableresource", create(-1), 400);
    for n in [3, 5] {
        send("/v1/createconsumableresource", create(n), 200);
        let selector = Some(json!({"consumableResource":"sample"}));
        let row = send("/v1/describeconsumableresource", selector.clone(), 200);
        assert_eq!(row["availableQuantity"], n);
        assert_eq!(row["inUseQuantity"], 0);
        assert_eq!(
            send("/v1/listconsumableresources", Some(json!({})), 200)["consumableResources"][0]["consumableResourceName"],
            "sample"
        );
        send("/v1/deleteconsumableresource", selector, 200);
    }
}

#[test]
fn ecs_empty_cluster_inventory_round_trip() {
    let db = store::testing::db();
    let svc = crate::load("ecs").unwrap().with_service_checks();
    for op in [
        "RunTask",
        "CreateService",
        "UpdateClusterSettings",
        "UpdateCluster",
    ] {
        assert!(!supported(&svc, op), "{op}");
    }
    let mut send = inventory_dispatch(&db, svc, "AmazonEC2ContainerServiceV20141113");
    for name in ["invalid.name", &"a".repeat(256)] {
        let err = send("CreateCluster", json!({"clusterName":name}), 400);
        assert!(
            err["__type"]
                .as_str()
                .unwrap()
                .ends_with("InvalidParameterException")
        );
    }
    send("CreateCluster", json!({"settings":[]}), 501);
    send("CreateCluster", json!({"capacityProviders":["other"]}), 400);
    let created = send("CreateCluster", json!({}), 200);
    assert_eq!(created["cluster"]["clusterName"], "default");
    let duplicate = send("CreateCluster", json!({"clusterName":"default"}), 400);
    assert!(
        duplicate["__type"]
            .as_str()
            .unwrap()
            .ends_with("InvalidParameterException"),
        "{duplicate}"
    );
    let arn = created["cluster"]["clusterArn"].as_str().unwrap();
    assert_eq!(
        send("ListClusters", json!({}), 200)["clusterArns"],
        json!([arn])
    );
    let tags = json!([{"key":"project","value":"sample"}]);
    let target = json!({"resourceArn":arn});
    send("TagResource", json!({"resourceArn":arn,"tags":tags}), 200);
    assert_eq!(
        send("ListTagsForResource", target.clone(), 200)["tags"],
        tags
    );
    send(
        "UntagResource",
        json!({"resourceArn":arn,"tagKeys":["project"]}),
        200,
    );
    assert_eq!(send("ListTagsForResource", target, 200)["tags"], json!([]));
    let change = |provider| json!({"cluster":arn,"capacityProviders":["FARGATE"],"defaultCapacityProviderStrategy":[{"capacityProvider":provider,"weight":1}]});
    send("PutClusterCapacityProviders", change("FARGATE"), 200);
    send("PutClusterCapacityProviders", change("FARGATE_SPOT"), 400);
    let response = send("DescribeClusters", json!({}), 200);
    let row = &response["clusters"][0];
    assert_eq!(
        row["defaultCapacityProviderStrategy"][0]["capacityProvider"],
        "FARGATE"
    );
    assert_eq!(row["activeServicesCount"], 0);
    assert_eq!(
        send("DeleteCluster", json!({"cluster":"default"}), 200)["cluster"]["status"],
        "INACTIVE"
    );
    assert_eq!(
        send("ListClusters", json!({}), 200)["clusterArns"],
        json!([])
    );
    send("CreateCluster", json!({"clusterName":"default"}), 200);
    assert_eq!(
        send("DescribeClusters", json!({"clusters":[]}), 200)["clusters"][0]["capacityProviders"],
        json!([])
    );
}

#[test]
fn ecs_cluster_selection_and_stored_dependency_guards() {
    let db = store::testing::db();
    let svc = crate::load("ecs").unwrap().with_service_checks();
    let mut send = inventory_dispatch(&db, svc, "AmazonEC2ContainerServiceV20141113");
    send("CreateCluster", json!({"clusterName":"sample_1"}), 200);
    let absent = send("DescribeClusters", json!({}), 200);
    assert_eq!(absent["clusters"], json!([]));
    assert_eq!(
        absent["failures"],
        json!([{"arn":"default","reason":"MISSING"}])
    );
    let tx = db.unchecked_transaction().unwrap();
    for (id, parent, kind, doc) in [
        ("a", "sample_1", "service", json!({"status":"ACTIVE"})),
        ("b", "sample_1", "task", json!({"_status":"PENDING"})),
        ("c", "sample_1", "task", json!({"_status":"RUNNING"})),
        ("d", "default", "task", json!({"_status":"PENDING"})),
        ("e", "default", "service", json!({"status":"INACTIVE"})),
    ] {
        write::insert_row(
            &tx,
            &Row {
                service: "ecs".into(),
                region: "us-east-1".into(),
                kind: kind.into(),
                parent: parent.into(),
                id: id.into(),
                name: id.into(),
                arn: format!("arn:aws:ecs:us-east-1:000000000000:{kind}/{parent}/{id}"),
                seq: write::next_seq(&tx).unwrap(),
                document: crate::attach::document(&doc).unwrap(),
                ..Row::default()
            },
        )
        .unwrap();
    }
    tx.commit().unwrap();
    send("CreateCluster", json!({}), 200);
    send("DeleteCluster", json!({"cluster":"default"}), 501);
    assert_eq!(
        send("DescribeClusters", json!({}), 200)["clusters"][0]["pendingTasksCount"],
        1
    );
    let described = send("DescribeClusters", json!({"clusters":["sample_1"]}), 200);
    let row = &described["clusters"][0];
    for key in [
        "activeServicesCount",
        "pendingTasksCount",
        "runningTasksCount",
    ] {
        assert_eq!(row[key], 1);
    }
    let err = send("DeleteCluster", json!({"cluster":"sample_1"}), 400);
    assert!(
        err["__type"]
            .as_str()
            .unwrap()
            .ends_with("ClusterContainsServicesException")
    );
    assert_eq!(
        send("DescribeClusters", json!({"clusters":["sample_1"]}), 200),
        described
    );
}
