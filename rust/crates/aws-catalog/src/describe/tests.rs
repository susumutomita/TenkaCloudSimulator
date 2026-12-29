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
