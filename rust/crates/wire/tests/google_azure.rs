// Exercise the adapter independently while the shared wire exports are integrated.
use tenka_sim_wire::local;
#[path = "../src/google_azure_json.rs"]
mod google_azure_json;
use google_azure_json::{Protocol::*, Shape::*};

#[test]
fn strict_objects_before_projection() {
    let fields = [
        ("pageSize", Integer),
        ("tags", Map(&Text)),
        ("items", List(&Object(&[("enabled", Boolean)]))),
        ("any", Any),
    ];
    for p in [Google, Azure] {
        for raw in [
            r#"{"pageSize":1,"PAGEſIZE":2}"#,
            r#"{"pageSize":1,"page\u0053ize":2}"#,
            r#"{"items":[{"enabled":true,"Enabled":false}]}"#,
            r#"{"items":[{"other":1}]}"#,
            r#"{"any":[{"b":1,"B":2}]}"#,
            r#"{"tags":{"x":"1","x":"2"}}"#,
            "[]",
            "{}{}",
            "null",
            r#"{"pageSize":"3"}"#,
        ] {
            assert!(p.object(raw.as_bytes(), "m", &fields).is_err(), "{raw}");
        }
        assert_eq!(
            p.object(br#"{"PAGESIZE":3}"#, "m", &fields).unwrap()["pageSize"],
            3
        );
        assert_eq!(
            p.object(br#"{"any":{"b":[1,null]}}"#, "m", &fields)
                .unwrap()["any"]["b"][0],
            1
        );
    }
    let tags = br#"{"Tags":{"A":"1","a":"2"}}"#;
    assert_eq!(Azure.object(tags, "m", &fields).unwrap()["tags"]["A"], "1");
    assert!(Google.object(tags, "m", &fields).is_err());
}

#[test]
fn protobuf_numbers_keep_precision_and_reject_ambiguous_inputs() {
    let fields = [
        ("size", Integer),
        ("many", List(&Integer)),
        ("rate", Decimal),
    ];
    let read = |s: &str| Protobuf.object(s.as_bytes(), "m", &fields);
    let v = read(r#"{"size":"9007199254740993","many":[1,"2",3e0],"rate":"2.5e1"}"#).unwrap();
    assert_eq!(v["size"], 9007199254740993i64);
    assert_eq!(v["many"][2], 3);
    assert_eq!(v["rate"], 25.0);
    for raw in [
        r#"{"size":"\u0031"}"#,
        r#"{"size":"01"}"#,
        r#"{"size":1.2}"#,
        r#"{"size":"9223372036854775808"}"#,
        r#"{"rate":"NaN"}"#,
        r#"{"Size":1}"#,
        r#"{"size":1,"size":2}"#,
        r#"{"many":[[1]]}"#,
    ] {
        assert!(read(raw).is_err(), "{raw}");
    }
    assert_eq!(
        read(r#"{"many":[1,"x"]}"#).unwrap_err(),
        "m.many[1] must be a 64-bit integer."
    );
    assert!(read(&format!(r#"{{"many":[{}0]}}"#, "0,".repeat(10000))).is_err());
}

#[test]
fn google_rest_text_map_limit_and_types() {
    let fields = [("tags", Map(&Text))];
    let read = |s: &str| Protobuf.object(s.as_bytes(), "m", &fields);
    for bad in [r#"{"tags":{"a":"x","a":"y"}}"#, r#"{"tags":{"a":null}}"#] {
        assert_eq!(
            read(bad).unwrap_err(),
            "A map must be an object of texts without repeated keys."
        );
    }
    for n in [1000, 1001] {
        let entries = (0..n)
            .map(|i| format!(r#""{i}":"""#))
            .collect::<Vec<_>>()
            .join(",");
        let raw = format!(r#"{{"tags":{{{entries}}}}}"#);
        assert_eq!(read(&raw).is_ok(), n == 1000);
    }
}
