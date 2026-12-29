//! Console metadata, following internal/gcp/catalog/describe.go. Struct
//! field order is significant for the bytes returned by encoding/json.
use serde::Serialize;
use serde_json::Value;
use std::collections::BTreeMap;

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Api<'a> {
    name: &'a str,
    version: &'a Value,
    title: &'a Value,
    issues: &'a Value,
    scope: &'a Value,
    endpoint: String,
    methods: Vec<&'a str>,
    official_methods: &'a Value,
    collections: Vec<Collection<'a>>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    unavailable: Vec<&'a str>,
    bounds: &'a Value,
    source: Source<'a>,
}
#[derive(Serialize)]
struct Source<'a> {
    package: &'a Value,
    version: &'a Value,
    file: &'a Value,
    sha256: &'a Value,
    license: &'a Value,
    revision: &'a Value,
}
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Collection<'a> {
    id: &'a Value,
    schema: &'a Value,
    #[serde(skip_serializing_if = "Value::is_null")]
    parent: &'a Value,
    #[serde(skip_serializing_if = "Value::is_null")]
    implicit: &'a Value,
    #[serde(skip_serializing_if = "Value::is_null")]
    id_param: &'a Value,
    #[serde(skip_serializing_if = "Value::is_null")]
    id_field: &'a Value,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    full_name: bool,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    short_name: bool,
    limit: u64,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    mutable: Vec<&'a str>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    zonal: bool,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    global: bool,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    regional: bool,
    permission: &'a Value,
    methods: BTreeMap<&'a str, Method<'a>>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    fields: Vec<Field<'a>>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    unformed: Vec<String>,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Method<'a> {
    id: &'a str,
    http_method: &'a Value,
    path: &'a str,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    query: Vec<&'a str>,
    #[serde(skip_serializing_if = "Option::is_none")]
    items: Option<&'a str>,
}

#[derive(Serialize)]
struct Field<'a> {
    name: &'a str,
    r#type: &'a str,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    required: bool,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    r#enum: Vec<&'a str>,
}

fn strings(v: &Value) -> Vec<&str> {
    v.as_array()
        .into_iter()
        .flatten()
        .map(|s| s.as_str().unwrap())
        .collect()
}

fn entries(v: &Value) -> impl Iterator<Item = (&str, &Value)> {
    v.as_object()
        .into_iter()
        .flatten()
        .map(|(k, v)| (k.as_str(), v))
}

fn fields<'a>(
    model: &'a Value,
    c: &Value,
    id: &str,
    method: &Value,
) -> (Vec<Field<'a>>, Vec<String>) {
    let mut fields = Vec::new();
    let mut unformed = Vec::new();
    let schemas = &model["schemas"];
    let request = &schemas[method["request"].as_str().unwrap()];
    let qualified = format!("{}.{id}", model["name"].as_str().unwrap());
    let unsupported = strings(&c["Unsupported"]);
    let relax = strings(&c["Relax"]);
    for (name, property) in entries(&request["properties"]) {
        if property["readOnly"] == true
            || unsupported.contains(&name)
            || name == "name"
            || c["IDField"] == name
        {
            continue;
        }
        let mut resolved = property;
        while let Some(target) = resolved["$ref"].as_str() {
            resolved = &schemas[target];
        }
        if resolved.is_null() {
            continue;
        }
        let required = !relax.contains(&name)
            && (property["required"] == true
                || strings(&property["requiredBy"]).contains(&qualified.as_str()));
        match resolved["type"].as_str() {
            Some(kind @ ("string" | "boolean" | "integer")) => {
                let mut choices = strings(&resolved["enum"]);
                choices.retain(|v| !v.ends_with("_UNSPECIFIED"));
                fields.push(Field {
                    name,
                    r#type: kind,
                    required,
                    r#enum: choices,
                });
            }
            _ if required => unformed.push(name.to_owned()),
            _ => {}
        }
    }
    for need in strings(&c["Needs"]) {
        let mut offered = false;
        for field in &mut fields {
            if need.split('|').any(|s| s == field.name) {
                offered = true;
                field.required |= !need.contains('|');
            }
        }
        if !offered {
            unformed.push(need.replace('|', "/"));
        }
    }
    (fields, unformed)
}

fn collection<'a>(model: &'a Value, c: &'a Value) -> Collection<'a> {
    let mut out = Collection {
        id: &c["ID"],
        schema: &c["Schema"],
        parent: &c["Parent"],
        implicit: &c["Implicit"],
        id_param: &c["IDParam"],
        id_field: &c["IDField"],
        full_name: c["FullName"] == true,
        short_name: c["ShortName"] == true,
        limit: c["Limit"].as_u64().filter(|n| *n != 0).unwrap_or(100),
        mutable: strings(&c["Mutable"]),
        zonal: c["Zonal"] == true,
        global: c["Global"] == true,
        regional: c["Regional"] == true,
        permission: &c["Permission"],
        methods: BTreeMap::new(),
        fields: Vec::new(),
        unformed: Vec::new(),
    };
    for (kind, bound) in entries(&c["Bindings"]) {
        let id = bound.as_str().unwrap();
        let m = &model["methods"][id];
        let mut method = Method {
            id,
            http_method: &m["httpMethod"],
            path: m["flatPath"]
                .as_str()
                .filter(|p| !p.is_empty())
                .unwrap_or_else(|| m["path"].as_str().unwrap()),
            query: entries(&m["parameters"])
                .filter(|(_, p)| p["location"] == "query")
                .map(|(k, _)| k)
                .collect(),
            items: None,
        };
        if kind == "list" {
            let response = &model["schemas"][m["response"].as_str().unwrap()];
            method.items = entries(&response["properties"])
                .find(|(_, p)| p["type"] == "array" && p["items"]["$ref"] == c["Schema"])
                .map(|(k, _)| k);
        }
        if kind == "create" {
            (out.fields, out.unformed) = fields(model, c, id, m);
        }
        out.methods.insert(kind, method);
    }
    out
}

fn describe(model: &Value) -> Api<'_> {
    let api = &model["api"];
    let source = &model["source"];
    let name = model["name"].as_str().unwrap();
    Api {
        name,
        version: &model["version"],
        title: &api["title"],
        issues: &api["issues"],
        scope: &api["scope"],
        endpoint: format!(
            "/_simulator/providers/gcp/{name}/{}",
            model["servicePath"].as_str().unwrap_or_default()
        ),
        methods: entries(&model["methods"]).map(|(k, _)| k).collect(),
        official_methods: &api["official"],
        collections: api["collections"]
            .as_array()
            .unwrap()
            .iter()
            .map(|c| collection(model, c))
            .collect(),
        unavailable: strings(&api["unavailable"]),
        bounds: &api["notes"],
        source: Source {
            package: &source["package"],
            version: &source["version"],
            file: &source["file"],
            sha256: &source["sha256"],
            license: &source["license"],
            revision: &source["revision"],
        },
    }
}

pub(crate) fn descriptors() -> Vec<u8> {
    let mut out = String::from("{\"apis\":[");
    for (i, file) in super::FILES
        .iter()
        .filter(|&&file| file != "index.json")
        .enumerate()
    {
        let model: Value = serde_json::from_str(super::model(file).unwrap()).unwrap();
        if i > 0 {
            out.push(',');
        }
        out.push_str(&serde_json::to_string(&describe(&model)).unwrap());
    }
    out.push_str("]}\n");
    out.replace('&', r"\u0026")
        .replace('<', r"\u003c")
        .replace('>', r"\u003e")
        .replace('\u{2028}', r"\u2028")
        .replace('\u{2029}', r"\u2029")
        .into_bytes()
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn every_catalog_api_has_an_entry_and_resolved_bindings() {
        let bytes = descriptors();
        assert!(bytes.ends_with(b"\n"));
        let data: Value = serde_json::from_slice(&bytes).unwrap();
        let apis = data["apis"].as_array().unwrap();
        assert_eq!(apis.len() + 1, super::super::FILES.len());
        for api in apis {
            let methods = strings(&api["methods"]);
            for collection in api["collections"].as_array().unwrap() {
                let bindings = collection["methods"].as_object().unwrap();
                assert!(!bindings.is_empty(), "{}", collection["id"]);
                for binding in bindings.values() {
                    assert!(methods.contains(&binding["id"].as_str().unwrap()));
                }
            }
        }
    }
}
