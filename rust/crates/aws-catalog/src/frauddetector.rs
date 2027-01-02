//! Regional Fraud Detector metadata only. No events, expressions or predictions.
pub(crate) mod event;
use crate::{
    admit,
    dispatch::Fields,
    lookup::Lookup,
    members::text,
    mutation, prepare,
    raw::{Fault, Raw},
    references,
    store::{self, Row, read, write},
    tags,
    value::Failure,
};
use rusqlite::Connection;
use serde_json::Value;

const MODEL: &str = "frauddetector";
const TYPES: &[&str] = &[
    "AUTH_CODE",
    "AVS",
    "BILLING_ADDRESS_L1",
    "BILLING_ADDRESS_L2",
    "BILLING_CITY",
    "BILLING_COUNTRY",
    "BILLING_NAME",
    "BILLING_PHONE",
    "BILLING_STATE",
    "BILLING_ZIP",
    "CARD_BIN",
    "CATEGORICAL",
    "CURRENCY_CODE",
    "EMAIL_ADDRESS",
    "FINGERPRINT",
    "FRAUD_LABEL",
    "FREE_FORM_TEXT",
    "IP_ADDRESS",
    "NUMERIC",
    "ORDER_ID",
    "PAYMENT_TYPE",
    "PHONE_NUMBER",
    "PRICE",
    "PRODUCT_CATEGORY",
    "SHIPPING_ADDRESS_L1",
    "SHIPPING_ADDRESS_L2",
    "SHIPPING_CITY",
    "SHIPPING_COUNTRY",
    "SHIPPING_NAME",
    "SHIPPING_PHONE",
    "SHIPPING_STATE",
    "SHIPPING_ZIP",
    "USERAGENT",
];
fn invalid(message: impl Into<String>) -> Failure {
    Failure {
        fields: Fields::new(),
        code: Some("ValidationException".into()),
        fault: Fault::invalid(message),
    }
}
pub(crate) fn check_tags(input: &Fields) -> Result<(), Failure> {
    if let Some(Raw::Array(items)) = input.get("tags") {
        for item in items {
            if let Raw::Object(tag) = item
                && let Some(Raw::String(key)) = tag.get("key")
                && key
                    .as_bytes()
                    .get(..4)
                    .is_some_and(|p| p.eq_ignore_ascii_case(b"aws:"))
            {
                return Err(invalid(format!(
                    "The tag key {key} begins with aws:, which AWS reserves."
                )));
            }
        }
    }
    Ok(())
}
pub(crate) fn check_default(input: &Fields) -> Result<(), Failure> {
    let (Some(Raw::String(kind)), Some(Raw::String(v))) =
        (input.get("dataType"), input.get("defaultValue"))
    else {
        return Ok(());
    };
    let ok = match kind.as_str() {
        "STRING" => true,
        "INTEGER" => v.parse::<i64>().is_ok(),
        "FLOAT" => v.parse::<f64>().is_ok_and(f64::is_finite),
        "BOOLEAN" => v.eq_ignore_ascii_case("true") || v.eq_ignore_ascii_case("false"),
        "DATETIME" => {
            v.is_empty()
                || (v.ends_with('Z')
                    && time::OffsetDateTime::parse(
                        v,
                        &time::format_description::well_known::Rfc3339,
                    )
                    .is_ok())
        }
        _ => false,
    };
    if ok {
        Ok(())
    } else {
        Err(invalid(format!(
            "defaultValue {v:?} does not match the data type {kind}."
        )))
    }
}
fn check_type(input: &Fields) -> Result<(), Failure> {
    check_tags(input)?;
    if let Some(Raw::String(kind)) = input.get("variableType")
        && !TYPES.contains(&kind.as_str())
    {
        return Err(invalid(format!(
            "variableType must be one of {}.",
            TYPES.join(", ")
        )));
    }
    Ok(())
}
pub(crate) fn variable(input: &Fields) -> Result<(), Failure> {
    check_type(input)?;
    if let Some(Raw::String(src)) = input.get("dataSource")
        && src != "EVENT"
    {
        return Err(invalid(
            "dataSource must be EVENT: model and external model score variables are created by models, which the simulator does not run.",
        ));
    }
    check_default(input)
}
pub(crate) fn list(input: &Fields) -> Result<(), Failure> {
    check_type(input)?;
    if matches!(input.get("elements"),Some(Raw::Array(v)) if !v.is_empty()) {
        return Err(invalid(
            "List elements are not supported: the simulator stores list metadata only.",
        ));
    }
    Ok(())
}
fn binding(spec: &Value, kind: &str, name: &str, res: &str) -> bool {
    spec["Kind"] == kind
        && spec["Name"] == name
        && spec["Resource"] == res
        && spec["Check"] == format!("{MODEL}.{name}.check")
}
pub(crate) fn list_spec(model: &str, spec: &Value) -> bool {
    model == MODEL
        && (binding(spec, "create", "CreateList", "list")
            || binding(spec, "update", "UpdateList", "list"))
}
pub(crate) fn tag_spec(model: &str, spec: &Value) -> bool {
    model == MODEL
        && spec["Kind"] == "tag"
        && spec["Name"] == "TagResource"
        && spec["Check"] == "frauddetector.TagResource.check"
        && spec["Lookup"] == "resourceARN"
        && spec.as_object().is_some_and(|m| m.len() == 4)
}
pub(crate) fn variable_update(model: &str, spec: &Value) -> bool {
    model == MODEL
        && binding(spec, "update", "UpdateVariable", "variable")
        && spec["Merged"] == "frauddetector.UpdateVariable.merged"
        && spec["Lookup"] == "name"
}
pub(crate) fn put_spec(model: &str, spec: &Value) -> bool {
    model == MODEL
        && spec["Lookup"] == "name"
        && spec.as_object().is_some_and(|m| m.len() == 6)
        && [
            ("PutEntityType", "entityType"),
            ("PutLabel", "label"),
            ("PutOutcome", "outcome"),
        ]
        .iter()
        .any(|(op, res)| binding(spec, "put", op, res))
}
// All three Put shapes consist of a name, optional description and optional
// tags. On replacement retain the original creation time and unsent fields.
pub(crate) fn put(q: &mut Lookup<'_, '_, '_, '_>, res: &Value) -> references::Result<Fields> {
    let (mut candidate, _) = prepare::create(q, res, 0)?;
    q.auth.target(&candidate.arn, None, None)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    match read::find_by(
        &tx,
        MODEL,
        &candidate.region,
        &candidate.kind,
        "",
        &candidate.id,
        "id",
    ) {
        Ok(mut row) => {
            if row.arn != candidate.arn {
                return Err(store::Error::Invalid("Fraud Detector identity mismatch").into());
            }
            if let Some(description) = candidate.document.remove("description") {
                row.document.insert("description".into(), description);
            }
            row.tags.extend(candidate.tags);
            tags::check_limit(q.call.service, &row.tags).map_err(Failure::from)?;
            prepare::touch_set(q, &mut row, None)?;
            write::update_row(&tx, &row)?;
        }
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            admit::insert(&tx, res, &mut candidate, None)?
        }
        Err(e) => return Err(e.into()),
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

pub(crate) fn dependency(model: &str, spec: &Value) -> Option<(&'static str, &'static str)> {
    if model != MODEL
        || spec["Kind"] != "delete"
        || spec["By"] != "id"
        || spec["Lookup"] != "name"
        || spec.as_object()?.len() != 6
    {
        return None;
    }
    let name = text(spec, "Name");
    if spec["CheckInUse"] != format!("{MODEL}.{name}.checkInUse") {
        return None;
    }
    match (name, text(spec, "Resource")) {
        ("DeleteEventType", "eventType") => Some(("detector", "eventTypeName")),
        ("DeleteEntityType", "entityType") => Some(("eventType", "entityTypes")),
        ("DeleteLabel", "label") => Some(("eventType", "labels")),
        ("DeleteVariable", "variable") => Some(("eventType", "eventVariables")),
        ("DeleteOutcome", "outcome") => Some(("rule", "outcomes")),
        _ => None,
    }
}
pub(crate) fn unused(db: &Connection, row: &Row, kind: &str, member: &str) -> store::Result<()> {
    for owner in read::list_region(db, MODEL, &row.region, kind)? {
        if match owner.document.get(member) {
            Some(Raw::String(id)) if row.kind == "eventType" => id == &row.id,
            Some(Raw::Array(names)) => names
                .iter()
                .any(|v| matches!(v,Raw::String(n) if n==&row.id)),
            _ => false,
        } {
            let (target, source, name) = match (row.kind.as_str(), kind) {
                ("eventType", _) => ("event type", kind, &owner.name),
                ("variable", "eventType") => ("variable", "event type", &owner.id),
                _ => (row.kind.as_str(), kind, &owner.id),
            };
            return Err(store::Error::Modeled(
                Fault {
                    kind: "dependents".into(),
                    message: format!("The {target} {} is used by the {source} {name}.", row.id),
                },
                "ConflictException",
            ));
        }
    }
    // The first detector takes precedence over any model referencing the same event type.
    if row.kind == "eventType" && kind == "detector" {
        unused(db, row, "model", member)?;
    }
    Ok(())
}

#[cfg(all(test, any(feature = "all-services", feature = "service-frauddetector")))]
#[test]
fn metadata_registration_is_limited_to_settings() {
    let service = crate::load(MODEL).unwrap();
    let (enabled, _) = crate::describe::advertised(&service);
    assert_eq!(
        enabled,
        [
            "PutEntityType",
            "GetEntityTypes",
            "DeleteEntityType",
            "PutLabel",
            "GetLabels",
            "DeleteLabel",
            "PutOutcome",
            "GetOutcomes",
            "DeleteOutcome",
            "CreateVariable",
            "UpdateVariable",
            "GetVariables",
            "DeleteVariable",
            "PutEventType",
            "GetEventTypes",
            "DeleteEventType",
            "GetDetectors",
            "CreateList",
            "UpdateList",
            "GetListsMetadata",
            "DeleteList",
            "TagResource",
            "UntagResource",
            "ListTagsForResource"
        ]
    );
}
