use super::*;
use serde_json::json;
fn fixture() -> (Model, Operation) {
    let m=serde_json::from_value(json!({
        "source":{"package":"botocore","version":"fixture","file":"","license":"","sha256":"0".repeat(64)},
        "metadata":{"apiVersion":"1","endpointPrefix":"sample","serviceId":"sample","serviceFullName":"sample","protocol":"json"},
        "operations":{},"routes":{},
        "shapes":{
            "In":{"type":"structure","members":{"Marker":{"shape":"Text"},"Limit":{"shape":"Size"},"pageSize":{"shape":"Size"}}},
            "Out":{"type":"structure","members":{"Marker":{"shape":"Text"},"NextMarker":{"shape":"Text"},"Items":{"shape":"Items"},"Failures":{"shape":"Strings"},"Labels":{"shape":"Strings"}}},
            "Items":{"type":"list","member":{"shape":"Item"}},
            "Item":{"type":"structure","members":{"Name":{"shape":"Text","locationName":"name"}}},
            "Strings":{"type":"list","member":{"shape":"Text"}},
            "Text":{"type":"string"},"Size":{"type":"integer","max":55}
        }
    })).unwrap();
    let op = serde_json::from_value(
        json!({"http":{"method":"POST","requestUri":"/"},"errors":[],"input":"In","output":"Out"}),
    )
    .unwrap();
    (m, op)
}
fn rows() -> Vec<Row> {
    [("c", 3), ("a", 1), ("b", 2)]
        .into_iter()
        .map(|(name, seq)| Row {
            seq,
            name: name.into(),
            id: format!("id-{name}"),
            arn: format!("arn:{name}"),
            document: [("Name".into(), Raw::String(name.into()))].into(),
            ..Row::default()
        })
        .collect()
}
fn text(s: &str) -> Canonical {
    Canonical::String(s.into())
}
#[test]
fn metadata_precedes_heuristics_and_limits_only_shrink() {
    let (m, mut op) = fixture();
    let keys = Keys::bind(&m, &op);
    assert_eq!(keys.input_token, "Marker");
    assert_eq!(keys.output_token, "NextMarker");
    assert_eq!(keys.limit_key, "pageSize");
    assert_eq!(keys.limit(&m, &op, &Input::new(), 10).unwrap(), 10);
    for (n, want) in [(1, 1), (50, 50), (1001, 55), (i64::MAX, 55)] {
        assert_eq!(
            keys.limit(
                &m,
                &op,
                &[("pageSize".into(), Canonical::Integer(n))].into(),
                10
            )
            .unwrap(),
            want
        );
    }
    assert_eq!(
        keys.limit(
            &m,
            &op,
            &[("pageSize".into(), Canonical::Integer(0))].into(),
            0
        )
        .unwrap_err()
        .message,
        "pageSize must be at least 1."
    );
    op.paginator =
        Some(json!({"input_token":["Marker"],"output_token":"Resume","limit_key":"Limit"}));
    assert_eq!(
        Keys::bind(&m, &op),
        Keys {
            input_token: String::new(),
            output_token: "Resume".into(),
            limit_key: "Limit".into()
        }
    );
}

#[test]
fn exact_token_bytes_and_bounds() {
    let token = page_token("List", "us-east-1", "scope", 42);
    assert_eq!(token, "071175385f99f7db000000000000002a");
    assert_eq!(page_after(&token, "List", "us-east-1", "scope"), Some(42));
    for value in [
        "000000000000002A",
        "8000000000000000",
        "+000000000000001",
        "00000000000000界",
    ] {
        assert_eq!(
            page_after(
                &format!("071175385f99f7db{value}"),
                "List",
                "us-east-1",
                "scope"
            ),
            None
        );
    }
    assert_eq!(page_after(&token, "List", "us-east-2", "scope"), None);
    assert_eq!(page_after(&token, "ListOther", "us-east-1", "scope"), None);
}

#[test]
fn keep_names_order_until_paged_and_bind_filters_not_limit() {
    let (m, op) = fixture();
    let keys = Keys::bind(&m, &op);
    let mut params = Input::from([
        ("Parent".into(), text("x")),
        ("pageSize".into(), Canonical::Integer(1)),
    ]);
    let select = |q: &Input, n, desc| keys.select("List", "region", q, rows(), n, desc);
    assert_eq!(select(&params, 3, false).unwrap().rows, rows());
    for desc in [false, true] {
        let mut query = params.clone();
        let first = select(&query, 1, desc).unwrap();
        assert_eq!(first.rows[0].seq, if desc { 3 } else { 1 });
        assert_eq!(first.total, 3);
        query.insert("Marker".into(), text(&first.next));
        query.insert("pageSize".into(), Canonical::Integer(2));
        let second = select(&query, 2, desc).unwrap();
        assert_eq!(
            second.rows.iter().map(|r| r.seq).collect::<Vec<_>>(),
            if desc { [2, 1] } else { [2, 3] }
        );
        assert!(second.next.is_empty());
        query.insert("Parent".into(), text("y"));
        assert_eq!(select(&query, 2, desc).unwrap_err().kind, "token");
    }
    params.insert("SortOrder".into(), text("DESCENDING"));
    assert!(descending("Ascending", &params).unwrap());
    params.insert("SortBy".into(), text("Name"));
    assert!(descending("Ascending", &params).is_err());
    assert_eq!(
        Keys::default()
            .select("List", "region", &params, rows(), 1, false)
            .unwrap()
            .rows,
        rows()
    );
}

#[test]
fn named_resources_project_missing_and_paging_metadata() {
    let (m, op) = fixture();
    let keys = Keys::bind(&m, &op);
    let spec = List {
        kind: "item",
        shape: "Item",
        names: "Names",
        failures: "Failures",
        has_more: "More",
        total: "Total",
        list_value: "Name",
        ..List::default()
    };
    let query = Input::from([(
        "Names".into(),
        Canonical::Array(vec![text("id-b"), text("arn:a"), text("c"), text("lost")]),
    )]);
    let available = rows();
    let (selected, failures) = spec.named(&query, available.iter().collect()).unwrap();
    assert_eq!(
        selected.iter().map(|r| r.seq).collect::<Vec<_>>(),
        [2, 1, 3]
    );
    let page = keys
        .select("List", "region", &query, selected, 1, false)
        .unwrap();
    let out = spec.output(&m, &op, &keys, &page, failures, |r, _| r.document.clone());
    assert_eq!(
        out["Items"],
        Raw::Array(vec![Raw::Object(
            [("name".into(), Raw::String("a".into()))].into()
        )])
    );
    assert_eq!(out["Labels"], Raw::Array(vec![Raw::String("a".into())]));
    assert_eq!(
        out["Failures"],
        Raw::Array(vec![Raw::String("lost".into())])
    );
    assert_eq!(out["More"], Raw::Bool(true));
    assert_eq!(out["Total"], Raw::Number("3".into()));
    assert_eq!(out["NextMarker"], Raw::String(page.next));
    let strict = List {
        identity_only: true,
        failures: "",
        ..spec
    };
    let missing = strict.named(&query, rows()).unwrap_err();
    assert_eq!(missing.code, "ItemNotFound");
    assert_eq!(missing.fault.message, "The item c does not exist.");
}

#[test]
fn duplicate_names_reuse_document_and_template_substitutes_top_level() {
    let source = rows();
    let template = Object::from([("Name".into(), Raw::String("not found: $name".into()))]);
    let spec = List {
        names: "Names",
        failures: "Failed",
        failure_item: Some(&template),
        ..List::default()
    };
    let input = Input::from([(
        "Names".into(),
        Canonical::Array(vec![text("a"), text("id-a"), text("lost")]),
    )]);
    let (found, failed) = spec.named(&input, source.iter().collect()).unwrap();
    assert_eq!(found.len(), 2);
    assert!(std::ptr::eq(found[0], found[1]));
    assert_eq!(
        failed,
        vec![Raw::Object(
            [("Name".into(), Raw::String("not found: lost".into()))].into()
        )]
    );
}
