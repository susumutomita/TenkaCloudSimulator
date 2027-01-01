use super::*;
use crate::route::Index;

#[test]
fn enabled_operations_and_official_route_counts() {
    let expected = [
        ("chime-sdk-voice", 18, 96),
        ("cleanroomsml", 11, 59),
        ("emr-containers", 14, 23),
        ("proton", 13, 87),
        ("textract", 8, 25),
    ];
    let index = Index::new(
        expected
            .iter()
            .rev()
            .map(|(name, _, _)| crate::load(name).unwrap())
            .collect(),
    )
    .unwrap();
    let doc = capabilities(&index);
    let services = doc["services"].as_array().unwrap();
    assert_eq!(services.len(), expected.len());
    for (service, (name, operations, official)) in services.iter().zip(expected) {
        assert_eq!(service["model"], name);
        assert_eq!(service["operations"], operations);
        assert_eq!(service["officialOperations"], official);
    }
}

#[test]
fn partial_service_lists_only_executable_operations() {
    let index = Index::new(vec![
        crate::load("appmesh").unwrap(),
        crate::load("batch").unwrap(),
    ])
    .unwrap();
    let doc = capabilities(&index);
    for s in index.services() {
        let name = &s.definition().model;
        let ready = doc["enabledOperations"][name].as_array().unwrap();
        let pending = doc["unavailableOperations"][name].as_array().unwrap();
        assert_eq!(ready.len() + pending.len(), s.definition().ops.len());
        for op in &s.definition().ops {
            let active = crate::table::supported(s, text(op, "Name"));
            assert_eq!(ready.contains(&op["Name"]), active);
            assert_eq!(pending.contains(&op["Name"]), !active);
        }
    }
    assert!(
        doc["enabledOperations"]["appmesh"]
            .as_array()
            .unwrap()
            .contains(&serde_json::json!("CreateMesh"))
    );
    assert!(
        doc["unavailableOperations"]["appmesh"]
            .as_array()
            .unwrap()
            .contains(&serde_json::json!("CreateVirtualService"))
    );
    assert!(
        doc["enabledOperations"]["batch"]
            .as_array()
            .unwrap()
            .contains(&serde_json::json!("ListSchedulingPolicies"))
    );
    assert!(
        doc["unavailableOperations"]["batch"]
            .as_array()
            .unwrap()
            .contains(&serde_json::json!("CreateSchedulingPolicy"))
    );
}

#[test]
fn implicit_workflows_are_not_generic_table_operations() {
    let explorer = crate::load("resource-explorer-2")
        .unwrap()
        .attach(&crate::attach::own("resource-explorer-2"))
        .unwrap();
    assert!(explorer.whole("UpdateIndexType").is_some());
    let (enabled, unavailable) = advertised(&explorer);
    assert!(enabled.contains(&"UpdateIndexType") && !unavailable.contains(&"UpdateIndexType"));

    for (model, name) in [
        ("sesv2", "TestRenderEmailTemplate"),
        ("scheduler", "GetScheduleGroup"),
        ("firehose", "DescribeDeliveryStream"),
        ("appconfig", "DeleteEnvironment"),
        ("resource-explorer-2", "UpdateIndexType"),
        ("timestream-write", "DescribeEndpoints"),
        ("route53-recovery-control-config", "CreateCluster"),
        ("firehose", "ListDeliveryStreams"),
        ("ecs", "DescribeTaskDefinition"),
        ("ecs", "DeregisterTaskDefinition"),
        ("ecs", "ListTaskDefinitions"),
        ("medical-imaging", "ListDatastores"),
        ("mediapackage", "DescribeChannel"),
        ("codeguruprofiler", "CreateProfilingGroup"),
    ] {
        let s = crate::load(model).unwrap();
        let (enabled, unavailable) = advertised(&s);
        assert!(
            !enabled.contains(&name) && unavailable.contains(&name),
            "{model}.{name}"
        );
    }
}
