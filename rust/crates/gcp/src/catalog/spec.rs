use super::*;
use std::{collections::BTreeMap, sync::LazyLock};

static INVENTORY: LazyLock<Vec<Value>> = LazyLock::new(|| {
    serde_json::from_str(include_str!(
        "../../../../generated/gcp-catalog/bindings.json"
    ))
    .expect("generated bindings")
});
static LOGGING: LazyLock<Value> = LazyLock::new(|| {
    serde_json::from_str(include_str!(
        "../../../../../internal/gcp/catalog/models/logging.v2.json"
    ))
    .expect("pinned discovery model")
});

static BIGLAKE: LazyLock<Value> = LazyLock::new(|| {
    serde_json::from_str(include_str!(
        "../../../../../internal/gcp/catalog/models/biglake.v1.json"
    ))
    .expect("pinned discovery model")
});

fn models() -> [&'static Value; 3] {
    [&LOGGING, &BIGLAKE, &dataplex::MODEL]
}

pub(super) struct Operation<'a> {
    pub action: Action,
    pub api: &'static str,
    pub collection: &'static Value,
    pub location: Option<&'a str>,
    pub project: &'a str,
    pub resource: &'a str,
    pub id: Option<&'a str>,
    pub method: &'static Value,
    model: &'static Value,
}
pub(super) struct Input {
    pub body: Value,
    pub query: BTreeMap<String, String>,
}

pub(super) fn owns(path: &str) -> bool {
    let Some((api, _)) = path.strip_prefix('/').and_then(|p| p.split_once('/')) else {
        return false;
    };
    INVENTORY.iter().any(|definition| {
        definition["Key"]
            .as_str()
            .and_then(|k| k.split_once('.'))
            .is_some_and(|(name, _)| name == api)
    })
}

fn has_hooks(binding: &Value, c: &Value) -> bool {
    binding.get("Hooks").is_some()
        || binding.get("CollectionHooks").is_some()
        || c.get("Hooks").is_some()
}

fn selected(spec: &Value, method_id: &str, binding: &Value, model: &Value) -> Option<Action> {
    let key = spec["Key"].as_str()?;
    if key == "dataplex.v1" {
        return dataplex::select(spec, method_id, binding, model);
    }
    let collection = binding["Collection"].as_str()?;
    let c = &spec["Collections"][collection];
    let supported = match key {
        "logging.v2" => {
            spec["Scope"] == "project"
                && c["ShortName"] == true
                && c["IDField"] == "name"
                && c["IDPattern"] == catalog::ID_PATTERN
        }
        "biglake.v1" => {
            spec["Scope"] == "location"
                && c["IDParam"] == "catalogId"
                && c["IDPattern"] == catalog::CATALOG_PATTERN
                && c.get("Parent").is_none()
        }
        _ => false,
    };
    if !supported
        || c["Generate"] != json!({"createTime":"$now","updateTime":"$now"})
        || model["methods"][method_id]["flatPath"].as_str().is_none()
    {
        return None;
    }
    Action::select(
        key,
        collection,
        binding["Kind"].as_str()?,
        binding["DefinitionOnly"] == true,
        has_hooks(binding, c),
    )
}

// Keep route boundaries intact. Decode once, before matching and authorization.
pub(super) fn decoded_path(raw: &str) -> Result<std::borrow::Cow<'_, str>> {
    if !raw.contains('%') {
        return Ok(raw.into());
    }
    let mut path = String::with_capacity(raw.len());
    for (i, segment) in raw.split('/').enumerate() {
        let decoded = percent_encoding::percent_decode_str(segment)
            .decode_utf8()
            .map_err(|_| invalid("Invalid resource name."))?;
        if decoded.contains('/') || decoded.contains('%') {
            return Err(invalid("Invalid resource name."));
        }
        if i != 0 {
            path.push('/');
        }
        path.push_str(&decoded);
    }
    Ok(path.into())
}

pub(super) fn resolve<'a>(req: &Request<Vec<u8>>, path: &'a str) -> Result<Operation<'a>> {
    let prefix = path.split('/').nth(1).ok_or_else(unsupported)?;
    let model = models()
        .into_iter()
        .find(|m| m["name"] == prefix)
        .ok_or_else(unsupported)?;
    let api = model["name"].as_str().ok_or_else(internal)?;
    let key = format!("{api}.{}", model["version"].as_str().ok_or_else(internal)?);
    let spec = INVENTORY
        .iter()
        .find(|a| a["Key"] == key)
        .ok_or_else(internal)?;
    let path = path
        .strip_prefix(&format!("/{api}/"))
        .ok_or_else(unsupported)?;
    let (_, resource) = path.split_once('/').ok_or_else(unsupported)?;
    let parts: Vec<_> = resource.split('/').collect();
    let (parent, tail) = parts.split_at_checked(2).ok_or_else(unsupported)?;
    let ["projects", project] = parent else {
        return Err(unsupported());
    };
    let (location, tail) = match (spec["Scope"].as_str(), tail) {
        (Some("location"), ["locations", loc, rest @ ..]) => (Some(*loc), rest),
        (Some("project"), rest) => (None, rest),
        _ => return Err(unsupported()),
    };
    let (collection, id) = match tail {
        [c] => (*c, None),
        [c, i] => (*c, Some(*i)),
        [.., c] if api == "dataplex" && tail.len() % 2 == 1 => (*c, None),
        [.., c, i] if api == "dataplex" => (*c, Some(*i)),
        _ => return Err(unsupported()),
    };
    let history = api == "dataplex" && collection == "operations";
    let c = if history {
        &*dataplex::OPERATIONS
    } else {
        &spec["Collections"][collection]
    };
    for (method_id, b) in spec["Bindings"].as_object().ok_or_else(internal)? {
        if b["Collection"] != collection && !(history && b.get("Collection").is_none()) {
            continue;
        }
        let Some(action) = selected(spec, method_id, b, model) else {
            continue;
        };
        let m = &model["methods"][method_id];
        if m["httpMethod"] != req.method().as_str() {
            continue;
        }
        let flat = m["flatPath"].as_str().ok_or_else(internal)?;
        if api == "dataplex" {
            // Include every ancestor in the template match and in the storage key.
            if flat.split('/').count() != path.split('/').count()
                || !flat
                    .split('/')
                    .zip(path.split('/'))
                    .all(|(template, value)| {
                        if template.starts_with('{') && template.ends_with('}') {
                            !value.is_empty()
                        } else {
                            template == value
                        }
                    })
            {
                continue;
            }
            if tail
                .iter()
                .skip(1)
                .step_by(2)
                .any(|v| !dataplex::valid_id(v))
            {
                return Err(invalid("Invalid resource name."));
            }
        } else {
            let expected = flat
                .replace("{projectsId}", project)
                .replace("{locationsId}", location.unwrap_or_default())
                .replace(&format!("{{{collection}Id}}"), id.unwrap_or_default());
            if expected != path {
                continue;
            }
            if project.is_empty() || id.is_some_and(|i| !catalog::valid_id(api, i)) {
                return Err(invalid("Invalid resource name."));
            }
        }
        return Ok(Operation {
            action,
            api,
            collection: c,
            project,
            location,
            resource,
            id,
            method: m,
            model,
        });
    }
    Err(unsupported())
}

impl Operation<'_> {
    pub fn input(&self, req: &Request<Vec<u8>>) -> Result<Input> {
        if let Some(loc) = self.location
            && !catalog::valid_location(loc)
        {
            return Err(invalid(&format!(
                "Location {loc:?} is not supported by the simulator."
            )));
        }
        let mut query = BTreeMap::new();
        let raw = req.uri().query().unwrap_or_default().as_bytes();
        if raw.contains(&b';')
            || raw.iter().enumerate().any(|(i, c)| {
                *c == b'%'
                    && !raw
                        .get(i + 1..i + 3)
                        .is_some_and(|digits| digits.iter().all(u8::is_ascii_hexdigit))
            })
        {
            return Err(invalid("Malformed query parameters."));
        }
        let mut alt = false;
        let mut xgafv = false;
        for (key, value) in form_urlencoded::parse(raw) {
            if key == "alt" && value == "json" && !alt {
                alt = true;
                continue;
            }
            // Go accepts these system parameters without binding them to the
            // method or using them to authenticate the caller.
            if matches!(
                key.as_ref(),
                "prettyPrint"
                    | "key"
                    | "quotaUser"
                    | "access_token"
                    | "oauth_token"
                    | "upload_protocol"
                    | "uploadType"
                    | "callback"
            ) {
                continue;
            }
            if key == "$.xgafv" && matches!(value.as_ref(), "1" | "2") && !xgafv {
                xgafv = true;
                continue;
            }
            if self.method["parameters"][key.as_ref()]["location"] != "query"
                || value.contains('\u{fffd}')
                || query.insert(key.into_owned(), value.into_owned()).is_some()
            {
                return Err(invalid("Invalid query parameter."));
            }
        }
        if req.body().len() > catalog::REQUEST_LIMIT {
            return Err(invalid("Requests are limited to 256 KiB."));
        }
        if self.api == "dataplex" {
            return dataplex::input(self, req.body(), query);
        }
        let mut body = json!({});
        if let Some(schema) = self.method["request"].as_str() {
            if self.collection["Schema"] != schema {
                return Err(unsupported());
            }
            let fields = self.model["schemas"][schema]["properties"]
                .as_object()
                .ok_or_else(internal)?;
            if !req.body().is_empty() {
                body = serde_json::from_slice(req.body())
                    .map_err(|_| invalid("Invalid JSON payload received."))?
            }
            let obj = body
                .as_object_mut()
                .ok_or_else(|| invalid("Expected JSON object."))?;
            for (key, v) in obj.iter() {
                let f = fields.get(key).ok_or_else(|| invalid("Unknown field."))?;
                match f["type"].as_str() {
                    Some("string") if v.is_string() => {
                        let text = v.as_str().ok_or_else(internal)?;
                        if text.len() > catalog::DOCUMENT_LIMIT {
                            return Err(invalid("Text exceeds 64 KiB."));
                        }
                        match f["format"].as_str() {
                            None => {}
                            Some("google-datetime" | "date-time") => {
                                OffsetDateTime::parse(text, &Rfc3339)
                                    .map_err(|_| invalid("Expected an RFC 3339 timestamp."))?;
                            }
                            _ => return Err(unsupported()),
                        }
                    }
                    Some("boolean") if v.is_boolean() => {}
                    _ => return Err(invalid("Invalid field type.")),
                }
            }
            obj.retain(|key, _| fields[key]["readOnly"] != true);
            if self.action == Action::Create {
                for (k, f) in fields {
                    if f["required"] == true && !obj.contains_key(k) {
                        return Err(invalid(&format!("Field '{k}' is required.")));
                    }
                }
            }
        } else if !req.body().is_empty() {
            return Err(invalid("Unexpected request body."));
        }
        Ok(Input { body, query })
    }
    pub fn list_key(&self) -> Result<&str> {
        let response = self.method["response"].as_str().ok_or_else(internal)?;
        self.model["schemas"][response]["properties"]
            .as_object()
            .ok_or_else(internal)?
            .iter()
            .find(|(_, f)| f["type"] == "array" && f["items"]["$ref"] == self.collection["Schema"])
            .map(|(k, _)| k.as_str())
            .ok_or_else(unsupported)
    }
}

#[test]
fn inventory_limits_selection_to_reviewed_bindings() {
    let mut counts = [0; 3];
    for api in INVENTORY.iter() {
        for b in api["Bindings"].as_object().unwrap().values() {
            let collection = b["Collection"].as_str().unwrap_or_default();
            let c = &api["Collections"][collection];
            let available = !has_hooks(b, c);
            assert_eq!(b["DefinitionOnly"] == true, available);
            let selected = Action::select(
                api["Key"].as_str().unwrap(),
                collection,
                b["Kind"].as_str().unwrap(),
                b["DefinitionOnly"] == true,
                !available,
            );
            if selected.is_some() {
                assert!(available);
                counts[0] += 1
            }
            if available {
                counts[1] += 1
            } else {
                counts[2] += 1
            }
        }
    }
    assert_eq!(counts, [8, 616, 174]);
}

pub fn capabilities() -> Value {
    let mut apis = Vec::new();
    for model in models() {
        let name = model["name"].as_str().expect("model name");
        let key = format!("{name}.{}", model["version"].as_str().expect("version"));
        let Some(api) = INVENTORY.iter().find(|a| a["Key"] == key) else {
            continue;
        };
        let methods = api["Bindings"]
            .as_object()
            .into_iter()
            .flatten()
            .filter(|(id, b)| selected(api, id, b, model).is_some())
            .count();
        if methods > 0 {
            apis.push(json!({
                "name":model["name"], "version":model["version"],
                "title":api["Title"], "issues":api["Issues"], "methods":methods,
                "officialMethods":model["routes"].as_object().map_or(0,|m|m.len()),
                "endpoint":format!("/_simulator/providers/gcp/{name}/")
            }));
        }
    }
    json!({"apis":apis,"project":PROJECT,"projectNumber":tenka_sim_rules::gcp::NUMBER,"endpoint":"/_simulator/providers/gcp/{api}/"})
}
