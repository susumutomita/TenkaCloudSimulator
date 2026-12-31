use crate::{model::Model, raw::Raw, route::Index, value};
use std::collections::BTreeMap;

fn accepts(model: &Model, shape: &str, text: &str) -> bool {
    value::decode(
        model,
        shape,
        &Raw::String(text.into()),
        shape,
        &BTreeMap::new(),
    )
    .is_ok()
}

#[test]
fn queryable_shapes_are_corrected_only_when_bound() {
    for (service, shape, yes, no) in [
        (
            "managedblockchain",
            "ArnString",
            "arn:aws:managedblockchain:us-east-1::networks/n",
            "arn:aws:managedblockchain:us-east-1::",
        ),
        ("marketplace-catalog", "NextToken", "a/b==", "界"),
        (
            "marketplace-catalog",
            "EntityType",
            "SaaSProduct@1.0",
            "SaaSProduct@1",
        ),
        (
            "marketplace-catalog",
            "ChangeName",
            "CreateOffer",
            "Create-Offer",
        ),
        ("appsync", "MappingTemplate", "first\nsecond", ""),
        (
            "ivs",
            "ResourceArn",
            "arn:aws:ivs:us-east-1:123456789012:channel/demo",
            "arn:aws:ivs:us-east-1:123456789012:/demo",
        ),
        (
            "ivs-realtime",
            "ResourceArn",
            "arn:aws:ivs:us-east-1:123456789012:stage/demo",
            "arn:aws:ivs:us-east-1:123456789012:Stage/demo",
        ),
        (
            "ivschat",
            "ResourceArn",
            "arn:aws:ivschat:us-east-1:123456789012:room/demo",
            "arn:aws:ivschat:us-east-1:123456789012:room/",
        ),
        ("forecast", "Frequency", "15H", "0H"),
        (
            "codeguru-reviewer",
            "Arn",
            "arn:aws:codeguru-reviewer:us-east-1:123456789012:association:demo:code-review:id",
            "arn:aws:codeguru-reviewer:us-east-1:123456789012:association:界",
        ),
    ] {
        if !cfg!(feature = "all-services") && !crate::names().any(|n| n == service) {
            continue;
        }
        let source = crate::load(service).unwrap();
        assert!(
            !accepts(source.model(), shape, yes),
            "{service} {shape} source"
        );
        let index = Index::new(vec![source]).unwrap();
        let model = index.services()[0].model();
        assert!(accepts(model, shape, yes), "{service} {shape} {yes}");
        assert!(!accepts(model, shape, no), "{service} {shape} {no}");
    }
}

#[cfg(any(feature = "all-services", feature = "service-forecast"))]
#[test]
fn forecast_overrides_only_two_role_references_and_the_filter_value() {
    let source = crate::load("forecast").unwrap();
    let n = source.model().shapes.len();
    let index = Index::new(vec![source]).unwrap();
    let model = index.services()[0].model();
    assert_eq!(model.shapes.len(), n + 2);
    for name in ["S3Config", "EncryptionConfig"] {
        assert_eq!(
            model.shapes[name].members["RoleArn"].shape,
            "ForecastIAMRoleArn"
        );
    }
    assert_eq!(
        model.shapes["Filter"].members["Value"].shape,
        "ForecastFilterValue"
    );
    let role = "arn:aws:iam::123456789012:role/demo";
    assert!(!accepts(model, "Arn", role));
    assert!(accepts(model, "ForecastIAMRoleArn", role));
    assert!(!accepts(
        model,
        "ForecastIAMRoleArn",
        "arn:aws١:iam::123456789012:role/demo"
    ));
    assert!(accepts(model, "ForecastFilterValue", "ACTIVE"));
    assert!(!accepts(model, "ForecastFilterValue", &"x".repeat(257)));
}
