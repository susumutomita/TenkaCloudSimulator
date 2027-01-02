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
    assert!(supported(&service, "DescribePipelines"));
    for op in [
        "ActivatePipeline",
        "DeactivatePipeline",
        "QueryObjects",
        "DescribeObjects",
    ] {
        assert!(!supported(&service, op), "{op}");
    }
    let mut send = inventory_dispatch(&db, service, "DataPipeline");
    for i in 0..27 {
        let region = if i == 0 { "us-west-2" } else { "us-east-1" };
        db.execute("INSERT INTO aws_dp_pipelines(region,id,name,unique_id,created_ms) VALUES(?,?,?,'sample',0)",
            rusqlite::params![region,format!("df-{i:019}"),format!("pipeline-{i}")]).unwrap();
    }
    let saved = format!("df-{:019}", 1);
    db.execute(
        "INSERT INTO aws_dp_runs(pipeline,no,activated_ms,due_ms,state,definition,role_id)
        SELECT seq,1,0,0,'CANCELED','{}','demo' FROM aws_dp_pipelines WHERE id=?",
        [&saved],
    )
    .unwrap();
    send("DescribePipelines", json!({"pipelineIds":[saved]}), 501);
    let first = send("ListPipelines", json!({}), 200);
    assert_eq!(first["pipelineIdList"].as_array().unwrap().len(), 25);
    assert_eq!(first["hasMoreResults"], true);
    let next = send("ListPipelines", json!({"marker":first["marker"]}), 200);
    assert_eq!(next["pipelineIdList"][0]["name"], "pipeline-26");
    assert_eq!(next["hasMoreResults"], false);
    assert!(next.get("marker").is_none());
    assert_eq!(
        db.query_row("SELECT state FROM aws_dp_runs", [], |r| r
            .get::<_, String>(0))
            .unwrap(),
        "CANCELED"
    );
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
    let mut change = |action: &str, args: &str| {
        let req = Request::post("/")
            .header("x-simulator-service", "cloudsearch")
            .header("content-type", "application/x-www-form-urlencoded")
            .body(
                format!("Action={action}&Version=2013-01-01&DomainName=movies&{args}").into_bytes(),
            )
            .unwrap();
        String::from_utf8(send(req, 200)).unwrap()
    };
    let args = "IndexField.IndexFieldName=genre&IndexField.IndexFieldType=text";
    assert!(change("DefineIndexField", args).contains("<UpdateVersion>1</UpdateVersion>"));
    assert!(change("DefineIndexField", args).contains("<UpdateVersion>2</UpdateVersion>"));
    assert!(change("DeleteIndexField", "IndexFieldName=genre").contains("<State>Active</State>"));
    assert!(
        change("DeleteIndexField", "IndexFieldName=author")
            .contains("<PendingDeletion>true</PendingDeletion>")
    );
}

#[test]
fn discovery_counts_inventory_and_stale_agent_health() {
    let db = store::testing::db();
    db.execute_batch("INSERT INTO aws_ads_imports VALUES('i','us-east-1','demo','demo',NULL,'x','0',NULL,1,1);
 INSERT INTO aws_ads_configurations VALUES('app','us-east-1','APPLICATION','example',NULL,'i'),('server','us-east-1','SERVER','machine',NULL,'i');
 INSERT INTO aws_ads_members VALUES('server','app');
 INSERT INTO aws_ads_collectors VALUES('demo','collector','0','1969-12-31T22:00:00Z','HEALTHY',0,0);").unwrap();
    let mut send = inventory_dispatch(
        &db,
        crate::load("discovery").unwrap().with_service_checks(),
        "AWSPoseidonService_V2015_11_01",
    );
    let out = send("GetDiscoverySummary", json!({}), 200);
    assert_eq!(out["serversMappedToApplications"], 1);
    assert_eq!(out["applications"], 1);
    assert_eq!(out["agentSummary"]["unknownAgents"], 1);
    assert_eq!(out["agentSummary"]["totalAgents"], 1);
    assert_eq!(out["connectorSummary"]["totalConnectors"], 0);
}

#[test]
fn graph_and_snapshot_tags_are_independent() {
    let db = store::testing::db();
    db.execute_batch("INSERT INTO aws_ng_graphs(region,id,seq,name,status,changed_ms,memory,public,replicas,dimension,protection,tags,created_ms,data)
 VALUES('us-east-1','g-0000000001',1,'demo','AVAILABLE',0,32,0,1,10,1,'{}',0,'{}');
 INSERT INTO aws_ng_snapshots(region,id,seq,name,source_graph,status,changed_ms,memory,tags,created_ms,data)
 VALUES('us-east-1','gs-0000000001',1,'snap','g-0000000001','AVAILABLE',0,32,'{}',0,'{}');").unwrap();
    let mut send = inventory_bytes(
        &db,
        crate::load("neptune-graph").unwrap().with_service_checks(),
    );
    let mut request = |method: &str, path: &str, body: Value, status| {
        let req = Request::builder()
            .method(method)
            .uri(format!(
                "/tags/arn%3Aaws%3Aneptune-graph%3Aus-east-1%3A000000000000%3A{path}"
            ))
            .header("x-simulator-service", "neptune-graph")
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
    let graph = "graph%2Fg-0000000001";
    request("POST", graph, json!({"tags":{"team":"blue"}}), 200);
    assert_eq!(
        request("GET", graph, Value::Null, 200)["tags"]["team"],
        "blue"
    );
    assert_eq!(
        request("GET", "graph-snapshot%2Fgs-0000000001", Value::Null, 200)["tags"],
        json!({})
    );
    request("DELETE", &format!("{graph}?tagKeys=team"), Value::Null, 200);
    assert_eq!(request("GET", graph, Value::Null, 200)["tags"], json!({}));
}

#[test]
fn migration_reports_observe_time_and_cascade() {
    let db = store::testing::db();
    let mut send = inventory_dispatch(
        &db,
        crate::load("mgh").unwrap().with_service_checks(),
        "AWSMigrationHub",
    );
    let stream = json!({"ProgressUpdateStreamName":"tool"});
    let task = json!({"ProgressUpdateStream":"tool","MigrationTaskName":"demo"});
    send(
        "CreateProgressUpdateStream",
        json!({"ProgressUpdateStreamName":"tool","DryRun":true}),
        400,
    );
    send("CreateProgressUpdateStream", stream.clone(), 200);
    send("ImportMigrationTask", task.clone(), 200);
    let report = json!({"ProgressUpdateStream":"tool","MigrationTaskName":"demo","UpdateDateTime":10,"NextUpdateSeconds":60,"Task":{"Status":"IN_PROGRESS"}});
    send("NotifyMigrationTaskState", report.clone(), 200);
    send("NotifyMigrationTaskState", report.clone(), 200);
    let mut stale = report;
    stale["UpdateDateTime"] = json!(9);
    send("NotifyMigrationTaskState", stale, 400);
    assert_eq!(
        send("DescribeMigrationTask", task, 200)["MigrationTask"]["Task"]["Status"],
        "IN_PROGRESS"
    );
    let count = || {
        db.query_row("SELECT count(*) FROM aws_mgh_updates", [], |r| {
            r.get::<_, i64>(0)
        })
        .unwrap()
    };
    assert_eq!(count(), 1);
    send("DeleteProgressUpdateStream", stream, 200);
    assert_eq!(count(), 0);
    db.execute_batch(
        "INSERT INTO aws_ads_imports VALUES('i','us-east-1','demo','demo',NULL,'x','0',NULL,1,1);
 INSERT INTO aws_ads_configurations VALUES('app','us-east-1','APPLICATION','example',NULL,'i');",
    )
    .unwrap();
    let app = json!({"ApplicationId":"app"});
    assert_eq!(
        send("DescribeApplicationState", app.clone(), 200)["ApplicationStatus"],
        "NOT_STARTED"
    );
    send(
        "NotifyApplicationState",
        json!({"ApplicationId":"app","Status":"IN_PROGRESS","UpdateDateTime":5}),
        200,
    );
    send(
        "NotifyApplicationState",
        json!({"ApplicationId":"app","Status":"COMPLETED","UpdateDateTime":5}),
        400,
    );
    assert_eq!(
        send("DescribeApplicationState", app, 200)["ApplicationStatus"],
        "IN_PROGRESS"
    );
}

#[test]
fn firewall_catalog_labels_and_lists() {
    let db = store::testing::db();
    let mut send = inventory_dispatch(
        &db,
        crate::load("network-firewall")
            .unwrap()
            .with_service_checks(),
        "NetworkFirewall_20201112",
    );
    for (op, key) in [
        ("ListFirewallPolicies", "FirewallPolicies"),
        (
            "ListTLSInspectionConfigurations",
            "TLSInspectionConfigurations",
        ),
        ("ListRuleGroups", "RuleGroups"),
    ] {
        assert_eq!(send(op, json!({}), 200)[key], json!([]));
    }
    send("ListRuleGroups", json!({"Scope":"MANAGED"}), 400);
    let arn = "arn:aws:network-firewall:us-east-1:000000000000:firewall/demo";
    let tx = db.unchecked_transaction().unwrap();
    write::insert_row(
        &tx,
        &Row {
            service: "network-firewall".into(),
            region: "us-east-1".into(),
            kind: "firewall".into(),
            id: "demo".into(),
            name: "demo".into(),
            arn: arn.into(),
            seq: 1,
            ..Row::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
    for (kind, op, key) in [
        ("firewallPolicy", "ListFirewallPolicies", "FirewallPolicies"),
        (
            "tlsInspectionConfiguration",
            "ListTLSInspectionConfigurations",
            "TLSInspectionConfigurations",
        ),
        ("ruleGroup", "ListRuleGroups", "RuleGroups"),
    ] {
        let tx = db.unchecked_transaction().unwrap();
        let arn = format!("arn:aws:network-firewall:us-east-1:000000000000:{kind}/demo");
        write::insert_row(
            &tx,
            &Row {
                service: "network-firewall".into(),
                region: "us-east-1".into(),
                kind: kind.into(),
                id: "demo".into(),
                name: "demo".into(),
                arn: arn.clone(),
                seq: write::next_seq(&tx).unwrap() + 100,
                generation: 1,
                document: crate::attach::document(&json!({"Name":"demo","Arn":arn})).unwrap(),
                ..Row::default()
            },
        )
        .unwrap();
        tx.commit().unwrap();
        assert_eq!(send(op, json!({}), 200)[key][0]["Name"], "demo");
    }
    let req = json!({"ResourceArn":arn});
    send(
        "TagResource",
        json!({"ResourceArn":arn,"Tags":[{"Key":"AWS:reserved","Value":"x"}]}),
        400,
    );
    send(
        "TagResource",
        json!({"ResourceArn":arn,"Tags":[{"Key":"team","Value":"blue"}]}),
        200,
    );
    assert_eq!(
        send("ListTagsForResource", req.clone(), 200)["Tags"][0]["Value"],
        "blue"
    );
    send(
        "UntagResource",
        json!({"ResourceArn":arn,"TagKeys":["team"]}),
        200,
    );
    assert_eq!(send("ListTagsForResource", req, 200)["Tags"], json!([]));
}

#[test]
fn scheduler_group_lifecycle_without_scheduling() {
    let db = store::testing::db();
    let service = crate::load("scheduler").unwrap().with_service_checks();
    assert!(!supported(&service, "CreateSchedule"));
    let mut send = inventory_bytes(&db, service);
    let mut request = |method: &str, path: &str, body: Value, status| {
        let req = Request::builder()
            .method(method)
            .uri(path)
            .header("x-simulator-service", "scheduler")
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
    let group = "/schedule-groups/team";
    let tags = "/tags/arn%3Aaws%3Ascheduler%3Aus-east-1%3A000000000000%3Aschedule-group%2Fteam";
    assert_eq!(
        request("GET", "/schedule-groups/default", Value::Null, 200)["State"],
        "ACTIVE"
    );
    request("DELETE", "/schedule-groups/default", Value::Null, 400);
    request("POST", group, json!({}), 200);
    assert_eq!(request("GET", group, Value::Null, 200)["Name"], "team");
    let page = request("GET", "/schedule-groups?NamePrefix=tea", Value::Null, 200);
    assert_eq!(page["ScheduleGroups"].as_array().unwrap().len(), 1);
    request(
        "POST",
        tags,
        json!({"Tags":[{"Key":"owner","Value":"blue"}]}),
        200,
    );
    assert_eq!(
        request("GET", tags, Value::Null, 200)["Tags"][0]["Value"],
        "blue"
    );
    request("DELETE", &format!("{tags}?TagKeys=owner"), Value::Null, 200);
    assert_eq!(request("GET", tags, Value::Null, 200)["Tags"], json!([]));
    assert_eq!(
        request("GET", "/schedules", Value::Null, 200)["Schedules"],
        json!([])
    );
    request("GET", "/schedules/absent", Value::Null, 404);
    let tx = db.unchecked_transaction().unwrap();
    let arn = "arn:aws:scheduler:us-east-1:000000000000:schedule/default/sample";
    write::insert_row(
        &tx,
        &Row {
            service: "scheduler".into(),
            region: "us-east-1".into(),
            kind: "schedule".into(),
            id: "sample".into(),
            name: "sample".into(),
            parent: "default".into(),
            arn: arn.into(),
            seq: write::next_seq(&tx).unwrap(),
            generation: 1,
            document: crate::attach::document(
                &json!({"Name":"sample","Arn":arn,"GroupName":"default","State":"DISABLED"}),
            )
            .unwrap(),
            ..Row::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
    assert_eq!(
        request("GET", "/schedules/sample", Value::Null, 200)["State"],
        "DISABLED"
    );
    assert_eq!(
        request("GET", "/schedules?NamePrefix=sam", Value::Null, 200)["Schedules"][0]["Name"],
        "sample"
    );
    request("DELETE", "/schedules/sample", Value::Null, 200);
    request("GET", "/schedules/sample", Value::Null, 404);
    request("DELETE", group, Value::Null, 200);
    request("GET", group, Value::Null, 404);
}

#[test]
fn launch_wizard_saved_deployment() {
    let db = store::testing::db();
    db.execute_batch("INSERT INTO aws_lw_deployments VALUES(1,'us-east-1','item-1','test','Work','pattern','{}','{}','FAILED',1000);
 INSERT INTO aws_lw_events VALUES(1,1,'check','sample','FAILED','example',1000);").unwrap();
    let mut send = inventory_bytes(
        &db,
        crate::load("launch-wizard").unwrap().with_service_checks(),
    );
    let mut req = |method: &str, path: &str, body: Value, status| {
        let request = Request::builder()
            .method(method)
            .uri(path)
            .header("x-simulator-service", "launchwizard")
            .header("content-type", "application/json")
            .body(if body.is_null() {
                vec![]
            } else {
                body.to_string().into_bytes()
            })
            .unwrap();
        let bytes = send(request, status);
        if bytes.is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(&bytes).unwrap()
        }
    };
    let body = json!({"deploymentId":"item-1"});
    db.execute("UPDATE aws_lw_deployments SET status='INVALID'", [])
        .unwrap();
    req("POST", "/deleteDeployment", body.clone(), 500);
    db.execute("UPDATE aws_lw_deployments SET status='FAILED'", [])
        .unwrap();
    db.execute("UPDATE aws_lw_events SET status='INVALID'", [])
        .unwrap();
    req("POST", "/listDeploymentEvents", body.clone(), 500);
    db.execute("UPDATE aws_lw_events SET status='FAILED'", [])
        .unwrap();
    let tags = "/tags/arn%3Aaws%3Alaunchwizard%3Aus-east-1%3A000000000000%3Adeployment%2Fitem-1";
    req("POST", tags, json!({"tags":{"team":"blue"}}), 200);
    assert_eq!(req("GET", tags, Value::Null, 200)["tags"]["team"], "blue");
    req("DELETE", &format!("{tags}?tagKeys=team"), Value::Null, 200);
    assert_eq!(
        req("POST", "/getDeployment", body.clone(), 200)["deployment"]["tags"],
        json!({})
    );
    assert_eq!(
        req("POST", "/listDeploymentEvents", body.clone(), 200)["deploymentEvents"][0]["statusReason"],
        "example"
    );
    assert_eq!(
        req("POST", "/deleteDeployment", body.clone(), 200)["status"],
        "DELETED"
    );
    req("POST", "/getDeployment", body, 404);
}

#[test]
fn pipeline_record_is_idempotent_and_does_not_run() {
    let db = store::testing::db();
    let mut send = inventory_dispatch(
        &db,
        crate::load("datapipeline").unwrap().with_service_checks(),
        "DataPipeline",
    );
    let body = json!({"name":"demo","uniqueId":"example"});
    let first = send("CreatePipeline", body.clone(), 200);
    assert_eq!(first, send("CreatePipeline", body, 200));
    let id = &first["pipelineId"];
    assert_eq!(
        send("GetPipelineDefinition", json!({"pipelineId":id}), 200)["pipelineObjects"],
        json!([])
    );
    send(
        "GetPipelineDefinition",
        json!({"pipelineId":id,"version":"active"}),
        400,
    );
    let objects = json!([{"id":"item","name":"item","fields":[{"key":"description","stringValue":"sample"}]}]);
    db.execute(
        "UPDATE aws_dp_pipelines SET latest=?",
        [objects.to_string()],
    )
    .unwrap();
    assert_eq!(
        send("GetPipelineDefinition", json!({"pipelineId":id}), 200)["pipelineObjects"],
        objects
    );
}

#[test]
fn server_links_and_local_deletion_receipt() {
    let db = store::testing::db();
    db.execute_batch(
        "INSERT INTO aws_ads_imports VALUES('i','us-east-1','demo','demo',NULL,'x','0',NULL,1,0);
 INSERT INTO aws_ads_configurations VALUES('server','us-east-1','SERVER','machine',NULL,'i');",
    )
    .unwrap();
    let mut mgh = inventory_dispatch(
        &db,
        crate::load("mgh").unwrap().with_service_checks(),
        "AWSMigrationHub",
    );
    mgh(
        "CreateProgressUpdateStream",
        json!({"ProgressUpdateStreamName":"tool"}),
        200,
    );
    let mut task = json!({"ProgressUpdateStream":"tool","MigrationTaskName":"demo"});
    mgh("ImportMigrationTask", task.clone(), 200);
    let mut link = task.clone();
    link["DiscoveredResource"] = json!({"ConfigurationId":"server","Description":"example"});
    mgh("AssociateDiscoveredResource", link.clone(), 200);
    task["ConfigurationId"] = json!("server");
    mgh("DisassociateDiscoveredResource", task, 200);
    mgh("AssociateDiscoveredResource", link, 200);
    let mut ads = inventory_dispatch(
        &db,
        crate::load("discovery").unwrap().with_service_checks(),
        "AWSPoseidonService_V2015_11_01",
    );
    let id = ads(
        "StartBatchDeleteConfigurationTask",
        json!({"configurationType":"SERVER","configurationIds":["server","other"]}),
        200,
    );
    let result = ads("DescribeBatchDeleteConfigurationTask", id, 200);
    assert_eq!(result["task"]["deletedConfigurations"], json!(["server"]));
    assert_eq!(
        result["task"]["failedConfigurations"][0]["errorStatusCode"],
        404
    );
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_mgh_associations", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}

#[test]
fn resource_collection_removal_is_atomic() {
    let db = store::testing::db();
    let model = crate::load("devops-guru").unwrap().with_service_checks();
    let mut send = inventory_bytes(&db, model);
    let mut update = |action: &str, values: Value, status| {
        let req=Request::put("/resource-collections")
 .header("x-simulator-service","devops-guru").header("content-type","application/json")
 .body(json!({"Action":action,"ResourceCollection":{"Tags":[{"AppBoundaryKey":"Devops-guru-test","TagValues":values}]}}).to_string().into_bytes()).unwrap();
        send(req, status);
    };
    update("ADD", json!(["blue", "red"]), 200);
    update("REMOVE", json!(["red", "missing"]), 400);
    let mut get = rest(&db, "devops-guru");
    assert_eq!(
        get("/resource-collections/AWS_TAGS", None, 200)["ResourceCollection"]["Tags"][0]["TagValues"],
        json!(["blue", "red"])
    );
    update("REMOVE", json!(["red"]), 200);
    assert_eq!(
        get("/resource-collections/AWS_TAGS", None, 200)["ResourceCollection"]["Tags"][0]["TagValues"],
        json!(["blue"])
    );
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
fn domain_lifecycle_from_empty_storage() {
    let db = store::testing::db();
    let mut send = inventory_bytes(
        &db,
        crate::load("cloudsearch").unwrap().with_service_checks(),
    );
    let mut call = |op: &str, args: &str, status| {
        let req = Request::post("/")
            .header("x-simulator-service", "cloudsearch")
            .header("content-type", "application/x-www-form-urlencoded")
            .body(format!("Action={op}&Version=2013-01-01&{args}").into_bytes())
            .unwrap();
        String::from_utf8(send(req, status)).unwrap()
    };
    let name = "DomainName=movies";
    let only = "DomainNames.member.1=movies";
    assert!(call("CreateDomain", name, 200).contains("<DomainId>000000000000/movies</DomainId>"));
    call("CreateDomain", "DomainName=other", 200);
    let found = call("DescribeDomains", only, 200);
    assert!(found.contains("<RequiresIndexDocuments>false</RequiresIndexDocuments>"));
    assert!(!found.contains("<DomainName>other</DomainName>"));
    call(
        "DefineIndexField",
        "DomainName=movies&IndexField.IndexFieldName=title&IndexField.IndexFieldType=text",
        200,
    );
    assert!(
        call("DescribeDomains", only, 200)
            .contains("<RequiresIndexDocuments>true</RequiresIndexDocuments>")
    );
    assert!(call("DeleteDomain", name, 200).contains("<Deleted>true</Deleted>"));
    assert!(!call("DescribeDomains", "", 200).contains("<DomainName>movies</DomainName>"));
    assert_eq!(
        db.query_row("SELECT count(*) FROM aws_cloudsearch_fields", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
}

#[test]
fn discovery_import_cleanup_preserves_collected_servers() {
    let db = store::testing::db();
    let mut send = inventory_dispatch(
        &db,
        crate::load("discovery").unwrap().with_service_checks(),
        "AWSPoseidonService_V2015_11_01",
    );
    let id = "import-task-00000000000000000000000000000001";
    let other = "import-task-00000000000000000000000000000002";
    db.execute_batch("INSERT INTO aws_ads_imports VALUES('collected','us-east-1','collector','demo',NULL,'x','0',NULL,1,0),
 ('import-task-00000000000000000000000000000001','us-east-1','example','demo',NULL,'x','0',NULL,1,1);
 INSERT INTO aws_ads_configurations VALUES('server','us-east-1','SERVER','demo','before','import-task-00000000000000000000000000000001'),
 ('app','us-east-1','APPLICATION','app',NULL,'import-task-00000000000000000000000000000001');
 INSERT INTO aws_ads_collected VALUES('server','collector','[]','0');").unwrap();
    let op = "BatchDeleteImportData";
    send(op, json!({"importTaskIds":[id,id]}), 400);
    let answer = send(op, json!({"importTaskIds":[id,other]}), 200);
    assert_eq!(answer["errors"][0]["importTaskId"], other);
    assert_eq!(db.query_row("SELECT count(*) FROM aws_ads_configurations WHERE import_id='collected' AND external IS NULL",[],|r|r.get::<_,i64>(0)).unwrap(),1);
    assert_eq!(
        db.query_row(
            "SELECT count(*) FROM aws_ads_imports WHERE deleted IS NOT NULL",
            [],
            |r| r.get::<_, i64>(0)
        )
        .unwrap(),
        1
    );
    send(op, json!({"importTaskIds":[id],"deleteHistory":true}), 200);
    assert_eq!(
        send(op, json!({"importTaskIds":[id]}), 200)["errors"][0]["errorCode"],
        "NOT_FOUND"
    );
}

#[test]
fn runtime_change_preserves_legacy_version_and_rejects_stale_writes() {
    let db = store::testing::db();
    let mut send = inventory_dispatch(
        &db,
        crate::load("kinesisanalyticsv2")
            .unwrap()
            .with_service_checks(),
        "KinesisAnalytics_20180523",
    );
    let arn = "arn:aws:kinesisanalytics:us-east-1:000000000000:application/demo";
    db.execute("INSERT INTO aws_flink_applications VALUES(?,'us-east-1','demo',NULL,'FLINK-1_18',NULL,1,0,'{}',1)",[arn]).unwrap();
    db.execute("INSERT INTO aws_flink_versions VALUES(?,1,'arn:aws:iam::000000000000:role/demo',0,NULL,NULL)",[arn]).unwrap();
    let op = "UpdateApplication";
    send(op, json!({"ApplicationName":"demo"}), 400);
    send(
        op,
        json!({"ApplicationName":"demo","CurrentApplicationVersionId":1,"RuntimeEnvironmentUpdate":"SQL-1_0"}),
        400,
    );
    let request = json!({"ApplicationName":"demo","CurrentApplicationVersionId":1,"RuntimeEnvironmentUpdate":"FLINK-1_20"});
    let out = send(op, request.clone(), 200);
    assert_eq!(out["ApplicationDetail"]["RuntimeEnvironment"], "FLINK-1_20");
    assert_eq!(out["ApplicationDetail"]["ApplicationVersionId"], 2);
    send(op, request, 400);
    let versions = db
        .prepare("SELECT runtime FROM aws_flink_versions ORDER BY version")
        .unwrap()
        .query_map([], |r| r.get::<_, String>(0))
        .unwrap()
        .collect::<rusqlite::Result<Vec<_>>>()
        .unwrap();
    assert_eq!(versions, ["FLINK-1_18", "FLINK-1_20"]);
}

#[test]
fn sagemaker_deletes_only_stored_definitions() {
    let service = crate::load("sagemaker").unwrap().with_service_checks();
    for name in [
        "CreateEndpoint",
        "UpdateEndpoint",
        "DeleteEndpoint",
        "DeleteTrainingJob",
    ] {
        assert!(!supported(&service, name), "{name}");
    }
    let db = store::testing::db();
    let mut send = inventory_dispatch(&db, service, "SageMaker");
    let tx = db.unchecked_transaction().unwrap();
    for region in ["us-east-1", "us-west-2"] {
        let row = Row {
            service: "sagemaker".into(),
            region: region.into(),
            kind: "model".into(),
            id: "sample".into(),
            name: "sample".into(),
            arn: format!("arn:aws:sagemaker:{region}:000000000000:model/sample"),
            document: [("ModelName".into(), crate::raw::Raw::String("sample".into()))].into(),
            seq: write::next_seq(&tx).unwrap(),
            generation: 1,
            ..Row::default()
        };
        write::insert_row(&tx, &row).unwrap();
    }
    tx.commit().unwrap();
    let config = json!({"EndpointConfigName":"demo","ProductionVariants":[{"VariantName":"blue","ModelName":"sample","InstanceType":"ml.m5.large","InitialInstanceCount":1}]});
    send("CreateEndpointConfig", config, 200);
    let key = json!({"EndpointConfigName":"demo"});
    let detail = send("DescribeEndpointConfig", key.clone(), 200);
    assert_eq!(detail["ProductionVariants"][0]["ModelName"], "sample");
    let endpoint = "arn:aws:sagemaker:us-east-1:000000000000:endpoint/saved";
    db.execute("INSERT INTO aws_catalog_resources VALUES('sagemaker','us-east-1','endpoint','','saved','saved',?,?,'{}',500,1)",
       rusqlite::params![endpoint,json!({"EndpointConfigName":"demo"}).to_string()]).unwrap();
    db.execute(
        "INSERT INTO aws_sagemaker_loaded VALUES(?,'blue',1.0,'sample')",
        [endpoint],
    )
    .unwrap();
    send("DeleteEndpointConfig", key.clone(), 200);
    send("DescribeEndpointConfig", key, 400);
    send("DeleteModel", json!({"ModelName":"sample"}), 200);
    send("DeleteModel", json!({"ModelName":"sample"}), 400);
    assert_eq!(
        db.query_row(
            "SELECT model FROM aws_sagemaker_loaded WHERE endpoint=?",
            [endpoint],
            |r| r.get::<_, String>(0)
        )
        .unwrap(),
        "sample"
    );
    assert_eq!(
        db.query_row(
            "SELECT region FROM aws_catalog_resources WHERE service='sagemaker' AND kind='model'",
            [],
            |row| row.get::<_, String>(0)
        )
        .unwrap(),
        "us-west-2"
    );
}

#[test]
fn human_loop_metadata_pages_and_terminal_deletion() {
    let db = store::testing::db();
    let service = crate::load("sagemaker-a2i-runtime")
        .unwrap()
        .with_service_checks();
    for op in ["StartHumanLoop", "StopHumanLoop"] {
        assert!(!supported(&service, op));
    }
    let mut send = inventory_http(&db, service);
    let mut request = |method: &str, path: &str, status| {
        send(
            Request::builder()
                .method(method)
                .uri(path)
                .header("x-simulator-service", "sagemaker")
                .body(vec![])
                .unwrap(),
            status,
        )
    };
    let prefix = "arn:aws:sagemaker:us-east-1:000000000000";
    let flow = format!("{prefix}:flow-definition/demo");
    let path = format!("/human-loops?FlowDefinitionArn={flow}&MaxResults=1");
    assert_eq!(request("GET", &path, 200)["HumanLoopSummaries"], json!([]));
    for (name, status, uri) in [
        ("first", "Completed", "s3://demo/output.json"),
        ("second", "Stopped", ""),
        ("third", "InProgress", ""),
    ] {
        db.execute("INSERT INTO aws_a2i_human_loops(region,name,arn,flow_arn,status,created_ms,input,output_uri)
         VALUES('us-east-1',?,?,?,?,1000,'{}',?)",rusqlite::params![name,format!("{prefix}:human-loop/{name}"),flow,status,uri]).unwrap();
    }
    for (key, count) in [("CreationTimeAfter", 1), ("CreationTimeBefore", 0)] {
        let filtered = request("GET", &format!("{path}&{key}=1970-01-01T00:00:01Z"), 200);
        assert_eq!(
            filtered["HumanLoopSummaries"].as_array().unwrap().len(),
            count
        );
    }
    let page = request("GET", &path, 200);
    assert_eq!(page["HumanLoopSummaries"][0]["HumanLoopName"], "first");
    let next = format!("{path}&NextToken={}", page["NextToken"].as_str().unwrap());
    assert_eq!(
        request("GET", &next, 200)["HumanLoopSummaries"][0]["HumanLoopName"],
        "second"
    );
    assert_eq!(
        request("GET", &format!("{next}&SortOrder=Descending"), 400)["Message"],
        "NextToken is not valid for this request."
    );
    assert_eq!(
        request("GET", &format!("{path}&SortOrder=Descending"), 200)["HumanLoopSummaries"][0]["HumanLoopName"],
        "third"
    );
    let detail = request("GET", "/human-loops/first", 200);
    assert_eq!(
        detail["HumanLoopOutput"]["OutputS3Uri"],
        "s3://demo/output.json"
    );
    assert!(detail.get("Input").is_none());
    assert_eq!(
        request("DELETE", "/human-loops/third", 400)["Message"],
        "Human loop third is InProgress; stop it before deleting it."
    );
    assert_eq!(
        request("GET", "/human-loops/third", 200)["HumanLoopStatus"],
        "InProgress"
    );
    for name in ["first", "second"] {
        let path = format!("/human-loops/{name}");
        request("DELETE", &path, 200);
        if name == "first" {
            assert_eq!(
                request("GET", &next, 200)["HumanLoopSummaries"][0]["HumanLoopName"],
                "second"
            );
        }
        assert_eq!(
            request("GET", &path, 404)["Message"],
            format!("Human loop {name} does not exist.")
        );
        assert_eq!(
            request("DELETE", &path, 404)["Message"],
            format!("Human loop {name} does not exist.")
        );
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
        ("f", "retired", "service", json!({"status":"INACTIVE"})),
        ("g", "unknown", "service", json!({})),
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
    for name in ["retired", "unknown"] {
        send("CreateCluster", json!({"clusterName":name}), 200);
    }
    send("DeleteCluster", json!({"cluster":"unknown"}), 501);
    send("DeleteCluster", json!({"cluster":"retired"}), 200);
    let remaining = |parent| {
        crate::store::read::list(&db, "ecs", "us-east-1", "service", parent)
            .unwrap()
            .len()
    };
    assert_eq!(remaining("retired"), 0);
    assert_eq!(remaining("unknown"), 1);
    assert_eq!(remaining("default"), 1);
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

#[test]
fn graph_configuration_and_independent_snapshot() {
    let db = store::testing::db();
    let service = crate::load("neptune-graph").unwrap().with_service_checks();
    for op in [
        "ExecuteQuery",
        "StartGraph",
        "StopGraph",
        "ResetGraph",
        "RestoreGraphFromSnapshot",
    ] {
        assert!(!supported(&service, op));
    }
    let mut send = inventory_bytes(&db, service);
    let mut request = |method: &str, path: &str, body: Value, status| {
        let req = Request::builder()
            .method(method)
            .uri(path)
            .header("x-simulator-service", "neptune-graph")
            .header("content-type", "application/json")
            .body(if body.is_null() {
                vec![]
            } else {
                body.to_string().into_bytes()
            })
            .unwrap();
        serde_json::from_slice::<Value>(&send(req, status)).unwrap()
    };
    let create = json!({"graphName":"sample","provisionedMemory":32,"vectorSearchConfiguration":{"dimension":16},"tags":{"team":"sample"}});
    let g = request("POST", "/graphs", create.clone(), 201);
    assert_eq!(g["status"], "CREATING");
    assert_eq!(g["deletionProtection"], true);
    let path = format!("/graphs/{}", g["id"].as_str().unwrap());
    request("POST", "/graphs", create, 409);
    request("PATCH", &path, json!({"provisionedMemory":64}), 409);
    db.execute("UPDATE aws_ng_graphs SET changed_ms=-2000", [])
        .unwrap();
    let delete = format!("{path}?skipSnapshot=true");
    request("DELETE", &delete, Value::Null, 400);
    assert_eq!(
        request("PATCH", &path, json!({"provisionedMemory":64}), 200)["status"],
        "UPDATING"
    );
    db.execute("UPDATE aws_ng_graphs SET changed_ms=-2000", [])
        .unwrap();
    let snap = request(
        "POST",
        "/snapshots",
        json!({"graphIdentifier":g["id"],"snapshotName":"snapshot"}),
        201,
    );
    let snapshot = format!("/snapshots/{}", snap["id"].as_str().unwrap());
    request("DELETE", &snapshot, Value::Null, 409);
    db.execute_batch(
        "UPDATE aws_ng_snapshots SET changed_ms=-2000; UPDATE aws_ng_graphs SET changed_ms=-2000;",
    )
    .unwrap();
    assert_eq!(
        db.query_row("SELECT memory,dimension FROM aws_ng_snapshots", [], |r| Ok(
            (r.get::<_, i64>(0)?, r.get::<_, i64>(1)?)
        ))
        .unwrap(),
        (64, 16)
    );
    request("PATCH", &path, json!({"deletionProtection":false}), 200);
    assert_eq!(
        db.query_row(
            "SELECT changed_ms FROM aws_ng_graphs WHERE name='sample'",
            [],
            |r| r.get::<_, i64>(0)
        )
        .unwrap(),
        -2000
    );
    assert_eq!(
        request("DELETE", &delete, Value::Null, 200)["status"],
        "DELETING"
    );
    request("GET", &path, Value::Null, 404);
    assert_eq!(
        request("GET", &snapshot, Value::Null, 200)["sourceGraphId"],
        g["id"]
    );
    assert_eq!(
        request("DELETE", &snapshot, Value::Null, 200)["status"],
        "DELETING"
    );
    request("GET", &snapshot, Value::Null, 404);
}

#[test]
fn graph_statistics_on_saved_properties() {
    let db = store::testing::db();
    let data = json!({"nodes":[{"id":"a","labels":["Person"],"props":{"name":"one","team":"a"}},{"id":"b","props":{"name":"two"}}],
 "edges":[{"id":"edge","start":"a","end":"b","type":"KNOWS"}]});
    db.execute("INSERT INTO aws_ng_graphs(region,id,seq,name,status,changed_ms,memory,public,replicas,protection,tags,created_ms,data)
 VALUES('us-east-1','g-0000000001',1,'sample','AVAILABLE',0,32,0,1,1,'{}',0,?)",[data.to_string()]).unwrap();
    let mut send = inventory_http(
        &db,
        crate::load("neptune-graph").unwrap().with_service_checks(),
    );
    let req = Request::get("/summary?mode=DETAILED")
        .header("graphIdentifier", "g-0000000001")
        .header("x-simulator-service", "neptune-graph")
        .body(vec![])
        .unwrap();
    let result = send(req, 200);
    let summary = &result["graphSummary"];
    assert_eq!(summary["numNodes"], 2);
    assert_eq!(summary["nodeProperties"], json!([{"name":2},{"team":1}]));
    assert_eq!(
        summary["nodeStructures"][0]["distinctOutgoingEdgeLabels"],
        json!(["KNOWS"])
    );
}

#[test]
fn graph_regional_quotas_leave_the_source_unchanged() {
    let db = store::testing::db();
    let mut send = rest(&db, "neptune-graph");
    db.execute_batch("WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<10)
    INSERT INTO aws_ng_graphs(region,id,seq,name,status,changed_ms,memory,public,replicas,protection,tags,created_ms,data)
    SELECT 'us-east-1',printf('g-%010d',i),i,'graph-'||i,'AVAILABLE',0,16,0,1,1,'{}',0,'{}' FROM n;
    WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<50)
    INSERT INTO aws_ng_snapshots(region,id,seq,name,source_graph,status,changed_ms,memory,tags,created_ms,data)
    SELECT 'us-east-1',printf('gs-%010d',i),i,'snap-'||i,'g-0000000001','AVAILABLE',0,16,'{}',0,'{}' FROM n;").unwrap();
    send(
        "/graphs",
        Some(json!({"graphName":"extra","provisionedMemory":16})),
        402,
    );
    send(
        "/snapshots",
        Some(json!({"graphIdentifier":"g-0000000001","snapshotName":"extra"})),
        402,
    );
    assert_eq!(
        send("/graphs/g-0000000001", None, 200)["status"],
        "AVAILABLE"
    );
}

#[test]
fn discovery_configuration_membership_and_caller_order() {
    let db = store::testing::db();
    db.execute_batch("INSERT INTO aws_ads_imports VALUES('i','us-east-1','demo','demo',NULL,'x','0',NULL,1,1);
 INSERT INTO aws_ads_configurations VALUES('app','us-east-1','APPLICATION','example',NULL,'i'),('server','us-east-1','SERVER','machine',NULL,'i');
 INSERT INTO aws_ads_members VALUES('server','app');
 INSERT INTO aws_ads_configurations VALUES('other','us-east-1','APPLICATION','other',NULL,'i');").unwrap();
    let mut send = inventory_dispatch(
        &db,
        crate::load("discovery").unwrap().with_service_checks(),
        "AWSPoseidonService_V2015_11_01",
    );
    let op = "DescribeConfigurations";
    assert_eq!(
        send(op, json!({"configurationIds":["app"]}), 200)["configurations"][0]["application.serverCount"],
        "1"
    );
    assert_eq!(
        send(op, json!({"configurationIds":["server"]}), 200)["configurations"][0]["server.applications"],
        r#"[{"applicationId":"app","name":"example"}]"#
    );
    send(op, json!({"configurationIds":["app","server"]}), 400);
    send(op, json!({"configurationIds":["server","server"]}), 400);
    send(op, json!({"configurationIds":["app","absent"]}), 400);
    let docs = send(op, json!({"configurationIds":["other","app"]}), 200);
    assert_eq!(docs["configurations"][0]["application.name"], "other");
    assert_eq!(docs["configurations"][0]["application.serverCount"], "0");
    assert_eq!(docs["configurations"][1]["application.name"], "example");
}

#[test]
fn discovery_saved_inventory_filters_and_complete_pages() {
    let db = store::testing::db();
    let mut send = inventory_dispatch(
        &db,
        crate::load("discovery").unwrap().with_service_checks(),
        "AWSPoseidonService_V2015_11_01",
    );
    let list = "ListConfigurations";
    let imports = "DescribeImportTasks";
    assert_eq!(send(imports, json!({}), 200)["tasks"], json!([]));
    db.execute_batch("INSERT INTO aws_ads_imports VALUES('item','us-east-1','demo','s3://demo/file',NULL,'x','2026-01-01T00:00:00Z',NULL,2,1),
      ('collected','us-east-1','collector','',NULL,'','',NULL,0,0),
      ('old','us-east-1','old','s3://demo/old',NULL,'x','2026-01-01T00:00:00Z','2026-01-02T00:00:00Z',1,0);
      INSERT INTO aws_ads_configurations VALUES('app','us-east-1','APPLICATION','store',NULL,'item'),
      ('server','us-east-1','SERVER','sample',NULL,'item'),('other','us-east-1','SERVER','other',NULL,'item');
      INSERT INTO aws_ads_members VALUES('server','app');
      INSERT INTO aws_ads_collected VALUES('server','sample-agent','[]','2026-01-01T00:00:00Z');").unwrap();
    let out = send(
        imports,
        json!({"filters":[{"name":"STATUS","values":["DELETE_COMPLETE"]}]}),
        200,
    );
    assert_eq!(out["tasks"][0]["name"], "old");
    assert!(out["tasks"][0].get("importDeletedTime").is_some());
    let receipts = send(imports, json!({"maxResults":2}), 200);
    assert_eq!(receipts["tasks"].as_array().unwrap().len(), 2);
    assert_eq!(receipts["tasks"][0]["importTaskId"], "item");
    send(imports, json!({"maxResults":1}), 501);
    for (field, value) in [
        ("server.application.configurationId", "app"),
        ("server.application.name", "store"),
        ("server.agentId", "sample-agent"),
        ("server.hostName", "sample"),
    ] {
        let out = send(
            list,
            json!({"configurationType":"SERVER","filters":[{"name":field,"condition":"EQ","values":[value]}],"maxResults":1}),
            200,
        );
        assert_eq!(out["configurations"][0]["server.configurationId"], "server");
        assert!(
            out["configurations"][0]
                .get("server.networkInterfaceInfo")
                .is_none()
        );
    }
    assert_eq!(
        send(list, json!({"configurationType":"SERVER"}), 200)["configurations"][0]["server.configurationId"],
        "other"
    );
    send(
        list,
        json!({"configurationType":"SERVER","maxResults":1}),
        501,
    );
    send(
        list,
        json!({"configurationType":"SERVER","nextToken":"unused"}),
        501,
    );
    send(
        list,
        json!({"configurationType":"SERVER","maxResults":101}),
        400,
    );
    send(
        list,
        json!({"configurationType":"APPLICATION","filters":[{"name":"server.hostName","condition":"EQ","values":["sample"]}]}),
        400,
    );
}

#[test]
fn flink_ready_application_has_no_job_snapshots() {
    let db = store::testing::db();
    let mut send = inventory_dispatch(
        &db,
        crate::load("kinesisanalyticsv2")
            .unwrap()
            .with_service_checks(),
        "KinesisAnalytics_20180523",
    );
    let list = "ListApplicationSnapshots";
    let app = json!({"ApplicationName":"demo"});
    assert_eq!(
        send(list, app.clone(), 400)["__type"],
        "InvalidArgumentException"
    );
    let arn = "arn:aws:kinesisanalytics:us-east-1:000000000000:application/demo";
    db.execute("INSERT INTO aws_flink_applications VALUES(?,'us-east-1','demo',NULL,'FLINK-1_18',NULL,1,0,'{}',1)",[arn]).unwrap();
    db.execute("INSERT INTO aws_flink_versions VALUES(?,1,'arn:aws:iam::000000000000:role/demo',0,NULL,NULL)",[arn]).unwrap();
    let snap = json!({"ApplicationName":"demo","SnapshotName":"sample"});
    assert_eq!(
        send("CreateApplicationSnapshot", snap.clone(), 400)["__type"],
        "InvalidApplicationConfigurationException"
    );
    assert_eq!(
        send("DescribeApplicationSnapshot", snap, 400)["__type"],
        "ResourceNotFoundException"
    );
    assert_eq!(
        send(
            "DeleteApplicationSnapshot",
            json!({"ApplicationName":"demo","SnapshotName":"sample","SnapshotCreationTimestamp":1}),
            400
        )["__type"],
        "ResourceNotFoundException"
    );
    assert_eq!(send(list, app.clone(), 200)["SnapshotSummaries"], json!([]));
    send(
        list,
        json!({"ApplicationName":"demo","NextToken":"invalid"}),
        400,
    );
    db.execute("UPDATE aws_flink_applications SET runtime='SQL-1_0'", [])
        .unwrap();
    assert_eq!(
        send(list, app, 400)["__type"],
        "UnsupportedOperationException"
    );
}

#[test]
fn pending_pipeline_lifecycle_refuses_any_run_history() {
    let db = store::testing::db();
    let mut send = inventory_dispatch(
        &db,
        crate::load("datapipeline").unwrap().with_service_checks(),
        "DataPipeline",
    );
    let create = json!({"name":"sample","uniqueId":"demo","description":"saved"});
    let record = send("CreatePipeline", create.clone(), 200);
    let id = &record["pipelineId"];
    let describe = "DescribePipelines";
    let ids = json!({"pipelineIds":[id]});
    let result = send(describe, ids.clone(), 200);
    let doc = &result["pipelineDescriptionList"][0];
    assert_eq!(doc["description"], "saved");
    assert_eq!(doc["fields"][0]["stringValue"], "PENDING");
    assert_eq!(doc["fields"][2]["stringValue"], "demo");
    send(describe, json!({"pipelineIds":vec![id;26]}), 400);
    send("DeletePipeline", record.clone(), 200);
    send(describe, ids, 400);
    send("DeletePipeline", record.clone(), 400);
    let next = send("CreatePipeline", create, 200);
    assert_ne!(record, next);
    db.execute(
        "INSERT INTO aws_dp_runs(pipeline,no,activated_ms,due_ms,state,definition,role_id)
        SELECT seq,1,0,0,'CANCELED','{}','demo' FROM aws_dp_pipelines",
        [],
    )
    .unwrap();
    send(describe, json!({"pipelineIds":[next["pipelineId"]]}), 501);
    send("DeletePipeline", next, 501);
    assert_eq!(
        db.query_row("SELECT state FROM aws_dp_runs", [], |r| r
            .get::<_, String>(0))
            .unwrap(),
        "CANCELED"
    );
}

#[test]
fn migration_task_lists_use_report_time_and_refuse_incomplete_pages() {
    let db = store::testing::db();
    let mut send = inventory_dispatch(
        &db,
        crate::load("mgh").unwrap().with_service_checks(),
        "AWSMigrationHub",
    );
    let list = "ListMigrationTasks";
    let history = "ListMigrationTaskUpdates";
    let task = json!({"ProgressUpdateStream":"tool","MigrationTaskName":"demo"});
    assert_eq!(
        send(list, json!({}), 200)["MigrationTaskSummaryList"],
        json!([])
    );
    send(
        "CreateProgressUpdateStream",
        json!({"ProgressUpdateStreamName":"tool"}),
        200,
    );
    send("ImportMigrationTask", task.clone(), 200);
    assert_eq!(
        send(history, task.clone(), 200)["MigrationTaskUpdateList"],
        json!([])
    );
    assert_eq!(
        send(list, json!({}), 200)["MigrationTaskSummaryList"][0]["MigrationTaskName"],
        "demo"
    );
    for progress in [25, 75] {
        let mut report = task.clone();
        report["Task"] =
            json!({"Status":"IN_PROGRESS","ProgressPercent":progress,"StatusDetail":"saved"});
        report["NextUpdateSeconds"] = json!(60);
        report["UpdateDateTime"] = json!(progress);
        send("NotifyMigrationTaskState", report, 200);
    }
    let reports = send(history, task.clone(), 200);
    let rows = reports["MigrationTaskUpdateList"].as_array().unwrap();
    assert_eq!(rows.len(), 2);
    assert_eq!(rows[0]["MigrationTaskState"]["ProgressPercent"], 75);
    assert_eq!(rows[1]["MigrationTaskState"]["ProgressPercent"], 25);
    let mut limited = task.clone();
    limited["MaxResults"] = json!(1);
    send(history, limited, 501);
    let summary = send(list, json!({"MaxResults":1}), 200);
    assert_eq!(
        summary["MigrationTaskSummaryList"][0]["ProgressPercent"],
        75
    );
    send(list, json!({"NextToken":"unused"}), 501);
    send(
        "ImportMigrationTask",
        json!({"ProgressUpdateStream":"tool","MigrationTaskName":"other"}),
        200,
    );
    send(list, json!({"MaxResults":1}), 501);
    send(
        "DeleteProgressUpdateStream",
        json!({"ProgressUpdateStreamName":"tool"}),
        200,
    );
    send(history, task, 400);
    assert_eq!(
        send(list, json!({}), 200)["MigrationTaskSummaryList"],
        json!([])
    );
}

#[test]
fn migration_lists_resolve_imported_servers_and_application_reports() {
    let db = store::testing::db();
    db.execute_batch(
        "INSERT INTO aws_ads_imports VALUES('i','us-east-1','demo','demo',NULL,'x','0',NULL,2,2);
    INSERT INTO aws_ads_configurations VALUES('s','us-east-1','SERVER','machine',NULL,'i'),
    ('t','us-east-1','SERVER','other',NULL,'i'),('a','us-east-1','APPLICATION','sample',NULL,'i'),
    ('b','us-east-1','APPLICATION','extra',NULL,'i');",
    )
    .unwrap();
    let mut send = inventory_dispatch(
        &db,
        crate::load("mgh").unwrap().with_service_checks(),
        "AWSMigrationHub",
    );
    let apps = "ListApplicationStates";
    let links = "ListDiscoveredResources";
    let task = json!({"ProgressUpdateStream":"tool","MigrationTaskName":"demo"});
    send(
        "CreateProgressUpdateStream",
        json!({"ProgressUpdateStreamName":"tool"}),
        200,
    );
    send("ImportMigrationTask", task.clone(), 200);
    for server in ["t", "s"] {
        let mut link = task.clone();
        link["DiscoveredResource"] = json!({"ConfigurationId":server,"Description":"saved"});
        send("AssociateDiscoveredResource", link, 200);
    }
    let result = send(links, task.clone(), 200);
    assert_eq!(result["DiscoveredResourceList"][0]["ConfigurationId"], "s");
    assert_eq!(result["DiscoveredResourceList"][1]["Description"], "saved");
    let mut limited = task;
    limited["MaxResults"] = json!(1);
    send(links, limited, 501);
    for (key, count) in [("machine", 1), ("s", 1), ("missing", 0)] {
        let out = send("ListMigrationTasks", json!({"ResourceName":key}), 200);
        assert_eq!(
            out["MigrationTaskSummaryList"].as_array().unwrap().len(),
            count
        );
    }
    send(
        "NotifyApplicationState",
        json!({"ApplicationId":"b","Status":"IN_PROGRESS","UpdateDateTime":5}),
        200,
    );
    let result = send(apps, json!({}), 200);
    assert_eq!(
        result["ApplicationStateList"][0],
        json!({"ApplicationId":"a","ApplicationStatus":"NOT_STARTED"})
    );
    let filtered = send(apps, json!({"ApplicationIds":["b"],"MaxResults":1}), 200);
    assert_eq!(
        filtered["ApplicationStateList"][0]["ApplicationStatus"],
        "IN_PROGRESS"
    );
    assert!(
        filtered["ApplicationStateList"][0]
            .get("LastUpdatedTime")
            .is_some()
    );
    send(apps, json!({"ApplicationIds":["b","b"]}), 400);
    send(apps, json!({"MaxResults":1}), 501);
}
