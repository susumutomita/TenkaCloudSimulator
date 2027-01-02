use super::*;
use serde_json::{Value, json};

fn fixture() -> Value {
    serde_json::from_str(include_str!(
        "../../../../../test/fixtures/catalog-query/serializer.json"
    ))
    .unwrap()
}

fn synthetic(data: &Value) -> Model {
    serde_json::from_value(json!({
        "source":{"package":"botocore","version":data["botocore"],"file":"synthetic","sha256":"","license":"Apache-2.0"},
        "metadata":{"apiVersion":"2026-01-01","endpointPrefix":"querysynthetic","protocol":"query","serviceFullName":"QuerySynthetic","serviceId":"QuerySynthetic"},
        "shapes":data["synthetic"]["shapes"],
        "routes":{},
        "operations":{"Echo":{"http":{"method":"POST","requestUri":"/"},"input":"EchoInput","errors":[]}}
    })).unwrap()
}

fn expected(v: &Value) -> Raw {
    match v {
        Value::Null => Raw::Null,
        Value::Bool(b) => Raw::Bool(*b),
        Value::Number(n) => Raw::Number(n.to_string()),
        Value::String(s) => Raw::String(s.clone()),
        Value::Array(a) => Raw::Array(a.iter().map(expected).collect()),
        Value::Object(o) => Raw::Object(o.iter().map(|(k, v)| (k.clone(), expected(v))).collect()),
    }
}

#[test]
fn botocore_serializer_bytes() {
    let data = fixture();
    assert_eq!(data["botocore"], "1.41.6");
    let synthetic = synthetic(&data);
    let mut checked = 0;
    for c in data["cases"].as_array().unwrap() {
        let name = c["model"].as_str().unwrap();
        let service;
        let model = if name == "synthetic" {
            &synthetic
        } else if crate::names().any(|n| n == name) {
            service = crate::load(name).unwrap();
            service.model()
        } else {
            continue;
        };
        let mut form = BTreeMap::<String, Vec<String>>::new();
        for (k, v) in form_urlencoded::parse(c["body"].as_str().unwrap().as_bytes()) {
            form.entry(k.into_owned()).or_default().push(v.into_owned());
        }
        let action = c["operation"].as_str().unwrap();
        assert_eq!(form.remove("Action").unwrap(), [action]);
        assert_eq!(
            form.remove("Version").unwrap(),
            [model.metadata.api_version.as_str()]
        );
        let raw = input(model, &model.operations[action], &form).unwrap();
        let mut params = c["params"].clone();
        // The later typed decoder translates body wire keys to SDK names.
        if name == "synthetic"
            && let Some(v) = params.as_object_mut().unwrap().remove("Renamed")
        {
            params["Alias"] = v;
        }
        assert_eq!(raw, expected(&params), "{name}.{action}");
        checked += 1;
    }
    assert!(checked >= 5);
    if cfg!(feature = "service-rds") {
        assert!(checked >= 12);
    }
    if cfg!(feature = "all-services") {
        assert_eq!(checked, data["cases"].as_array().unwrap().len());
    }
}

fn form(pairs: &[(&str, &str)]) -> BTreeMap<String, Vec<String>> {
    pairs
        .iter()
        .map(|(k, v)| (k.to_string(), vec![v.to_string()]))
        .collect()
}

#[cfg(any(feature = "all-services", feature = "service-ec2"))]
#[test]
fn ec2_lists_use_numbered_serial_names() {
    let service = crate::load("ec2").unwrap();
    let m = service.model();
    let op = &m.operations["DescribeVpcEndpoints"];
    let args = form(&[
        ("Filter.1.Name", "tag:team"),
        ("Filter.1.Value.1", "dev"),
        ("VpcEndpointId.1", "vpce-abc"),
        ("MaxResults", "5"),
    ]);
    assert_eq!(
        input(m, op, &args).unwrap(),
        expected(
            &json!({"Filter":[{"Name":"tag:team","Value":["dev"]}],"VpcEndpointId":["vpce-abc"],"MaxResults":5})
        )
    );
    assert_eq!(
        input(m, op, &form(&[("Filters.1.Name", "x")]))
            .unwrap_err()
            .kind,
        "unsupported"
    );
}

#[test]
fn refuses_unconsumed_or_conflicting_form_fields() {
    let m = synthetic(&fixture());
    let op = &m.operations["Echo"];
    let reject = |pairs: &[(&str, &str)]| input(&m, op, &form(pairs)).unwrap_err().message;
    for path in [
        "Item",
        "Flat.1",
        "Plain.member.0",
        "Plain.member.2",
        "Plain.member.01",
        "Plain.member.one",
        "Name.Sub",
        "Grid.member.1.other",
        "Pairs.Pair.1",
        "Dict.entry.1.Name",
        "FlatDict.1.value.Other",
        "FlatDict.1.key.X",
        "In",
        "Alias.",
    ] {
        assert!(!reject(&[(path, "")]).is_empty());
    }
    assert_eq!(
        reject(&[("Flat", ""), ("Item.1", "x")]),
        "Parameter Flat must be an empty value for an empty list."
    );
    assert_eq!(
        reject(&[("FlatDict.1.key", "a"), ("FlatDict.2.key", "a")]),
        r#"Map entry FlatDict.2 repeats key "a"."#
    );
    assert_eq!(
        reject(&[("Z", ""), ("B.Other", ""), ("B.Unknown", "")]),
        "Unknown parameter B.Other is not part of the official input shape."
    );
    assert_eq!(
        reject(&[("Name", "\0")]),
        "Parameter Name contains characters XML 1.0 cannot carry."
    );
    assert_eq!(
        input(
            &m,
            op,
            &BTreeMap::from([("Name".into(), vec!["x".into(), "y".into()])])
        )
        .unwrap_err()
        .message,
        "Parameter Name must appear once."
    );
    assert!(
        reject(&[(&format!("Node.{}Name", "Child.".repeat(MAX_DEPTH)), "x")])
            .contains("bounded nesting at")
    );
    assert!(reject(&[(&"x.".repeat(2 * MAX_DEPTH + 2), "")]).contains("bounded nesting."));
    let huge = (0..MAX_NODES)
        .map(|n| (format!("Plain.member.{n}"), vec![String::new()]))
        .collect();
    assert!(
        input(&m, op, &huge)
            .unwrap_err()
            .message
            .contains("bounded size")
    );
}
