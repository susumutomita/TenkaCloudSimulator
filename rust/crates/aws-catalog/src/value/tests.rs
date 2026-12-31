use super::*;
#[test]
fn stored_document_keeps_number_text() {
    let v = Canonical::Document(Raw::Object(
        crate::raw::json_object(br#"{"z":1.50,"a":[null,"<&>"]}"#).unwrap(),
    ));
    assert_eq!(
        crate::raw::encode(&v.stored().unwrap()).unwrap(),
        br#"{"a":[null,"\u003c\u0026\u003e"],"z":1.50}"#
    );
}
#[cfg(any(feature = "all-services", feature = "service-rds"))]
#[test]
fn rds_required_override_follows_member_validation() {
    let service = crate::load("rds").unwrap();
    let model = service.model();
    let input = model.operations["CreateDBInstance"]
        .input
        .as_deref()
        .unwrap();
    let codes = BTreeMap::from([("DBInstanceIdentifier".into(), "MissingId".into())]);
    let check = |object| decode(model, input, &Raw::Object(object), input, &codes);
    let failure = check(BTreeMap::new()).unwrap_err();
    assert_eq!(failure.code.as_deref(), Some("MissingId"));
    assert_eq!(
        failure.fault.message,
        format!("Missing required member {input}.DBInstanceIdentifier.")
    );
    let bad = check(BTreeMap::from([("Engine".into(), Raw::InvalidUtf8)])).unwrap_err();
    assert!(bad.code.is_none());
    assert_eq!(
        bad.fault.message,
        format!("{input}.Engine must be valid UTF-8.")
    );
    let name = "DescribeDBInstances";
    let form = BTreeMap::from([
        ("MaxRecords".into(), vec!["20".into()]),
        ("DBInstanceIdentifier".into(), vec!["db-one".into()]),
    ]);
    let op = &model.operations[name];
    let raw = crate::query::input(model, op, &form).unwrap();
    let result = decode(model, op.input.as_deref().unwrap(), &raw, name, &codes).unwrap();
    assert_eq!(
        crate::raw::encode(&result.stored().unwrap()).unwrap(),
        br#"{"DBInstanceIdentifier":"db-one","MaxRecords":20}"#
    );
}

#[test]
fn documents_charge_the_enclosing_shape_and_every_child() {
    let m:Model=serde_json::from_value(serde_json::json!({
 "source":{"package":"botocore","version":"test","file":"","sha256":"0".repeat(64),"license":"Apache-2.0"},
 "metadata":{"apiVersion":"1","endpointPrefix":"sample","protocol":"json","serviceFullName":"sample","serviceId":"sample"},
 "routes":{},"operations":{},"shapes":{"Doc":{"type":"structure","document":true}}})).unwrap();
    let check = |v| decode(&m, "Doc", &v, "Input", &BTreeMap::new());
    assert!(check(Raw::Array(vec![Raw::Null; MAX_NODES - 2])).is_ok());
    let fail = check(Raw::Array(vec![Raw::Null; MAX_NODES - 1])).unwrap_err();
    assert_eq!(
        fail.fault.message,
        "Document Input exceeds the simulator's bounded nesting or size."
    );
    assert!(check(Raw::Number("1e999".into())).is_err());
    assert!(check(Raw::Null).is_err());
}
