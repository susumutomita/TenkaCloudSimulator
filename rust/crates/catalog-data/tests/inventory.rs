use http::Request;
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach,
    authorize::Policy,
    dispatch::Dispatcher,
    generate::Entropy,
    load,
    route::Index,
    store::{Row, write},
    table::{Tables, supported},
    value::Failure,
};
use tenka_sim_catalog_data::hooks;
use time::OffsetDateTime;
struct Fixed;
impl Entropy for Fixed {
    fn fill(&mut self, b: &mut [u8]) -> anyhow::Result<()> {
        b.fill(1);
        Ok(())
    }
}
struct Caller<'a>(&'a str);
impl Policy for Caller<'_> {
    fn decide(&mut self, _: &str, _: &str, resource: &str) -> Result<String, Failure> {
        Ok(if self.0 == resource {
            "allowed"
        } else {
            "explicit-deny"
        }
        .into())
    }
}
const ER: &str = "entityresolution";
const SEARCH: &str = "opensearchserverless";
fn db() -> Connection {
    let db = Connection::open_in_memory().unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
        .unwrap();
    db.execute("INSERT INTO aws_catalog_sequence VALUES(1,1)", [])
        .unwrap();
    db
}
fn seed(db: &Connection, service: &str, kind: &str, region: &str, doc: Value) {
    let tx = db.unchecked_transaction().unwrap();
    let seq = write::next_seq(&tx).unwrap();
    let (name, arn) = match kind {
        "schemaMapping" => ("schemaName", "schemaArn"),
        "matchingWorkflow" => ("workflowName", "workflowArn"),
        _ => ("name", "arn"),
    };
    let name = doc[name].as_str().unwrap().to_owned();
    write::insert_row(
        &tx,
        &Row {
            service: service.into(),
            region: region.into(),
            kind: kind.into(),
            id: name.clone(),
            name,
            arn: doc[arn].as_str().unwrap().into(),
            document: attach::document(&doc).unwrap(),
            seq,
            ..Row::default()
        },
    )
    .unwrap();
    tx.commit().unwrap();
}
fn requests<'a>(
    db: &'a Connection,
    model: &'static str,
) -> impl Fn(&str, Value, &str, u16) -> Value + 'a {
    let service = load(model)
        .unwrap()
        .with_service_checks()
        .attach(hooks(model))
        .unwrap();
    let excluded: &[&str] = if model == ER {
        &[
            "UpdateMatchingWorkflow",
            "StartMatchingJob",
            "GetMatchingWorkflow",
            "CreateMatchingWorkflow",
        ]
    } else {
        &[
            "CreateCollection",
            "UpdateCollection",
            "CreateSecurityPolicy",
            "ListAccessPolicies",
        ]
    };
    for op in excluded {
        assert!(!supported(&service, op), "{op}");
    }
    if model == ER {
        for op in [
            "CreateSchemaMapping",
            "UpdateSchemaMapping",
            "DeleteSchemaMapping",
        ] {
            assert!(supported(&service, op), "{op}");
        }
    }
    let index = Index::new(vec![service]).unwrap();
    move |path, body, resource, status| {
        let d = Dispatcher {
            index: &index,
            regions: &["us-east-1".into()],
            default_principal: "user",
        };
        let req = if model == ER {
            let (method, uri) = path.split_once(' ').unwrap_or(("GET", path));
            Request::builder()
                .method(method)
                .uri(uri)
                .header("x-simulator-service", ER)
                .header("content-type", "application/json")
                .body(if body.is_null() {
                    vec![]
                } else {
                    serde_json::to_vec(&body).unwrap()
                })
        } else {
            Request::post("/")
                .header("x-amz-target", format!("OpenSearchServerless.{path}"))
                .header("content-type", "application/x-amz-json-1.0")
                .body(serde_json::to_vec(&body).unwrap())
        }
        .unwrap();
        let rep = d.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut Fixed,
                policy: &mut Caller(resource),
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            rep.status(),
            status,
            "{path} {}",
            String::from_utf8_lossy(rep.body())
        );
        serde_json::from_slice(rep.body()).unwrap()
    }
}
#[test]
fn schema_usage_tracks_regional_metadata() {
    let db = db();
    let get = requests(&db, ER);
    let arn = "arn:aws:entityresolution:us-east-1:000000000000:schemamapping/sample";
    seed(
        &db,
        ER,
        "schemaMapping",
        "us-east-1",
        json!({"schemaName":"sample","schemaArn":arn,"description":"example","hasWorkflows":true,"other":"omit"}),
    );
    let workflow = |region: &str| json!({"workflowName":"example","workflowArn":format!("arn:aws:entityresolution:{region}:000000000000:matchingworkflow/example"),"inputSourceConfig":[{"schemaName":"sample"}],"resolutionTechniques":{"resolutionType":"RULE_MATCHING"}});
    seed(
        &db,
        ER,
        "matchingWorkflow",
        "us-west-2",
        workflow("us-west-2"),
    );
    get("/schemas/sample", Value::Null, "*", 403);
    let detail = get("/schemas/sample", Value::Null, arn, 200);
    assert_eq!(detail["hasWorkflows"], false);
    assert_eq!(detail["description"], "example");
    assert!(detail.get("other").is_none());
    seed(
        &db,
        ER,
        "matchingWorkflow",
        "us-east-1",
        workflow("us-east-1"),
    );
    assert_eq!(
        get("/schemas/sample", Value::Null, arn, 200)["hasWorkflows"],
        true
    );
    let list = get(
        "/schemas",
        Value::Null,
        "arn:aws:entityresolution:us-east-1:000000000000:schemamapping/*",
        200,
    );
    assert_eq!(
        list["schemaList"],
        json!([{"schemaName":"sample","schemaArn":arn,"hasWorkflows":true}])
    );
    let change = json!({
        "description":"changed",
        "mappedInputFields":[
            {"fieldName":"id","type":"UNIQUE_ID"},
            {"fieldName":"part","type":"STRING","matchKey":"part"}
        ]
    });
    assert_eq!(
        get("PUT /schemas/sample", change, arn, 400)["message"],
        "A schema mapping that a matching workflow uses cannot be updated."
    );
    assert_eq!(
        get("DELETE /schemas/sample", Value::Null, arn, 400)["message"],
        "The schema mapping is used by a matching workflow and cannot be deleted."
    );
    assert_eq!(
        get("/schemas/sample", Value::Null, arn, 200)["description"],
        "example"
    );
    let summaries = get(
        "/matchingworkflows",
        Value::Null,
        "arn:aws:entityresolution:us-east-1:000000000000:matchingworkflow/*",
        200,
    );
    assert_eq!(
        summaries["workflowSummaries"],
        json!([{"workflowName":"example","workflowArn":workflow("us-east-1")["workflowArn"],"resolutionType":"RULE_MATCHING"}])
    );
}
#[test]
fn schema_changes_keep_field_names_unique_and_delete_idempotently() {
    let db = db();
    let call = requests(&db, ER);
    let arn = "arn:aws:entityresolution:us-east-1:000000000000:schemamapping/parts";
    let mut definition = json!({
        "schemaName":"parts",
        "description":"initial",
        "mappedInputFields":[
            {"fieldName":"id","type":"UNIQUE_ID"},
            {"fieldName":"part","type":"STRING","matchKey":"part"}
        ]
    });
    assert_eq!(
        call("POST /schemas", definition.clone(), "*", 200)["schemaArn"],
        arn
    );
    definition.as_object_mut().unwrap().remove("schemaName");
    definition["description"] = "changed".into();
    call("PUT /schemas/parts", definition.clone(), arn, 200);
    definition["mappedInputFields"][1]["fieldName"] = "id".into();
    definition["description"] = "rejected".into();
    assert_eq!(
        call("PUT /schemas/parts", definition, arn, 400)["message"],
        "The field name \"id\" appears more than once in mappedInputFields."
    );
    assert_eq!(
        call("/schemas/parts", Value::Null, arn, 200)["description"],
        "changed"
    );
    for _ in 0..2 {
        assert_eq!(
            call("DELETE /schemas/parts", Value::Null, arn, 200)["message"],
            "Deleted."
        );
    }
    call("/schemas/parts", Value::Null, arn, 404);
}
#[test]
fn collection_filters_precede_paging() {
    let db = db();
    let get = requests(&db, SEARCH);
    for (name, status) in [
        ("first", "ACTIVE"),
        ("other", "CREATING"),
        ("last", "ACTIVE"),
    ] {
        seed(
            &db,
            SEARCH,
            "collection",
            "us-east-1",
            json!({"name":name,"arn":format!("arn:aws:aoss:us-east-1:000000000000:collection/{name}"),"status":status,"extra":"omit"}),
        );
    }
    let op = "ListCollections";
    get(op, json!({}), "other", 403);
    let first = get(
        op,
        json!({"maxResults":1,"collectionFilters":{"status":"ACTIVE"}}),
        "*",
        200,
    );
    assert_eq!(first["collectionSummaries"][0]["name"], "first");
    assert!(first["collectionSummaries"][0].get("extra").is_none());
    let next = get(
        op,
        json!({"nextToken":first["nextToken"],"collectionFilters":{"status":"ACTIVE"}}),
        "*",
        200,
    );
    assert_eq!(next["collectionSummaries"][0]["name"], "last");
    assert!(next.get("nextToken").is_none());
    let none = get(
        op,
        json!({"collectionFilters":{"name":"other","status":"ACTIVE"}}),
        "*",
        200,
    );
    assert_eq!(none["collectionSummaries"], json!([]));
}
