#[path = "../../aws-catalog/src/apprunner_config.rs"]
mod apprunner_config;
use apprunner_config::{
    Configuration, Error, associated, check_delete, check_scaling, check_tags, stored,
};
use rusqlite::{Connection, params};
use serde_json::{Value, json};

const REGION: &str = "us-east-1";
const ACCOUNT: &str = "000000000000";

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
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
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
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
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
    use apprunner_config::{apply_scaling, default_scaling};
    let file = tempfile::NamedTempFile::new().unwrap();
    let db = Connection::open(file.path()).unwrap();
    db.execute_batch(include_str!("../../../generated/schema/default.sql"))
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
