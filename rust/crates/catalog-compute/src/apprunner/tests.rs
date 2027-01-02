use super::{Configuration, Error, associated, check_delete, check_scaling, check_tags, stored};
use rusqlite::{Connection, params};
use serde_json::{Value, json};

const REGION: &str = "us-east-1";
const ACCOUNT: &str = "000000000000";

/// Give each request its own transaction, as the catalog does.
struct Services<'a> {
    db: &'a mut Connection,
    region: &'a str,
    account: &'a str,
    now_ms: i64,
}
type Outcome = Result<Value, Error>;
impl Services<'_> {
    fn request(&mut self, run: impl FnOnce(&super::service::Services<'_>) -> Outcome) -> Outcome {
        let tx = self.db.transaction()?;
        let result = run(&super::service::Services {
            db: &tx,
            region: self.region,
            account: self.account,
            now_ms: self.now_ms,
        })?;
        tx.commit()?;
        Ok(result)
    }
    fn list(&mut self, input: &Value, allow: impl FnOnce(&str, &str) -> bool) -> Outcome {
        self.request(|s| s.list(input, allow))
    }
    fn operations(&mut self, input: &Value, allow: impl FnOnce(&str, &str) -> bool) -> Outcome {
        self.request(|s| s.operations(input, allow))
    }
    fn describe(&mut self, arn: &str, allow: impl FnOnce(&str, &str) -> bool) -> Outcome {
        self.request(|s| s.describe(arn, allow))
    }
    fn delete(&mut self, arn: &str, id: &str, allow: impl FnOnce(&str, &str) -> bool) -> Outcome {
        self.request(|s| s.delete(arn, id, allow))
    }
    fn transition(
        &mut self,
        action: &str,
        arn: &str,
        id: &str,
        allow: impl FnOnce(&str, &str) -> bool,
    ) -> Outcome {
        self.request(|s| s.transition(action, arn, id, allow))
    }
    fn configure(
        &mut self,
        input: &Value,
        service: Option<&str>,
        id: &str,
        allow: impl FnMut(&str, &str) -> bool,
        write: impl FnOnce(&Connection, &Value, Option<&Value>) -> Result<(), Error>,
    ) -> Outcome {
        self.request(|s| s.configure(input, service, id, allow, write))
    }
}

#[test]
fn scaling_defaults_and_tag_precedence() {
    assert_eq!(check_scaling(&json!({"MinSize":25})), Ok(()));
    assert_eq!(
        check_scaling(&json!({"MinSize":26})),
        Err(Error::InvalidRequest("MinSize must not exceed MaxSize."))
    );
    let bad = Err(Error::InvalidRequest(
        "Tag keys must be unique, not empty and must not start with aws:.",
    ));
    for tags in [
        json!([{}]),
        json!([{"Key":"aws:demo"}]),
        json!([{"Key":"x"},{"Key":"x"}]),
    ] {
        assert_eq!(
            check_scaling(&json!({"Tags":tags,"MinSize":3,"MaxSize":2})),
            bad
        );
    }
    assert_eq!(
        check_tags(&json!({"Tags":[{"Key":"Team"},{"Key":"team"}]})),
        Ok(())
    );
}

#[test]
fn active_reference_and_rollback_survive_reopen_until_delete_window_ends() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    let service =
        "arn:aws:apprunner:us-east-1:000000000000:service/test/01234567890123456789012345678901";
    let id = "0123456789abcdef0123456789abcdef";
    let cases = [
        (
            Configuration::Scaling,
            "autoScalingConfiguration",
            "AutoScalingConfigurationRevision",
        ),
        (Configuration::Vpc, "vpcConnector", "VpcConnectorRevision"),
        (
            Configuration::Observability,
            "observabilityConfiguration",
            "ObservabilityConfigurationRevision",
        ),
    ];
    let mut arns = Vec::new();
    for (i, (kind, key, revision)) in cases.into_iter().enumerate() {
        let base = format!(
            "arn:aws:apprunner:{REGION}:{ACCOUNT}:{}/demo",
            key.to_ascii_lowercase()
        );
        let arn = format!("{base}/1/{id}");
        let doc = json!({"Status":"ACTIVE",(revision):1});
        db.execute(
            "INSERT INTO aws_catalog_resources VALUES('apprunner',?,?,'',?,'demo',?,?,'{}',?,1)",
            params![REGION, key, id, arn, doc.to_string(), (i + 1) as i64],
        )
        .unwrap();
        for reference in [&base, &format!("{base}/1"), &arn] {
            assert_eq!(
                stored(&db, REGION, ACCOUNT, kind, reference).unwrap(),
                Some(doc.clone())
            );
        }
        for reference in [
            format!("{base}/2"),
            format!("{arn}0"),
            arn.replace(ACCOUNT, "111111111111"),
        ] {
            assert_eq!(
                stored(&db, REGION, ACCOUNT, kind, &reference).unwrap(),
                None
            );
        }
        arns.push(arn);
    }
    let refs = json!({"AutoScalingConfigurationArn":arns[0],"NetworkConfiguration":{"EgressConfiguration":{"VpcConnectorArn":arns[1]}},"ObservabilityConfiguration":{"ObservabilityConfigurationArn":arns[2]}});
    db.execute("INSERT INTO aws_catalog_resources VALUES('apprunner',?,'service','','local','test',?,?,'{}',4,1)",params![REGION,service,refs.to_string()]).unwrap();
    for arn in &arns {
        assert!(associated(&db, REGION, arn, 1000).unwrap());
        assert!(!associated(&db, "us-west-2", arn, 1000).unwrap());
    }
    db.execute(
        "UPDATE aws_catalog_resources SET document=?,generation=generation+1 WHERE arn=?",
        params![json!({"_rollback":refs}).to_string(), service],
    )
    .unwrap();
    db.execute(
        "INSERT INTO aws_apprunner_operations VALUES(?,1,'op','DELETE_SERVICE',1000)",
        [service],
    )
    .unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let tx = db.transaction().unwrap();
    for arn in &arns {
        assert_eq!(
            check_delete(&tx, REGION, arn, 3999),
            Err(Error::InvalidRequest(
                "The configuration is used by an App Runner service and cannot be deleted."
            ))
        );
        assert_eq!(check_delete(&tx, REGION, arn, 4000), Ok(()));
    }
    tx.rollback().unwrap();
}

// Go JSON 1.0 captures from catalog.newHarness(t, appRunner) at f3f4e8cb.
// The fixture supplies the generic catalog's generated document and summary.
// Validate only service-specific behavior, including resolution after reopen.
#[test]
fn go_configuration_reference_survives_reopen() {
    let cases: Vec<(String, Value, u16, Value)> = include_str!("apprunner_config.jsonl")
        .lines()
        .map(|line| serde_json::from_str(line).unwrap())
        .collect();
    let (_, bad, status, err) = &cases[0];
    assert_eq!(*status, 400);
    assert_eq!(err["__type"], "InvalidRequestException");
    let Error::InvalidRequest(message) = check_scaling(bad).unwrap_err() else {
        panic!("wrong error");
    };
    assert_eq!(message, err["Message"]);
    let (_, input, _, created) = &cases[1];
    check_scaling(input).unwrap();
    let doc = &created["AutoScalingConfiguration"];
    let arn = doc["AutoScalingConfigurationArn"].as_str().unwrap();
    let file = tempfile::NamedTempFile::new().unwrap();
    let db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    db.execute("INSERT INTO aws_catalog_resources VALUES('apprunner',?,'autoScalingConfiguration','',?,'demo',?,?,'{}',1,1)",
       params![REGION,arn.rsplit('/').next().unwrap(),arn,doc.to_string()]).unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let found = stored(&db, REGION, ACCOUNT, Configuration::Scaling, arn)
        .unwrap()
        .unwrap();
    assert_eq!(found, cases[3].3["AutoScalingConfiguration"]);
    assert_eq!(
        associated(&db, REGION, arn, 1793966400000).unwrap(),
        cases[2].3["AutoScalingConfigurationSummaryList"][0]["HasAssociatedService"]
            .as_bool()
            .unwrap()
    );
    let tx = db.transaction().unwrap();
    check_delete(&tx, REGION, arn, 1793966400000).unwrap();
    assert_eq!(
        tx.execute(
            "DELETE FROM aws_catalog_resources WHERE arn=? AND generation=1",
            [arn]
        )
        .unwrap(),
        1
    );
    tx.commit().unwrap();
    drop(db);
    let db = Connection::open(file.path()).unwrap();
    assert_eq!(
        stored(&db, REGION, ACCOUNT, Configuration::Scaling, arn).unwrap(),
        None
    );
    assert_eq!(cases[4].3["AutoScalingConfiguration"]["Status"], "INACTIVE");
    assert_eq!(cases[5].3["AutoScalingConfigurationSummaryList"], json!([]));
}

#[test]
fn stored_default_has_priority_and_switching_back_releases_the_reference() {
    use super::{apply_scaling, default_scaling};
    let file = tempfile::NamedTempFile::new().unwrap();
    let db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    let base =
        "arn:aws:apprunner:us-east-1:000000000000:autoscalingconfiguration/DefaultConfiguration";
    let builtin = default_scaling(REGION, ACCOUNT);
    let full = builtin["AutoScalingConfigurationArn"].as_str().unwrap();
    assert_eq!(full, format!("{base}/1/1fbdc679a5bebd726507716f765fe6ab"));
    let id = "0123456789abcdef0123456789abcdef";
    let own = format!("{base}/1/{id}");
    let doc = json!({"Status":"ACTIVE","AutoScalingConfigurationArn":own,"AutoScalingConfigurationName":"DefaultConfiguration","AutoScalingConfigurationRevision":1,"CreatedAt":"2026-11-06T12:00:00Z"});
    db.execute("INSERT INTO aws_catalog_resources VALUES('apprunner',?,'autoScalingConfiguration','',?,'DefaultConfiguration',?,?,'{}',1,1)",params![REGION,id,own,doc.to_string()]).unwrap();
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let tx = db.transaction().unwrap();
    let mut service = json!({"ServiceName":"demo"});
    for reference in [base, &format!("{base}/1"), &own] {
        apply_scaling(&tx, REGION, ACCOUNT, reference, &mut service).unwrap();
        assert_eq!(service["AutoScalingConfigurationArn"], own);
        assert_eq!(
            service["AutoScalingConfigurationSummary"]["CreatedAt"],
            doc["CreatedAt"]
        );
    }
    let before = service.clone();
    assert!(matches!(
        apply_scaling(&tx, REGION, ACCOUNT, &format!("{base}/2"), &mut service),
        Err(Error::InvalidRequest(_))
    ));
    assert_eq!(service, before);
    apply_scaling(&tx, REGION, ACCOUNT, full, &mut service).unwrap();
    assert_eq!(service, json!({"ServiceName":"demo"}));
    tx.execute(
        "UPDATE aws_catalog_resources SET tags='[]' WHERE arn=?",
        [&own],
    )
    .unwrap();
    assert_eq!(
        apply_scaling(&tx, REGION, ACCOUNT, base, &mut service),
        Err(Error::Storage)
    );
    assert_eq!(service, json!({"ServiceName":"demo"}));
    tx.rollback().unwrap();
}

// The Go HTTP encoder converts RFC3339 metadata into Unix seconds.
// Bring just these timestamps back to their internal representation.
fn stored_times(value: &mut Value) {
    match value {
        Value::Object(map) => {
            for (key, v) in map {
                if matches!(
                    key.as_str(),
                    "CreatedAt" | "UpdatedAt" | "DeletedAt" | "StartedAt" | "EndedAt"
                ) {
                    let ts =
                        time::OffsetDateTime::from_unix_timestamp(v.as_i64().unwrap()).unwrap();
                    *v = ts
                        .format(&time::format_description::well_known::Rfc3339)
                        .unwrap()
                        .into();
                } else {
                    stored_times(v);
                }
            }
        }
        Value::Array(items) => items.iter_mut().for_each(stored_times),
        _ => {}
    }
}

fn seed_services(db: &mut Connection) {
    use super::service::settings;
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))
        .unwrap();
    let tx = db.transaction().unwrap();
    let input = json!({"InstanceConfiguration":{"Cpu":"2 vCPU","Memory":"4 GB"},
        "HealthCheckConfiguration":{"Protocol":"HTTP","Path":"/ready"},"NetworkConfiguration":{}});
    for (index, line) in include_str!("apprunner_lifecycle.jsonl")
        .lines()
        .take(2)
        .enumerate()
    {
        let expected: Value = serde_json::from_str(line).unwrap();
        let id = expected["ServiceId"].as_str().unwrap();
        let arn = expected["ServiceArn"].as_str().unwrap();
        let name = expected["ServiceName"].as_str().unwrap();
        let base = json!({"ServiceName":name,"ServiceArn":arn,"ServiceId":id,"ServiceUrl":"local.example.invalid","CreatedAt":"2026-11-06T11:58:00Z"});
        let doc = settings(&tx, REGION, ACCOUNT, &base, &input).unwrap();
        assert_eq!(doc, expected);
        tx.execute("INSERT INTO aws_catalog_resources VALUES('apprunner',?,'service','',?,?,?,?, '{}',?,1)",params![REGION,id,name,arn,doc.to_string(),index as i64+1]).unwrap();
        tx.execute(
            "INSERT INTO aws_apprunner_operations VALUES(?,1,?,'PAUSE_SERVICE',1793966395000)",
            [arn, id],
        )
        .unwrap();
    }
    tx.commit().unwrap();
}

// Captured using two paused records in the Go catalog. No deployment is
// started. Pass the operation ID from the Go fixture as the host-generated ID.
#[test]
fn paused_services_match_go_before_and_after_delete() {
    let file = tempfile::NamedTempFile::new().unwrap();
    seed_services(&mut Connection::open(file.path()).unwrap());
    let steps: Vec<_> = include_str!("apprunner_lifecycle.jsonl")
        .lines()
        .skip(2)
        .collect();
    assert_eq!(steps.len(), 7);
    for line in steps {
        let (now, op, input, code, mut expected): (i64, String, Value, u16, Value) =
            serde_json::from_str(line).unwrap();
        assert_eq!(code, 200);
        let mut db = Connection::open(file.path()).unwrap();
        let mut service = Services {
            db: &mut db,
            region: REGION,
            account: ACCOUNT,
            now_ms: now,
        };
        let arn = input["ServiceArn"].as_str().unwrap_or("*");
        let check =
            |action: &str, target: &str| action == format!("apprunner:{op}") && target == arn;
        let result = match op.as_str() {
            "ListServices" => service.list(&input, check),
            "DescribeService" => service.describe(arn, check),
            "DeleteService" => {
                service.delete(arn, expected["OperationId"].as_str().unwrap(), check)
            }
            _ => panic!("unexpected fixture operation"),
        };
        stored_times(&mut expected);
        assert_eq!(result, Ok(expected), "{op} at {now}");
    }
}

#[test]
fn pending_deployment_and_delete_are_not_completed_early() {
    use super::service::settings;
    let mut db = Connection::open_in_memory().unwrap();
    seed_services(&mut db);
    let arn =
        "arn:aws:apprunner:us-east-1:000000000000:service/demo/00000000000000000000000000000001";
    let tx = db.transaction().unwrap();
    let original = json!({"ServiceArn":arn});
    for bad in [
        json!({"InstanceConfiguration":{"Cpu":"2 vCPU","Memory":"2 GB"}}),
        json!({"NetworkConfiguration":{"EgressConfiguration":{"EgressType":"VPC"}}}),
        json!({"ObservabilityConfiguration":{"ObservabilityEnabled":true}}),
    ] {
        assert!(settings(&tx, REGION, ACCOUNT, &original, &bad).is_err());
    }
    tx.execute(
        "INSERT INTO aws_apprunner_operations VALUES(?,2,'pending','UPDATE_SERVICE',1793966400000)",
        [arn],
    )
    .unwrap();
    tx.execute(
        "INSERT INTO aws_apprunner_deployments(operation_id) VALUES('pending')",
        [],
    )
    .unwrap();
    tx.commit().unwrap();
    let mut service = Services {
        db: &mut db,
        region: REGION,
        account: ACCOUNT,
        now_ms: 1793966410000,
    };
    assert_eq!(service.list(&json!({}), |_, _| false), Err(Error::Denied));
    assert_eq!(
        service.delete(arn, "denied", |_, _| false),
        Err(Error::Denied)
    );
    let read = |a: &str, t: &str| a == "apprunner:DescribeService" && t == arn;
    let remove = |a: &str, t: &str| a == "apprunner:DeleteService" && t == arn;
    assert_eq!(
        service.describe(arn, read).unwrap()["Service"]["Status"],
        "OPERATION_IN_PROGRESS"
    );
    assert!(matches!(
        service.delete(arn, "early", remove),
        Err(Error::InvalidState(_))
    ));
    service.db.execute("UPDATE aws_apprunner_deployments SET ended_ms=1793966409000,failed=1 WHERE operation_id='pending'",[]).unwrap();
    assert_eq!(
        service.describe(arn, read).unwrap()["Service"]["Status"],
        "CREATE_FAILED"
    );
    service.delete(arn, "delete", remove).unwrap();
    service.now_ms += 2999;
    assert!(matches!(
        service.delete(arn, "twice", remove),
        Err(Error::InvalidState(_))
    ));
    service.now_ms += 1;
    assert_eq!(
        service.describe(arn, read).unwrap()["Service"]["Status"],
        "DELETED"
    );
    assert_eq!(
        service
            .db
            .query_row(
                "SELECT count(*) FROM aws_apprunner_operations WHERE service_arn=?",
                [arn],
                |r| r.get::<_, i64>(0)
            )
            .unwrap(),
        3
    );
}

#[test]
fn failed_delete_keeps_history_and_success_retains_latest_hundred() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    seed_services(&mut db);
    let arn =
        "arn:aws:apprunner:us-east-1:000000000000:service/demo/00000000000000000000000000000001";
    let tx = db.transaction().unwrap();
    for seq in 2..=100 {
        tx.execute(
            "INSERT INTO aws_apprunner_operations VALUES(?,?,?,'PAUSE_SERVICE',1793966395000)",
            params![arn, seq, format!("pause-{seq}")],
        )
        .unwrap();
    }
    tx.commit().unwrap();
    let remove = |a: &str, t: &str| a == "apprunner:DeleteService" && t == arn;
    let range = |db: &Connection| {
        db.query_row(
            "SELECT min(seq),max(seq),count(*) FROM aws_apprunner_operations WHERE service_arn=?",
            [arn],
            |r| {
                Ok((
                    r.get::<_, i64>(0)?,
                    r.get::<_, i64>(1)?,
                    r.get::<_, i64>(2)?,
                ))
            },
        )
        .unwrap()
    };
    db.execute_batch("CREATE TEMP TRIGGER refuse_prune BEFORE DELETE ON aws_apprunner_operations BEGIN SELECT RAISE(ABORT,'fixture'); END;").unwrap();
    let mut service = Services {
        db: &mut db,
        region: REGION,
        account: ACCOUNT,
        now_ms: 1793966400000,
    };
    assert_eq!(service.delete(arn, "delete", remove), Err(Error::Storage));
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    assert_eq!(range(&db), (1, 100, 100));
    let mut service = Services {
        db: &mut db,
        region: REGION,
        account: ACCOUNT,
        now_ms: 1793966400000,
    };
    service.delete(arn, "delete", remove).unwrap();
    assert_eq!(range(&db), (2, 101, 100));
}

// Test substitute for the shared catalog writer. Preserve tags and sequence on update.
fn persist(tx: &Connection, doc: &Value, tags: Option<&Value>) -> Result<(), Error> {
    let arn = doc["ServiceArn"].as_str().unwrap();
    if let Some(tags) = tags {
        tx.execute(
            "INSERT INTO aws_catalog_resources VALUES('apprunner',?,'service','',?,?,?,?,?,3,1)",
            params![
                REGION,
                doc["ServiceId"].as_str(),
                doc["ServiceName"].as_str(),
                arn,
                doc.to_string(),
                tags.to_string()
            ],
        )?;
    } else {
        assert_eq!(
            tx.execute(
                "UPDATE aws_catalog_resources SET document=? WHERE arn=?",
                (doc.to_string(), arn)
            )?,
            1
        );
    }
    Ok(())
}

const DEMO: &str =
    "arn:aws:apprunner:us-east-1:000000000000:service/demo/00000000000000000000000000000001";

// Go catalog JSON 1.0 responses with the same two paused rows as the delete
// test. Both runs inject identical completion records, never run a worker.
#[test]
fn operations_match_go_across_reopens() {
    let file = tempfile::NamedTempFile::new().unwrap();
    seed_services(&mut Connection::open(file.path()).unwrap());
    let steps: Vec<_> = include_str!("apprunner_operations.jsonl").lines().collect();
    assert_eq!(steps.len(), 17);
    for (index, line) in steps.into_iter().enumerate() {
        let (now, op, input, code, mut expected): (i64, String, Value, u16, Value) =
            serde_json::from_str(line).unwrap();
        let mut db = Connection::open(file.path()).unwrap();
        let arn = input["ServiceArn"]
            .as_str()
            .unwrap_or("arn:aws:apprunner:us-east-1:000000000000:service/local-demo/*");
        if index == 11 {
            let tags: String = db
                .query_row(
                    "SELECT tags FROM aws_catalog_resources WHERE arn=?",
                    [arn],
                    |r| r.get(0),
                )
                .unwrap();
            assert_eq!(
                serde_json::from_str::<Value>(&tags).unwrap(),
                json!({"env":"local"})
            );
        }
        if matches!(index, 9 | 12 | 15) {
            let seq = match index {
                9 => 1,
                12 => 2,
                _ => 4,
            };
            assert_eq!(db.execute("UPDATE aws_apprunner_deployments SET ended_ms=?,failed=? WHERE operation_id=(SELECT id FROM aws_apprunner_operations WHERE service_arn=? AND seq=?)",params![now,index==9,arn,seq]).unwrap(),1);
        }
        let mut service = Services {
            db: &mut db,
            region: REGION,
            account: ACCOUNT,
            now_ms: now,
        };
        let check = |a: &str, t: &str| a == format!("apprunner:{op}") && t == arn;
        let id = expected["OperationId"].as_str().unwrap_or("unused");
        let result = match op.as_str() {
            "CreateService" => service.configure(
                &input,
                Some(
                    expected["Service"]["ServiceId"]
                        .as_str()
                        .unwrap_or("00000000000000000000000000000003"),
                ),
                id,
                check,
                persist,
            ),
            "UpdateService" => service.configure(&input, None, id, check, persist),
            "ListOperations" => service.operations(&input, check),
            "DescribeService" => service.describe(arn, check),
            "PauseService" | "ResumeService" | "StartDeployment" => {
                service.transition(&op, arn, id, check)
            }
            _ => panic!("unexpected operation"),
        };
        stored_times(&mut expected);
        match result {
            Ok(value) => assert_eq!((code, expected), (200, value), "step {index}: {op}"),
            Err(Error::InvalidState(msg)) => assert_eq!(
                (code, expected),
                (400, json!({"Message":msg,"__type":"InvalidStateException"}))
            ),
            Err(Error::InvalidConfiguration(msg)) => assert_eq!(
                (code, expected),
                (
                    400,
                    json!({"Message":msg,"__type":"InvalidRequestException"})
                )
            ),
            Err(e) => panic!("{op} {e:?}"),
        }
    }
}

#[test]
fn configuration_preserves_live_version_and_is_atomic() {
    let file = tempfile::NamedTempFile::new().unwrap();
    let mut db = Connection::open(file.path()).unwrap();
    seed_services(&mut db);
    db.execute("UPDATE aws_catalog_resources SET document=json_set(document,'$._instance',json('{}')) WHERE arn=?",[DEMO]).unwrap();
    db.execute(
        "UPDATE aws_apprunner_operations SET type='CREATE_SERVICE' WHERE service_arn=?",
        [DEMO],
    )
    .unwrap();
    let mut service = Services {
        db: &mut db,
        region: REGION,
        account: ACCOUNT,
        now_ms: 1793966400000,
    };
    let update = |a: &str, t: &str| a == "apprunner:UpdateService" && t == DEMO;
    let mut input = json!({"ServiceArn":DEMO});
    assert!(matches!(
        service.configure(&input, None, "empty", update, persist),
        Err(Error::InvalidRequest(_))
    ));
    input["AutoScalingConfigurationArn"] =
        "arn:aws:apprunner:us-east-1:000000000000:autoscalingconfiguration/demo".into();
    assert_eq!(
        service.configure(&input, None, "denied", update, persist),
        Err(Error::Denied)
    );
    input = json!({"ServiceArn":DEMO,"SourceConfiguration":{"ImageRepository":{"ImageIdentifier":"000000000000.dkr.ecr.us-east-1.amazonaws.com/demo:local","ImageRepositoryType":"ECR","ImageConfiguration":{"Port":"0"}},"AuthenticationConfiguration":{"AccessRoleArn":"arn:aws:iam::000000000000:role/local"}},"InstanceConfiguration":{}});
    assert!(matches!(
        service.configure(&input, None, "port", update, persist),
        Err(Error::InvalidRequest(_))
    ));
    input["SourceConfiguration"]["ImageRepository"]["ImageConfiguration"]["Port"] = "9000".into();
    service.db.execute_batch("CREATE TEMP TRIGGER refuse_pending BEFORE INSERT ON aws_apprunner_deployments BEGIN SELECT RAISE(ABORT,'fixture'); END;").unwrap();
    assert_eq!(
        service.configure(&input, None, "failed", update, persist),
        Err(Error::Storage)
    );
    drop(db);
    let mut db = Connection::open(file.path()).unwrap();
    let mut service = Services {
        db: &mut db,
        region: REGION,
        account: ACCOUNT,
        now_ms: 1793966400000,
    };
    let read = |a: &str, t: &str| a == "apprunner:ListOperations" && t == DEMO;
    assert_eq!(
        service.operations(&input, read).unwrap()["OperationSummaryList"]
            .as_array()
            .unwrap()
            .len(),
        1
    );
    let got = service
        .configure(&input, None, "new", update, persist)
        .unwrap();
    assert_eq!(
        got["Service"]["SourceConfiguration"]["AutoDeploymentsEnabled"],
        true
    );
    assert_eq!(got["Service"]["InstanceConfiguration"]["Cpu"], "1 vCPU");
    assert!(got["Service"].get("_rollback").is_none());
    let text: String = db
        .query_row(
            "SELECT document FROM aws_catalog_resources WHERE arn=?",
            [DEMO],
            |r| r.get(0),
        )
        .unwrap();
    let saved: Value = serde_json::from_str(&text).unwrap();
    assert_eq!(saved["_rollback"]["InstanceConfiguration"]["Cpu"], "2 vCPU");
    assert!(saved["_rollback"].get("SourceConfiguration").is_none());
}
