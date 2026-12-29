//! Console descriptors corresponding to internal/azure/arm/describe.go.
//! Go emits struct members in declaration order and map keys in lexical order.
mod types;
use super::{PROVIDERS, Provider, accepted, model_bounds};
use serde::Serialize;
use serde_json::Value;
use std::collections::BTreeMap;
use types::{Resource, resources};

const TENANT: &str = "00000000-0000-4000-8000-000000000000";
const SUBSCRIPTION: &str = "00000000-0000-4000-8000-000000000001";

#[derive(Serialize)]
struct Catalog {
    endpoint: &'static str,
    locations: [&'static str; 8],
    providers: Vec<Descriptor>,
    subscription: &'static str,
    tenant: &'static str,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Descriptor {
    namespace: &'static str,
    model: &'static str,
    api_version: &'static str,
    title: &'static str,
    issues: [u32; 1],
    operations: Vec<String>,
    official_operations: usize,
    types: Vec<Type>,
    bounds: &'static [&'static str],
    source: Source,
}
#[derive(Serialize)]
struct Source {
    repository: Value,
    commit: Value,
    license: Value,
    files: Value,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Type {
    r#type: String,
    name: String,
    title: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    parent: Option<String>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    single: bool,
    limit: u32,
    location: bool,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    global_name: bool,
    operations: BTreeMap<&'static str, Operation>,
    fields: Vec<Field>,
    #[serde(skip_serializing_if = "Value::is_null")]
    defaults: Value,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    references: Vec<String>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    no_form: bool,
}
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Operation {
    id: String,
    method: String,
    path: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    query: Vec<String>,
    #[serde(skip_serializing_if = "Value::is_null")]
    items: Value,
    #[serde(skip_serializing_if = "Value::is_null")]
    next_link: Value,
}
#[derive(Serialize)]
struct Field {
    path: &'static str,
    r#type: String,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    required: bool,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    r#enum: Vec<String>,
    #[serde(skip_serializing_if = "Value::is_null")]
    default: Value,
}

pub(crate) fn descriptors() -> Vec<u8> {
    let catalog = Catalog {
        endpoint: "/_simulator/providers/azure-arm",
        locations: [
            "eastus",
            "eastus2",
            "westus2",
            "westeurope",
            "northeurope",
            "japaneast",
            "japanwest",
            "southeastasia",
        ],
        providers: PROVIDERS.iter().map(describe).collect(),
        subscription: SUBSCRIPTION,
        tenant: TENANT,
    };
    let mut out = serde_json::to_string(&catalog)
        .unwrap()
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029");
    out.push('\n');
    out.into_bytes()
}

fn describe(p: &Provider) -> Descriptor {
    let model: Value = serde_json::from_str(p.model).unwrap();
    let source = &model["source"];
    let mut operations: Vec<_> = model["operations"]
        .as_object()
        .unwrap()
        .keys()
        .cloned()
        .collect();
    operations.sort();
    let mut types = Vec::new();
    for spec in resources(p.name) {
        types.push(resource(&model, p.namespace, spec, &types));
    }
    Descriptor {
        namespace: p.namespace,
        model: p.name,
        api_version: p.version,
        title: p.title,
        issues: [316],
        operations,
        official_operations: p.official,
        types,
        bounds: model_bounds(p.name),
        source: Source {
            repository: source["repository"].clone(),
            commit: source["commit"].clone(),
            license: source["license"].clone(),
            files: source["files"].clone(),
        },
    }
}

fn resource(model: &Value, namespace: &str, t: Resource, prior: &[Type]) -> Type {
    let parent = t.name.rsplit_once('/').and_then(|(name, _)| {
        let parent = prior
            .iter()
            .find(|p| p.name == name)
            .expect("ARM parent precedes child");
        if parent.single {
            parent.parent.clone()
        } else {
            Some(parent.r#type.clone())
        }
    });
    let mut operations = BTreeMap::new();
    for (id, op) in model["operations"].as_object().unwrap() {
        if let Some((kind, operation)) = bind(&t.name, id, op) {
            assert!(
                operations.insert(kind, operation).is_none(),
                "duplicate {kind} on {}",
                t.name
            );
        }
    }
    let get = &operations["get"];
    let single = !get.path.ends_with('}');
    // Inline elements without PUT are described by the GET response alone.
    let write = operations.get("put").unwrap_or(get);
    let op = &model["operations"][&write.id];
    let definitions = &model["definitions"];
    let response = &definitions[op["responses"]["200"].as_str().unwrap()];
    let request = op["parameters"]
        .as_array()
        .unwrap()
        .iter()
        .find(|p| p["in"] == "body")
        .map(|p| &definitions[p["schema"].as_str().unwrap()])
        .unwrap_or(response);
    let location = !t.global
        && !t.name.contains('/')
        && property(definitions, response, "location", 0)
            .0
            .is_some_and(|prop| {
                let mutable = prop["x-ms-mutability"].as_array();
                prop["readOnly"] != true
                    && resolve(definitions, prop)["readOnly"] != true
                    && mutable.is_none_or(|m| {
                        m.is_empty() || m.iter().any(|v| v == "create" || v == "update")
                    })
            });
    let fields = t
        .form
        .iter()
        .map(|&path| field(definitions, request, path, &t.defaults))
        .collect();
    Type {
        r#type: format!("{namespace}/{}", t.name),
        name: t.name,
        title: t.title,
        parent,
        single,
        limit: t.limit,
        location,
        global_name: t.global_name,
        operations,
        fields,
        defaults: t.defaults,
        references: t.references,
        no_form: t.no_form,
    }
}

// Pair the reviewed HTTP operations with the type they address. Alternating
// type/name segments exclude a list through another type or a whole DNS zone.
fn bind(name: &str, id: &str, op: &Value) -> Option<(&'static str, Operation)> {
    let path = op["path"].as_str()?;
    let segment = name.rsplit('/').next()?;
    if path.contains("{recordType}") {
        let param = op["parameters"]
            .as_array()?
            .iter()
            .find(|p| p["name"] == "recordType")?;
        if !param["enum"].as_array()?.iter().any(|v| v == segment) {
            return None;
        }
    }
    let path = path.replace("{recordType}", segment);
    let parts: Vec<_> = path.trim_matches('/').split('/').collect();
    let group = parts.get(2)?.eq_ignore_ascii_case("resourceGroups");
    let method = op["method"].as_str()?;
    let kind = if method == "POST"
        && id == "StorageAccounts_CheckNameAvailability"
        && name == "storageAccounts"
    {
        "available"
    } else {
        let types = if name == "resourceGroups" {
            if !group || parts.len() > 4 {
                return None;
            }
            &parts[2..]
        } else {
            let start = if group { 6 } else { 4 };
            parts.get(start..)?
        };
        if !types
            .iter()
            .step_by(2)
            .copied()
            .collect::<Vec<_>>()
            .join("/")
            .eq_ignore_ascii_case(name)
        {
            return None;
        }
        match method {
            "GET" if types.len() % 2 == 1 && !group => "listAll",
            "GET" if types.len() % 2 == 1 => "list",
            "GET" => "get",
            "PUT" => "put",
            "HEAD" => "head",
            "PATCH" => "patch",
            "DELETE" => "delete",
            _ => return None,
        }
    };
    let query = op["parameters"]
        .as_array()?
        .iter()
        .filter(|p| p["in"] == "query")
        .filter_map(|p| p["name"].as_str())
        .filter(|n| accepted(id, n))
        .map(str::to_owned)
        .collect();
    let page = &op["pageable"];
    Some((
        kind,
        Operation {
            id: id.into(),
            method: method.into(),
            path,
            query,
            items: page["itemName"].clone(),
            next_link: page["nextLinkName"].clone(),
        },
    ))
}

fn resolve<'a>(defs: &'a Value, mut schema: &'a Value) -> &'a Value {
    for _ in 0..32 {
        let Some(name) = schema["$ref"].as_str() else {
            break;
        };
        schema = &defs[name];
    }
    schema
}

fn property<'a>(
    defs: &'a Value,
    schema: &'a Value,
    key: &str,
    depth: usize,
) -> (Option<&'a Value>, bool) {
    if depth > 16 {
        return (None, false);
    }
    let schema = resolve(defs, schema);
    let mut prop = None;
    let mut required = false;
    for base in schema["allOf"].as_array().into_iter().flatten() {
        let (child, needed) = property(defs, base, key, depth + 1);
        prop = child.or(prop);
        required |= needed;
    }
    required |= schema["required"]
        .as_array()
        .is_some_and(|names| names.iter().any(|n| n == key));
    (schema["properties"].get(key).or(prop), required)
}

fn field(defs: &Value, request: &Value, path: &'static str, defaults: &Value) -> Field {
    let mut required = true;
    let mut schema = request;
    for name in path.split('.') {
        let (prop, needed) = property(defs, schema, name, 0);
        schema = prop.expect("ARM form field must occur in the request schema");
        required &= needed;
    }
    let schema = resolve(defs, schema);
    let mut kind = schema["type"].as_str().unwrap_or_default().to_owned();
    if kind == "array" {
        kind.push(':');
        kind.push_str(
            resolve(defs, &schema["items"])["type"]
                .as_str()
                .unwrap_or_default(),
        );
    }
    Field {
        path,
        r#type: kind,
        required,
        r#enum: schema["enum"]
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(Value::as_str)
            .map(str::to_owned)
            .collect(),
        default: defaults[path].clone(),
    }
}

#[test]
fn declarations_match_reviewed_arm_resources() {
    let sources = super::PROVIDER_SOURCES.join("\n");
    for p in PROVIDERS {
        let d = describe(p);
        // Deployment handlers serve actions, not stored resource types.
        if p.name == "Microsoft.Resources.deployments" {
            assert!(d.types.is_empty());
            continue;
        }
        for t in &d.types {
            if let Some((zone, kind)) = t.name.split_once('/')
                && matches!(zone, "dnsZones" | "privateDnsZones")
                && kind != "virtualNetworkLinks"
            {
                // providers_dns.go builds these titles and names dynamically.
                // bind validates the record kind against the SDK enum.
                assert!(t.operations["get"].path.contains(&format!("/{kind}/")));
            } else {
                assert!(sources.contains(&format!("{:?}", t.title)), "{}", t.title);
                assert!(sources.contains(&format!("{:?}", t.name)), "{}", t.name);
            }
        }
        // As in arm.bindOperation, through-reference and whole-zone lists
        // do not describe a single type.
        for id in d.operations {
            if matches!(
                id.as_str(),
                "VirtualNetworkGateways_ListConnections"
                    | "RecordSets_ListByDnsZone"
                    | "RecordSets_ListAllByDnsZone"
                    | "RecordSets_List"
            ) {
                continue;
            }
            assert!(
                d.types
                    .iter()
                    .any(|t| t.operations.values().any(|o| o.id == id)),
                "missing type binding for {id}"
            );
        }
    }
}
