use super::*;
fn seed(
    db: &Connection,
    service: &str,
    kind: &str,
    parent: &str,
    id: &str,
    path: &str,
    doc: Value,
) {
    let tx = db.unchecked_transaction().unwrap();
    let row = Row {
        service: service.into(),
        region: "us-east-1".into(),
        kind: kind.into(),
        parent: parent.into(),
        name: id.into(),
        id: id.into(),
        arn: format!("arn:aws:{service}:us-east-1:000000000000:{path}"),
        document: crate::attach::document(&doc).unwrap(),
        seq: write::next_seq(&tx).unwrap(),
        ..Default::default()
    };
    write::insert_row(&tx, &row).unwrap();
    tx.commit().unwrap();
}

#[cfg(any(feature = "all-services", feature = "service-frauddetector"))]
#[test]
fn saved_models_and_detector_drafts() {
    let db = store::testing::db();
    let service = "frauddetector";
    seed(
        &db,
        service,
        "eventType",
        "",
        "sample",
        "event-type/sample",
        json!({"name":"sample"}),
    );
    seed(
        &db,
        service,
        "rule",
        "demo",
        "ref/1",
        "rule/demo/ref/1",
        json!({"ruleId":"ref","ruleVersion":"1","detectorId":"demo"}),
    );
    let mut send = with_metadata(service, db);
    send(
        "POST",
        "PutDetector",
        json!({"detectorId":"demo","eventTypeName":"absent"}),
        400,
    );
    send(
        "POST",
        "PutDetector",
        json!({"detectorId":"demo","eventTypeName":"sample"}),
        200,
    );
    send(
        "POST",
        "PutDetector",
        json!({"detectorId":"demo","eventTypeName":"sample","description":"saved"}),
        200,
    );
    assert_eq!(
        send("POST", "GetDetectors", json!({"detectorId":"demo"}), 200)["detectors"][0]["description"],
        "saved"
    );
    let model =
        json!({"modelId":"example","modelType":"ONLINE_FRAUD_INSIGHTS","eventTypeName":"sample"});
    send("POST", "CreateModel", model.clone(), 200);
    send("POST", "CreateModel", model, 400);
    send(
        "POST",
        "UpdateModel",
        json!({"modelId":"example","modelType":"ONLINE_FRAUD_INSIGHTS","description":"current"}),
        200,
    );
    send("POST", "GetModels", json!({"modelId":"example"}), 400);
    assert_eq!(
        send("POST", "GetModels", json!({}), 200)["models"][0]["description"],
        "current"
    );
    let rule = json!({"detectorId":"demo","ruleId":"ref","ruleVersion":"1"});
    send(
        "POST",
        "CreateDetectorVersion",
        json!({"detectorId":"demo","rules":[rule,rule]}),
        400,
    );
    let created = send(
        "POST",
        "CreateDetectorVersion",
        json!({"detectorId":"demo","rules":[rule]}),
        200,
    );
    assert_eq!(created["detectorVersionId"], "1");
    assert_eq!(created["status"], "DRAFT");
    let mut key = json!({"detectorId":"demo","detectorVersionId":"1"});
    send(
        "POST",
        "UpdateDetectorVersion",
        json!({"detectorId":"demo","detectorVersionId":"1","rules":[rule],"externalModelEndpoints":[],"modelVersions":[],"ruleExecutionMode":"ALL_MATCHED"}),
        200,
    );
    key["description"] = json!("updated");
    send("POST", "UpdateDetectorVersionMetadata", key.clone(), 200);
    key.as_object_mut().unwrap().remove("description");
    let got = send("POST", "GetDetectorVersion", key, 200);
    assert_eq!(got["rules"], json!([rule]));
    assert_eq!(got["ruleExecutionMode"], "ALL_MATCHED");
    assert_eq!(
        send(
            "POST",
            "DescribeDetector",
            json!({"detectorId":"demo"}),
            200
        )["detectorVersionSummaries"][0]["description"],
        "updated"
    );
}

#[cfg(any(feature = "all-services", feature = "service-backup"))]
#[test]
fn saved_vault_plan_versions_and_tags() {
    let db = store::testing::db();
    let id = "11111111-2222-3333-4444-555555555555";
    let arn = format!("arn:aws:backup:us-east-1:000000000000:backup-plan:{id}");
    let vault = "arn:aws:backup:us-east-1:000000000000:backup-vault:demo";
    seed(
        &db,
        "backup",
        "backupVault",
        "",
        "demo",
        "backup-vault:demo",
        json!({"BackupVaultName":"demo","BackupVaultArn":vault,"VaultType":"BACKUP_VAULT","CreationDate":"1970-01-01T00:00:00Z"}),
    );
    let plan = |name| json!({"BackupPlanName":name,"Rules":[{"RuleName":"saved","TargetBackupVaultName":"demo"}]});
    seed(
        &db,
        "backup",
        "backupPlan",
        "",
        id,
        &format!("backup-plan:{id}"),
        json!({"BackupPlan":plan("current"),"VersionId":"second","CreationDate":"1970-01-01T00:00:02Z"}),
    );
    for (seq, version, name) in [(1, "first", "previous"), (2, "second", "current")] {
        db.execute(
            "INSERT INTO aws_backup_plan_versions VALUES(?1,?2,?3,?4,?5)",
            (&arn, version, plan(name).to_string(), seq * 1000, seq),
        )
        .unwrap();
    }
    let mut send = with_metadata("backup", db);
    assert_eq!(
        send("GET", "/backup-vaults/demo", Value::Null, 200)["NumberOfRecoveryPoints"],
        0
    );
    assert_eq!(
        send("GET", "/backup-vaults/", Value::Null, 200)["BackupVaultList"][0]["BackupVaultArn"],
        vault
    );
    send("GET", "/backup-vaults/missing", Value::Null, 400);
    let path = format!("/backup/plans/{id}/");
    assert_eq!(
        send("GET", &path, Value::Null, 200)["BackupPlan"]["BackupPlanName"],
        "current"
    );
    assert_eq!(
        send("GET", &format!("{path}?versionId=first"), Value::Null, 200)["BackupPlan"]["BackupPlanName"],
        "previous"
    );
    send(
        "GET",
        &format!("{path}?versionId=unknown"),
        Value::Null,
        400,
    );
    send(
        "GET",
        &format!("{path}?MaxScheduledRunsPreview=1"),
        Value::Null,
        400,
    );
    assert_eq!(
        send("GET", "/backup/plans/", Value::Null, 200)["BackupPlansList"][0]["BackupPlanName"],
        "current"
    );
    let versions = send("GET", &format!("{path}versions/"), Value::Null, 200);
    assert_eq!(versions["BackupPlanVersionsList"][0]["VersionId"], "first");
    assert_eq!(
        versions["BackupPlanVersionsList"][1]["BackupPlanName"],
        "current"
    );
    send(
        "GET",
        &format!("{path}versions/?maxResults=1"),
        Value::Null,
        501,
    );
    for target in [vault, &arn] {
        send(
            "POST",
            &format!("/tags/{target}"),
            json!({"Tags":{"demo":"yes"}}),
            200,
        );
        assert_eq!(
            send("GET", &format!("/tags/{target}/"), Value::Null, 200)["Tags"]["demo"],
            "yes"
        );
        send(
            "POST",
            &format!("/untag/{target}"),
            json!({"TagKeyList":["demo"]}),
            200,
        );
        assert_eq!(
            send("GET", &format!("/tags/{target}/"), Value::Null, 200)["Tags"],
            json!({})
        );
    }
}

#[cfg(any(feature = "all-services", feature = "service-frauddetector"))]
#[test]
fn model_pages_and_regional_limit() {
    let db = store::testing::db();
    seed(
        &db,
        "frauddetector",
        "eventType",
        "",
        "example",
        "event-type/example",
        json!({"name":"example"}),
    );
    let mut send = with_metadata("frauddetector", db);
    let model = |n| json!({"modelId":format!("model_{n}"),"modelType":"ONLINE_FRAUD_INSIGHTS","eventTypeName":"example"});
    for n in 0..50 {
        send("POST", "CreateModel", model(n), 200);
    }
    let err = send("POST", "CreateModel", model(50), 400);
    assert_eq!(err["__type"], "ValidationException");
    assert_eq!(err["message"], "A Region holds at most 50 models.");
    let page = send("POST", "GetModels", json!({}), 200);
    assert_eq!(page["models"].as_array().unwrap().len(), 10);
    let token = &page["nextToken"];
    let next = send("POST", "GetModels", json!({"nextToken":token}), 200);
    assert_eq!(next["models"][0]["modelId"], "model_10");
    send(
        "POST",
        "GetModels",
        json!({"nextToken":token,"modelType":"ONLINE_FRAUD_INSIGHTS"}),
        400,
    );
}

#[cfg(any(feature = "all-services", feature = "service-frauddetector"))]
#[test]
fn both_definition_and_event_type_are_required() {
    struct Decisions(Vec<String>);
    impl Policy for Decisions {
        fn decide(
            &mut self,
            _: &str,
            _: &str,
            target: &str,
        ) -> std::result::Result<String, Failure> {
            self.0.push(target.to_owned());
            Ok(if target.ends_with(":event-type/sample") {
                "explicit-deny"
            } else {
                "allowed"
            }
            .into())
        }
    }
    let db = store::testing::db();
    seed(
        &db,
        "frauddetector",
        "eventType",
        "",
        "sample",
        "event-type/sample",
        json!({"name":"sample"}),
    );
    let service = crate::load("frauddetector").unwrap().with_service_checks();
    for op in [
        "UpdateDetectorVersionStatus",
        "CreateRule",
        "GetEventPrediction",
    ] {
        assert!(!supported(&service, op));
    }
    let index = Index::new(vec![service]).unwrap();
    let d = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    for (op, path, body) in [
        (
            "PutDetector",
            "detector/demo",
            json!({"detectorId":"demo","eventTypeName":"sample"}),
        ),
        (
            "CreateModel",
            "model/ONLINE_FRAUD_INSIGHTS/example",
            json!({"modelId":"example","modelType":"ONLINE_FRAUD_INSIGHTS","eventTypeName":"sample"}),
        ),
    ] {
        let mut decisions = Decisions(vec![]);
        let req = Request::post("/")
            .header("x-amz-target", format!("AWSHawksNestServiceFacade.{op}"))
            .header("content-type", "application/x-amz-json-1.1")
            .body(body.to_string().into_bytes())
            .unwrap();
        let rep = d.serve(
            &req,
            "rid",
            &mut Tables {
                rds: Default::default(),
                quota: None,
                objects: None,
                db: &db,
                account: "000000000000",
                now: OffsetDateTime::UNIX_EPOCH,
                entropy: &mut Random(0),
                policy: &mut decisions,
                audit: &mut |_, _| {},
            },
        );
        let prefix = "arn:aws:frauddetector:us-east-1:000000000000:";
        assert_eq!(
            decisions.0,
            [
                format!("{prefix}{path}"),
                format!("{prefix}event-type/sample")
            ]
        );
        assert_eq!(rep.status(), 400);
        assert_eq!(
            serde_json::from_slice::<Value>(rep.body()).unwrap()["__type"],
            "AccessDeniedException"
        );
    }
    for kind in ["detector", "model"] {
        assert_eq!(
            store::read::count_kind(&db, "frauddetector", "us-east-1", kind, "").unwrap(),
            0
        );
    }
}

#[cfg(any(feature = "all-services", feature = "service-backup"))]
#[test]
fn vault_with_points_is_not_reported_empty() {
    let model = crate::load("backup").unwrap().with_service_checks();
    for op in [
        "StartBackupJob",
        "StartRestoreJob",
        "DeleteBackupPlan",
        "DeleteBackupVault",
    ] {
        assert!(!supported(&model, op));
    }
    let db = store::testing::db();
    seed(
        &db,
        "backup",
        "backupVault",
        "",
        "demo",
        "backup-vault:demo",
        json!({"BackupVaultName":"demo"}),
    );
    seed(
        &db,
        "backup",
        "recoveryPoint",
        "demo",
        "sample",
        "recovery-point:sample",
        json!({}),
    );
    let mut send = with_metadata("backup", db);
    send("GET", "/backup-vaults/demo", Value::Null, 501);
    send("GET", "/backup-vaults/", Value::Null, 501);
    send(
        "GET",
        "/tags/arn:aws:backup:us-east-1:000000000000:recovery-point:sample/",
        Value::Null,
        501,
    );
}
