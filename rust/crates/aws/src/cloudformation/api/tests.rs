// SPDX-License-Identifier: MIT
// Historical notice retained for earlier, replaced Kumo adaptations:
// Copyright (c) 2025 sivchari
// Original permission and historical provenance: third_party/KUMO-LICENSE.txt
// and the corresponding third_party/kumo-*.json record.
use super::*;
use serde_json::json;
use std::{
    sync::atomic::{AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::{Host, Task};

#[derive(Default)]
struct Fixture(AtomicU8);
impl Host for Fixture {
    fn unix_millis(&self) -> i64 {
        1_700_000_000_000
    }
    fn elapsed(&self) -> Duration {
        Duration::ZERO
    }
    fn random(&self, bytes: &mut [u8]) -> std::result::Result<(), String> {
        bytes.fill(self.0.fetch_add(1, Ordering::Relaxed));
        Ok(())
    }
    fn log(&self, _: &str) {}
    fn sleep(&self, _: Duration) -> Task {
        panic!("unexpected sleep")
    }
    fn spawn(&self, _: Task) {
        panic!("unexpected task")
    }
}

fn stack() -> Record {
    Record {
        id: "stack".into(),
        name: "MyStack".into(),
        region: "us-east-1".into(),
        ..Default::default()
    }
}
fn add(record: &mut Record, key: &str, kind: &str, properties: Value) -> Result<String> {
    let physical_id = compile(record, key, kind, &properties, &mut BTreeMap::new())?;
    record.resources.push(Resource {
        physical_id: physical_id.clone(),
        kind: kind.into(),
        logical_id: key.into(),
        properties,
        ..Default::default()
    });
    Ok(physical_id)
}
#[test]
fn compilation_and_iam_order() -> Result<()> {
    let record = stack();
    let mut attrs = BTreeMap::new();
    let id = compile(
        &record,
        "Api",
        REST,
        &json!({"EndpointConfiguration":{"Types":["REGIONAL"]}}),
        &mut attrs,
    )?;
    assert_eq!(id, "51a64e7213");
    assert_eq!(attrs["Api.RootResourceId"], "9349561df0");
    let url = compile(
        &record,
        "Url",
        URL,
        &json!({"TargetFunctionArn":"hello","AuthType":"NONE"}),
        &mut attrs,
    )?;
    assert_eq!(url, arn("us-east-1", "hello"));
    assert_eq!(
        attrs["Url.FunctionUrl"],
        "https://cd317f05fa09eb384984efeeff3bd36d.lambda-url.us-east-1.on.aws/"
    );
    for (kind, p) in [
        (REST, json!({"EndpointConfiguration":{"Types":["EDGE"]}})),
        (
            URL,
            json!({"TargetFunctionArn":"hello","AuthType":"AWS_IAM"}),
        ),
        (
            PERMISSION,
            json!({"FunctionName":"hello","Principal":"*","Action":"lambda:InvokeFunction","InvokedViaFunctionUrl":"yes"}),
        ),
    ] {
        assert_eq!(
            compile(&record, "Bad", kind, &p, &mut attrs).unwrap_err().0,
            "ValidationError"
        );
    }
    let r = Resource {
        kind: METHOD.into(),
        properties: json!({"RestApiId":"api","ResourceId":"child","HttpMethod":"GET"}),
        ..Default::default()
    };
    let db = crate::schema::test_db().unwrap();
    let denied = tenka_sim_core::policy::Identities::snapshot_in(&db, "participant").unwrap();
    assert_eq!(
        permissions(&denied, &record, &r, false).unwrap_err().1,
        "Identity policy does not allow apigateway:PUT on arn:aws:apigateway:us-east-1::/restapis/api/resources/child/methods/GET/integration."
    );
    assert_eq!(
        permissions(&denied, &record, &r, true).unwrap_err().1,
        "Identity policy does not allow apigateway:DELETE on arn:aws:apigateway:us-east-1::/restapis/api/resources/child/methods/GET."
    );
    Ok(())
}

#[test]
fn native_stack_and_drift() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    let host = Fixture::default();
    let mut record = stack();
    tx.execute(
        "INSERT INTO aws_cfn_stacks VALUES('us-east-1','MyStack','stack','{}')",
        [],
    )?;
    tx.execute(
        "INSERT INTO aws_lambda_functions VALUES('us-east-1','hello','{}',0)",
        [],
    )?;
    let api = add(
        &mut record,
        "Api",
        REST,
        json!({"Name":"demo","Tags":[{"Key":"x","Value":"y"}],"EndpointConfiguration":{"Types":["REGIONAL"]}}),
    )?;
    let child = add(
        &mut record,
        "Child",
        RESOURCE,
        json!({"RestApiId":api,"ParentId":"9349561df0","PathPart":"hello"}),
    )?;
    let uri = "arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/arn:aws:lambda:us-east-1:000000000000:function:hello/invocations";
    add(
        &mut record,
        "Method",
        METHOD,
        json!({"RestApiId":api,"ResourceId":child,"HttpMethod":"GET","AuthorizationType":"NONE","Integration":{"Type":"AWS_PROXY","IntegrationHttpMethod":"POST","Uri":uri}}),
    )?;
    let deployment = add(&mut record, "Deploy", DEPLOYMENT, json!({"RestApiId":api}))?;
    add(
        &mut record,
        "Stage",
        STAGE,
        json!({"RestApiId":api,"StageName":"prod","DeploymentId":deployment}),
    )?;
    add(
        &mut record,
        "Url",
        URL,
        json!({"TargetFunctionArn":"hello","AuthType":"NONE"}),
    )?;
    add(
        &mut record,
        "Grant",
        PERMISSION,
        json!({"FunctionName":"hello","Principal":"*","Action":"lambda:InvokeFunction","InvokedViaFunctionUrl":"true"}),
    )?;
    for r in &record.resources {
        create(&tx, &host, &record, r)?;
    }
    save(&tx, &mut record)?;
    assert_eq!(record.resources[0].state_parts.len(), 5);
    assert_eq!(
        record
            .resources
            .iter()
            .filter(|r| r.state_hash.len() == 64)
            .count(),
        3
    );
    check(&tx, &record)?;
    let previous = policy::read(&tx, &record.region, "hello")?.1;
    tx.execute_batch("SAVEPOINT foreign_child")?;
    gateway::create_stage(
        &tx,
        &host,
        &record.region,
        &api,
        "extra",
        &deployment,
        &BTreeMap::new(),
    )?;
    assert_eq!(
        check(&tx, &record).unwrap_err().1,
        "Stack API state changed or includes unowned rows; deletion refused."
    );
    tx.execute_batch("ROLLBACK TO foreign_child; UPDATE aws_lambda_urls SET id='00112233445566778899001122334455'")?;
    assert_eq!(
        check(&tx, &record).unwrap_err().1,
        "Stack API state drifted; deletion refused to protect changed or unowned resources."
    );
    tx.execute_batch("ROLLBACK TO foreign_child; UPDATE aws_lambda_resource_policies SET document=replace(document,'Allow','Deny')")?;
    assert_eq!(
        check(&tx, &record).unwrap_err().1,
        "Stack API state drifted; deletion refused to protect changed or unowned resources."
    );
    tx.execute_batch(
        "ROLLBACK TO foreign_child; RELEASE foreign_child; DELETE FROM aws_apigateway_stages",
    )?;
    check(&tx, &record)?;
    for r in record.resources.iter().rev() {
        remove(&tx, &host, &record, r)?;
    }
    for r in record.resources.iter().rev() {
        remove(&tx, &host, &record, r)?;
    }
    assert_eq!(tx.query_row("SELECT (SELECT count(*) FROM aws_apigateway_apis)+(SELECT count(*) FROM aws_lambda_urls)",[],|r|r.get::<_,i64>(0))?,0);
    let (policy, revision) = policy::read(&tx, &record.region, "hello")?;
    assert!(policy.statement.is_empty());
    assert!(!revision.is_empty());
    assert_ne!(revision, previous);
    Ok(())
}
