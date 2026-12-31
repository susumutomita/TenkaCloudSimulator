use super::*;
use serde_json::json;

struct Empty;
impl Entropy for Empty {
    fn fill(&mut self, _: &mut [u8]) -> anyhow::Result<()> {
        anyhow::bail!("no entropy")
    }
}
#[test]
fn counter_is_numeric_and_failed_rotation_keeps_old_token() {
    let op = json!({"Token":"Expected"});
    let mut r = json!({"Kind":"item","Token":"Version","TokenID":"counter"});
    let mut doc = Fields::new();
    let mut input = Fields::from([("Expected".into(), Raw::Number("1.0".into()))]);
    assert_eq!(
        check_token(&op, &r, &input, &doc).unwrap_err().kind,
        "stale"
    );
    rotate_token(&r, &mut doc, &mut Empty).unwrap();
    check_token(&op, &r, &input, &doc).unwrap();
    input.insert("Expected".into(), Raw::String("1".into()));
    assert_eq!(
        check_token(&op, &r, &input, &doc).unwrap_err().message,
        "The Expected 1 does not match the current version of the item; read it again before retrying."
    );
    r["TokenID"] = Value::Null;
    assert!(rotate_token(&r, &mut doc, &mut Empty).is_err());
    assert_eq!(doc["Version"], Raw::Number("1".into()));
}

#[test]
fn nested_fields_take_priority_and_unknown_members_fail_in_key_order() {
    let Some(name) = crate::names().next() else {
        return;
    };
    let service = crate::load(name).unwrap();
    let op = json!({"Name":"Create","From":"Payload","Lookup":"Parent.Id","Accept":["Hint"]});
    let mut input = Fields::from([
        ("A".into(), Raw::Bool(false)),
        ("Z".into(), Raw::Bool(false)),
    ]);
    input.insert(
        "Payload".into(),
        Raw::Object(Fields::from([("A".into(), Raw::Bool(true))])),
    );
    let flat = flatten(&op, &input);
    assert_eq!(flat["A"], Raw::Bool(true));
    assert!(!flat.contains_key("Payload"));
    assert!(passive(&service, &op, "Parent") && passive(&service, &op, "Hint"));
    assert_eq!(
        reject_unconsumed(&service, &op, &flat, &BTreeSet::new())
            .unwrap_err()
            .message,
        "Member A of Create is not supported by the simulator."
    );
}

#[test]
fn exported_alias_pairs_select_the_stored_member() {
    let mut count = 0;
    for model in crate::names() {
        let service = crate::load(model).unwrap();
        for r in &service.definition().resources {
            if let Some(aliases) = r.get("Aliases") {
                for pair in aliases.as_array().unwrap() {
                    let key = pair["Input"].as_str().unwrap();
                    assert_eq!(
                        member(r, key),
                        pair["Stored"].as_str().unwrap(),
                        "{model} {key}"
                    );
                    count += 1;
                }
            }
            assert_eq!(member(r, "unknown"), "unknown");
        }
    }
    if cfg!(feature = "all-services") {
        assert_eq!(count, 65);
    }
}

#[cfg(feature = "all-services")]
#[test]
fn optional_account_selector_must_match_when_present() {
    let service = crate::load("appmesh").unwrap();
    let mut fields = Fields::new();
    let account = "000000000000";
    check_account(&service, &fields, account).unwrap();
    fields.insert("meshOwner".into(), Raw::String(account.into()));
    check_account(&service, &fields, account).unwrap();
    assert_eq!(
        check_account(&service, &fields, "111111111111").unwrap_err(),
        Fault::invalid("meshOwner must be the simulator account 111111111111.")
    );
}
