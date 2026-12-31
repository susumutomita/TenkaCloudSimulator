use super::*;
use serde_json::json;

fn fixture() -> Model {
    serde_json::from_value(json!({
        "source":{"package":"botocore","version":"fixture","file":"","license":"","sha256":"0".repeat(64)},
        "metadata":{"apiVersion":"1","endpointPrefix":"sample","serviceId":"sample","serviceFullName":"sample","protocol":"json"},
        "operations":{},"routes":{},
        "shapes":{
            "Text":{"type":"string"},
            "Number":{"type":"integer"},
            "Map":{"type":"map","key":{"shape":"Text"},"value":{"shape":"Text"}},
            "Other":{"type":"map","key":{"shape":"Text"},"value":{"shape":"Number"}},
            "Pair":{"type":"structure","members":{"Key":{"shape":"Text"},"Value":{"shape":"Text"}}},
            "Pairs":{"type":"list","member":{"shape":"Pair"}},
            "Data":{"type":"structure","members":{
                "Tags":{"shape":"Other"},"TagList":{"shape":"Map"},"tags":{"shape":"Pairs"},
                "AddedTags":{"shape":"Pairs"},"Active":{"shape":"Map"},"ExtraTAGS":{"shape":"Map"}
            }}
        }
    })).unwrap()
}
fn string(s: &str) -> Raw {
    Raw::String(s.into())
}
fn pair(k: &str, v: &str) -> Raw {
    Raw::Object([("Key".into(), string(k)), ("Value".into(), string(v))].into())
}
#[test]
fn exact_names_precede_sorted_matching_aliases() {
    let mut m = fixture();
    assert!(!is_tag_shape(&m, "Other"));
    assert_eq!(tag_member(&m, "Data"), "tags");
    for (remove, want) in [
        ("tags", "TagList"),
        ("TagList", "AddedTags"),
        ("AddedTags", "ExtraTAGS"),
        ("ExtraTAGS", ""),
    ] {
        m.shapes.get_mut("Data").unwrap().members.remove(remove);
        assert_eq!(tag_member(&m, "Data"), want);
    }
}
#[test]
fn list_spellings_and_map_round_trip() {
    let mut m = fixture();
    let tags = Tags::from([("a".into(), "first".into()), ("界".into(), "".into())]);
    for (k, v) in [
        ("Key", "Value"),
        ("key", "value"),
        ("TagKey", "TagValue"),
        ("tagKey", "tagValue"),
    ] {
        m.shapes.get_mut("Pair").unwrap().members =
            serde_json::from_value(json!({(k):{"shape":"Text"},(v):{"shape":"Text"}})).unwrap();
        assert_eq!(tag_like(&m, "Pairs"), ("list", k, v));
        let raw = render_tags(&m, "Pairs", &tags);
        assert_eq!(tags_from(&m, "Pairs", &raw), tags);
    }
    assert_eq!(tags_from(&m, "Map", &render_tags(&m, "Map", &tags)), tags);
    assert_eq!(render_tags(&m, "Pairs", &Tags::new()), Raw::Array(vec![]));
    assert_eq!(
        render_tags(&m, "Map", &Tags::new()),
        Raw::Object(BTreeMap::new())
    );
    m.shapes.get_mut("Pair").unwrap().members.insert(
        "extra".into(),
        serde_json::from_value(json!({"shape":"Text"})).unwrap(),
    );
    assert!(!is_tag_shape(&m, "Pairs"));
}
#[test]
fn duplicates_overwrite_and_output_order_uses_logical_key() {
    let m = fixture();
    let raw = Raw::Array(vec![
        pair("z", "before"),
        Raw::Object([("Key".into(), string("a"))].into()),
        pair("z", "after"),
    ]);
    let tags = tags_from(&m, "Pairs", &raw);
    assert_eq!(
        render_tags(&m, "Pairs", &tags),
        Raw::Array(vec![pair("a", ""), pair("z", "after")])
    );
}
#[cfg(any(feature = "all-services", feature = "service-ec2"))]
#[test]
fn ec2_specifications_merge_in_input_order() {
    let svc = crate::load("ec2").unwrap();
    let model = svc.model();
    assert_eq!(
        tag_like(model, "TagSpecificationList"),
        ("specifications", "TagList", "")
    );
    let spec = |kind: &str, tags: Vec<Raw>| {
        Raw::Object(
            [
                ("ResourceType".into(), string(kind)),
                ("Tags".into(), Raw::Array(tags)),
            ]
            .into(),
        )
    };
    let raw = Raw::Array(vec![
        spec("instance", vec![pair("a", "1"), pair("b", "2")]),
        Raw::Object([("ResourceType".into(), string("subnet"))].into()),
        spec("volume", vec![pair("a", "3")]),
    ]);
    let tags = tags_from(model, "TagSpecificationList", &raw);
    assert_eq!(
        render_tags(model, "TagList", &tags),
        Raw::Array(vec![pair("a", "3"), pair("b", "2")])
    );
}
#[cfg(feature = "all-services")]
#[test]
fn service_specific_limits_after_merge() {
    for (name, max) in [
        ("rds", 50),
        ("cleanrooms", 200),
        ("controltower", 200),
        ("network-security-manager", 200),
    ] {
        let svc = crate::load(name).unwrap();
        let mut tags: Tags = (0..max).map(|n| (n.to_string(), String::new())).collect();
        assert!(check_limit(&svc, &tags).is_ok());
        tags.insert("extra".into(), String::new());
        let err = check_limit(&svc, &tags).unwrap_err();
        assert_eq!(err.kind, "tags");
        assert_eq!(
            err.message,
            format!("At most {max} tags are supported per resource.")
        );
    }
}
