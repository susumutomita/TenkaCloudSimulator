//! Knowledge Catalog v1 configuration. Bind only the reviewed metadata routes.
use super::*;
use serde_json::Value;
use std::sync::LazyLock;
mod fields;
pub(super) mod history;

pub(super) static MODEL: LazyLock<Value> = LazyLock::new(|| {
    serde_json::from_str(include_str!(
        "../../../../../internal/gcp/catalog/models/dataplex.v1.json"
    ))
    .expect("pinned Dataplex discovery model")
});
pub(super) static OPERATIONS: LazyLock<Value> = LazyLock::new(|| {
    json!({
        "ID":"operations","Schema":"GoogleLongrunningOperation","Permission":"dataplex.operations"
    })
});

pub(super) fn select(spec: &Value, id: &str, b: &Value, model: &Value) -> Option<Action> {
    let kind = b["Kind"].as_str()?;
    let method = &model["methods"][id];
    if spec["Scope"] != "location"
        || spec["TypeURL"] != "type.googleapis.com/google.cloud.dataplex.v1."
        || method["flatPath"].as_str().is_none()
        || b.get("CollectionHooks").is_some()
    {
        return None;
    }
    if b.get("Collection").is_none() {
        return match (
            id,
            kind,
            b["DefinitionOnly"] == true && b.get("Hooks").is_none(),
        ) {
            ("projects.locations.operations.get", "operation-get", true) => Some(Action::Get),
            ("projects.locations.operations.list", "operation-list", true) => Some(Action::List),
            _ => None,
        };
    }
    let key = b["Collection"].as_str()?;
    let c = &spec["Collections"][key];
    let parent = match key {
        "zones" => Some("lakes"),
        "assets" => Some("zones"),
        "terms" | "categories" => Some("glossaries"),
        "lakes" | "entryGroups" | "entryTypes" | "aspectTypes" | "glossaries" => None,
        _ => return None,
    };
    let generate = &c["Generate"];
    if c["ID"] != key
        || c["Parent"].as_str() != parent
        || c.get("Hooks").is_some()
        || c.get("IDPattern").is_some()
        || c["IDParam"].as_str().is_none()
        || generate["uid"] != "$uid"
        || generate["createTime"] != "$now"
        || generate["updateTime"] != "$now"
        || !id.ends_with(&format!(".{key}.{kind}"))
    {
        return None;
    }
    let check = match (key, kind) {
        ("zones", "create") => Some("init.analyticsRequire.func18"),
        ("zones", "patch") => Some("init.analyticsRequire.func19"),
        ("assets", "create") => Some("init.analyticsRequire.func20"),
        ("entryTypes", "create") => Some("init.analyticsRequire.func21"),
        ("entryTypes", "patch") => Some("init.analyticsRequire.func22"),
        ("aspectTypes", "create") => Some("init.analyticsRequire.func23"),
        ("aspectTypes", "patch") => Some("init.analyticsRequire.func24"),
        ("categories" | "terms", "create") => Some("glossaryParent"),
        _ => None,
    };
    match check {
        Some(h) if b["Hooks"] == json!({"Check":h}) && b["DefinitionOnly"] != true => {}
        None if b["DefinitionOnly"] == true && b.get("Hooks").is_none() => {}
        _ => return None,
    }
    match kind {
        "get" => Some(Action::Get),
        "list" => Some(Action::List),
        "create" => Some(Action::Create),
        "patch" => Some(Action::Patch),
        "delete" => Some(Action::Delete),
        _ => None,
    }
}

pub(super) fn valid_id(s: &str) -> bool {
    s.len() <= 63
        && s.as_bytes().first().is_some_and(u8::is_ascii_lowercase)
        && !s.ends_with('-')
        && s.bytes()
            .all(|x| x.is_ascii_lowercase() || x.is_ascii_digit() || x == b'-')
}

pub(super) fn input(
    op: &spec::Operation<'_>,
    data: &[u8],
    query: std::collections::BTreeMap<String, String>,
) -> Result<spec::Input> {
    for (k, v) in &query {
        if op.method["parameters"][k]["type"] == "boolean"
            && !matches!(v.as_str(), "true" | "false")
        {
            return Err(invalid("Invalid boolean parameter value."));
        }
        if matches!(k.as_str(), "filter" | "orderBy") && !v.is_empty() {
            return Err(invalid(&format!(
                "Parameter {k:?} is not supported by the simulator."
            )));
        }
    }
    let body = if let Some(schema) = op.method["request"].as_str() {
        if op.collection["Schema"] != schema {
            return Err(unsupported());
        }
        let mut body = if data.iter().all(u8::is_ascii_whitespace) {
            json!({})
        } else {
            serde_json::from_slice(data).map_err(|_| invalid("Invalid JSON payload received."))?
        };
        fields::validate(&mut body, schema, op)?;
        body
    } else {
        if !data.iter().all(u8::is_ascii_whitespace) {
            return Err(invalid("Unexpected request body."));
        }
        json!({})
    };
    Ok(spec::Input { body, query })
}

#[test]
fn reviewed_dataplex_bindings_cover_the_pinned_metadata_methods() {
    let inventory: Value = serde_json::from_str(include_str!(
        "../../../../generated/gcp-catalog/bindings.json"
    ))
    .unwrap();
    let spec = inventory
        .as_array()
        .unwrap()
        .iter()
        .find(|s| s["Key"] == "dataplex.v1")
        .unwrap();
    let methods = MODEL["methods"].as_object().unwrap();
    let mut counts = [0; 2];
    for id in methods.keys() {
        let binding = &spec["Bindings"][id];
        assert!(select(spec, id, binding, &MODEL).is_some(), "{id}");
        counts[usize::from(binding.get("Hooks").is_some())] += 1;
    }
    assert_eq!(counts, [38, 9]);
}
