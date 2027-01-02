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
