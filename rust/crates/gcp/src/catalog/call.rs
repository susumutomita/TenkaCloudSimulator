//! One request: which official method it is, whom it asks and with what.
use super::{
    Map, Result, failure, hooks, internal, invalid, missing,
    model::Method,
    spec::{Binding, Collection, Kind, Service, Template},
    value::{self, Decoder},
};
use http::Request;
use rusqlite::Transaction;
use serde_json::Value;
use std::collections::BTreeMap;
use tenka_sim_core::{Host, id::random_hex};
use tenka_sim_rules::gcp::{NUMBER, OWNER, PROJECT, catalog as rules};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(super) struct Call<'a> {
    pub host: &'a dyn Host,
    pub service: &'static Service,
    /// The official ID of the method.
    pub id: &'static str,
    pub method: &'static Method,
    pub bound: &'static Binding,
    /// The resource name of the path, without a custom verb.
    pub path: String,
    project: String,
    pub location: String,
    pub params: Map,
    pub body: Map,
    /// `global`, `regions/{region}` or `zones/{zone}` in a flat API.
    pub place: String,
    pub now: OffsetDateTime,
    pub stamp: String,
    /// The resource that a change acts on.
    pub target: String,
}

/// Parameters of Google's front end that every method takes.
const SYSTEM: [&str; 10] = [
    "alt",
    "prettyPrint",
    "$.xgafv",
    "key",
    "quotaUser",
    "access_token",
    "oauth_token",
    "upload_protocol",
    "uploadType",
    "callback",
];

fn nowhere() -> super::Failure {
    missing("The requested URL was not found on this simulator.")
}

fn split(path: &str) -> Vec<&str> {
    let path = path.trim_matches('/');
    if path.is_empty() {
        return Vec::new();
    }
    path.split('/').collect()
}

fn matches(template: &Template, segments: &[String]) -> bool {
    let last = segments.len().wrapping_sub(1);
    template.segments.len() == segments.len()
        && template
            .segments
            .iter()
            .zip(segments)
            .enumerate()
            .all(|(i, (part, value))| {
                let mut value = value.as_str();
                if i == last {
                    match (value.split_once(':'), template.verb.as_str()) {
                        (None, "") => {}
                        (Some((base, verb)), wanted) if wanted == verb && !verb.is_empty() => {
                            value = base;
                        }
                        _ => return false,
                    }
                }
                if part.starts_with('{') {
                    !value.is_empty()
                } else {
                    part == value
                }
            })
}

fn route(
    service: &'static Service,
    http_method: &str,
    segments: &[String],
) -> Option<&'static Template> {
    service
        .templates()
        .iter()
        .filter(|t| t.http_method == http_method && matches(t, segments))
        .reduce(|best, t| {
            let rank = |t: &Template| rules::specificity(t.segments.iter().map(String::as_str));
            if rank(t) > rank(best) { t } else { best }
        })
}

/// The place that a flat path names after its project.
fn flat_place(tail: &[String]) -> Result<(String, String)> {
    let unplaced = || invalid("Resource paths must name global, regions/{region} or zones/{zone}.");
    match tail {
        [global, ..] if global == "global" => Ok(("global".into(), String::new())),
        [kind, place, _, ..] if kind == "regions" || kind == "zones" => {
            Ok((format!("{kind}/{place}"), place.clone()))
        }
        _ => Err(unplaced()),
    }
}

fn query(raw: &str, method: &Method) -> Result<Map> {
    let bytes = raw.as_bytes();
    let escaped = |i: usize| {
        bytes
            .get(i + 1..i + 3)
            .is_some_and(|digits| digits.iter().all(u8::is_ascii_hexdigit))
    };
    if bytes.contains(&b';') || (0..bytes.len()).any(|i| bytes[i] == b'%' && !escaped(i)) {
        return Err(invalid("Malformed query parameters."));
    }
    let mut given: BTreeMap<String, Vec<String>> = BTreeMap::new();
    for (key, value) in form_urlencoded::parse(bytes) {
        given
            .entry(key.into_owned())
            .or_default()
            .push(value.into_owned());
    }
    let mut params = Map::new();
    for (key, values) in given {
        if SYSTEM.contains(&key.as_str()) {
            let served: &[&str] = match key.as_str() {
                "alt" => &["json"],
                "$.xgafv" => &["1", "2"],
                _ => continue,
            };
            if values.len() != 1 || !served.contains(&values[0].as_str()) {
                return Err(invalid("Only alt=json responses are supported."));
            }
            continue;
        }
        let parameter = method
            .parameters
            .get(&key)
            .filter(|p| p.location == "query")
            .ok_or_else(|| {
                invalid(format!(
                    "Invalid JSON payload received. Unknown name {key:?}: Cannot bind query parameter."
                ))
            })?;
        if values.len() != 1 && !parameter.repeated {
            return Err(invalid(format!(
                "Query parameter {key:?} must appear once."
            )));
        }
        let value = value::parameter(parameter, &values[0])?;
        params.insert(key, value);
    }
    Ok(params)
}

pub(super) fn prepare<'a>(
    service: &'static Service,
    host: &'a dyn Host,
    subject: &str,
    req: &Request<Vec<u8>>,
    permission: &mut Option<String>,
) -> Result<Call<'a>> {
    let model = service.model();
    let api = &service.api;
    let prefix = split(&model.service_path);
    let parts = split(req.uri().path());
    let parts = parts[1..].strip_prefix(&prefix[..]).ok_or_else(nowhere)?;
    let segments = parts
        .iter()
        .map(|part| {
            percent_encoding::percent_decode_str(part)
                .decode_utf8()
                .ok()
                .filter(|text| !text.is_empty())
                .map(|text| text.into_owned())
                .ok_or_else(nowhere)
        })
        .collect::<Result<Vec<String>>>()?;
    let found = route(service, req.method().as_str(), &segments).ok_or_else(nowhere)?;
    let (Some(bound), Some(method)) = (
        api.bindings.get(&found.method),
        model.methods.get(&found.method),
    ) else {
        return Err(failure(
            "UNIMPLEMENTED",
            api.refusal(&model.name, &found.method),
        ));
    };
    if subject.is_empty() {
        return Err(failure(
            "UNAUTHENTICATED",
            "Request had invalid authentication credentials.",
        ));
    }
    let start = segments
        .iter()
        .position(|s| s == "projects")
        .filter(|i| i + 1 < segments.len())
        .ok_or_else(|| invalid("Resource names must start with projects/{project}."))?;
    let mut path = segments[start..].join("/");
    if !found.verb.is_empty() {
        path.truncate(path.len() - found.verb.len() - 1);
    }
    if let [.., before, last] = found.segments.as_slice()
        && found.verb.is_empty()
        && matches!(bound.kind, Kind::Set | Kind::OperationGet)
        && !last.starts_with('{')
        && before.starts_with('{')
    {
        // A literal behind the resource is a verb too: .../disks/{disk}/resize.
        path.truncate(path.rfind('/').ok_or_else(internal)?);
    }
    let tail = &segments[start + 2..];
    let (place, location) = if api.placed() {
        flat_place(tail)?
    } else if api.scope == "location" && !bound.collection.is_empty()
        || path.contains("/locations/")
    {
        match tail {
            [kind, location, ..] if kind == "locations" => (String::new(), location.clone()),
            _ => {
                return Err(invalid("Resource names must include locations/{location}."));
            }
        }
    } else {
        (String::new(), String::new())
    };
    let params = query(req.uri().query().unwrap_or_default(), method)?;
    for name in &bound.refuse {
        if params
            .get(name)
            .is_some_and(|v| *v != "" && *v != false && *v != 0)
        {
            return Err(invalid(format!(
                "Parameter {name:?} is not supported by the simulator."
            )));
        }
    }
    let now = OffsetDateTime::from_unix_timestamp_nanos(i128::from(host.unix_millis()) * 1_000_000)
        .map_err(|_| internal())?;
    let mut call = Call {
        host,
        service,
        id: found.method.as_str(),
        method,
        bound,
        path,
        project: segments[start + 1].clone(),
        location,
        params,
        body: Map::new(),
        place,
        now,
        stamp: now.format(&Rfc3339).map_err(|_| internal())?,
        target: String::new(),
    };
    *permission = Some(call.permission());
    call.authorize(subject)?;
    if bound.hooks.check_query.is_some() {
        hooks::query(service.name(), call.id, &call.params)?;
    }
    call.read_body(req.body())?;
    if bound.hooks.check.is_some() {
        hooks::check(service.name(), call.id, &mut call.body)?;
    }
    call.path = rules::normalize(&call.path);
    Ok(call)
}

impl Call<'_> {
    pub fn flat(&self) -> bool {
        self.service.api.flat()
    }

    pub fn collection(&self) -> Result<&'static Collection> {
        self.find_collection().ok_or_else(internal)
    }

    pub fn find_collection(&self) -> Option<&'static Collection> {
        self.service.api.collections.get(&self.bound.collection)
    }

    /// The last part of the official ID, such as `insert`.
    pub fn verb(&self) -> &'static str {
        self.id.rsplit('.').next().unwrap_or_default()
    }

    pub fn permission(&self) -> String {
        let kind = self.bound.kind;
        if !self.bound.permission.is_empty() {
            return self.bound.permission.clone();
        }
        if matches!(kind, Kind::OperationGet | Kind::OperationList) {
            // The resource of the operations gives the name, such as
            // `operations` or `zoneOperations`.
            let resource = self.id.rsplit('.').nth(1).unwrap_or_default();
            return format!("{}.{resource}.{}", self.service.name(), kind.verb());
        }
        let prefix = self
            .find_collection()
            .map_or("", |collection| &collection.permission);
        let verb = if kind == Kind::Set {
            self.verb()
        } else {
            kind.verb()
        };
        format!("{prefix}.{verb}")
    }

    /// A caller who is refused does not learn whether the resource exists.
    fn authorize(&self, subject: &str) -> Result<()> {
        if !matches!(self.project.as_str(), PROJECT | NUMBER) || subject != OWNER {
            return Err(failure(
                "PERMISSION_DENIED",
                format!(
                    "Permission '{}' denied on resource '{}' (or it may not exist).",
                    self.permission(),
                    self.path
                ),
            ));
        }
        let api = &self.service.api;
        let collection = self.find_collection();
        if self.location.is_empty()
            || self.location == "-"
                && self.bound.kind == Kind::List
                && collection.is_some_and(|c| c.every_location)
        {
            return Ok(());
        }
        if let Some(c) = collection {
            if c.global && self.location != "global" {
                return Err(invalid(format!(
                    "Location {:?} is not supported: {} exist only in location global.",
                    self.location, c.id
                )));
            }
            if c.regional && self.location == "global" {
                return Err(invalid(format!(
                    "The {} collection requires a region.",
                    c.id
                )));
            }
        }
        let mut place = rules::Place {
            flat: api.placed(),
            ..rules::Place::default()
        };
        if api.placed() {
            place.zonal = self.place.starts_with("zones/");
            place.regional = !place.zonal;
        } else if let Some(c) = collection {
            place.zonal = c.zonal;
            place.regional = !c.zonal;
        } else {
            // Operations and directories stand in both kinds of location.
            place.zonal = api.collections.values().any(|c| c.zonal);
            place.regional = true;
        }
        if !rules::located(&self.location, place, &api.unavailable) {
            return Err(invalid(format!(
                "Location {:?} is not supported by the simulator.",
                self.location
            )));
        }
        Ok(())
    }

    fn read_body(&mut self, data: &[u8]) -> Result<()> {
        if data.len() > rules::REQUEST_LIMIT {
            return Err(invalid("Requests are limited to 256 KiB."));
        }
        let blank = data.iter().all(u8::is_ascii_whitespace);
        if self.method.request.is_empty() {
            if !blank {
                return Err(invalid("This method does not accept a request body."));
            }
            return Ok(());
        }
        let raw: Map = if blank {
            Map::new()
        } else {
            // As in Go's decoder, null is an empty request.
            serde_json::from_slice::<Option<Map>>(data)
                .map_err(|_| invalid("Invalid JSON payload received."))?
                .unwrap_or_default()
        };
        let schema = self
            .service
            .schema(&self.method.request)
            .ok_or_else(internal)?;
        let body = Decoder::new(self.service.model()).decode(schema, raw.into(), "", 0)?;
        let Value::Object(body) = body else {
            return Err(internal());
        };
        if let Some(c) = self.find_collection()
            && let Some(field) = c.unsupported.iter().find(|f| body.contains_key(*f))
        {
            return Err(invalid(format!(
                "Field {field:?} is not supported by the simulator."
            )));
        }
        self.body = body;
        Ok(())
    }

    pub fn run(mut self, tx: &Transaction<'_>) -> Result<Value> {
        match self.bound.kind {
            _ if self.bound.hooks.read.is_some() => hooks::read(&self),
            Kind::Create | Kind::Patch | Kind::Replace | Kind::Delete | Kind::Set => {
                self.change(tx)
            }
            Kind::Get => self.get(tx),
            Kind::List => self.list(tx),
            Kind::OperationGet => self.operation(tx),
            Kind::OperationList => self.operations(tx),
        }
    }

    pub fn text(&self, parameter: &str) -> &str {
        self.params
            .get(parameter)
            .and_then(Value::as_str)
            .unwrap_or_default()
    }

    pub fn set(&self, parameter: &str) -> bool {
        self.params.get(parameter) == Some(&Value::Bool(true))
    }

    /// Whether the request only asks for the checks.
    pub fn dry(&self) -> bool {
        self.set("validateOnly")
    }

    pub fn hex<const N: usize>(&self) -> Result<String> {
        random_hex::<N>(self.host).map_err(|_| internal())
    }

    fn bytes(&self) -> Result<[u8; 8]> {
        let mut bytes = [0; 8];
        self.host.random(&mut bytes).map_err(|_| internal())?;
        Ok(bytes)
    }

    /// A number that the server gives, with 19 digits as at Compute Engine.
    pub fn number(&self) -> Result<String> {
        let n = u64::from_be_bytes(self.bytes()?);
        Ok((n & !(1 << 63) | 1 << 62).to_string())
    }

    pub fn fingerprint(&self) -> Result<String> {
        use base64::{Engine, engine::general_purpose::STANDARD};
        Ok(STANDARD.encode(self.bytes()?))
    }

    /// The scope of the request in its project.
    pub fn root(&self) -> String {
        let mut root = format!("projects/{PROJECT}");
        if !self.place.is_empty() {
            root = format!("{root}/{}", self.place);
        } else if !self.location.is_empty() {
            root = format!("{root}/locations/{}", self.location);
        }
        root
    }

    pub fn link(&self, name: &str) -> String {
        format!("{}{name}", self.service.api.self_link)
    }

    /// The segment of the collection in the official path.
    pub fn segment(&self) -> &'static str {
        let last = self.method.flat().rsplit('/').next().unwrap_or_default();
        last.split(':').next().unwrap_or_default()
    }
}
