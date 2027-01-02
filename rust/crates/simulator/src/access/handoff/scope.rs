use super::super::{Input, MAX_BODY, Reply, error};
use serde::de::{self, MapAccess, Visitor};

pub use tenka_sim_rules::handoff::Scope;
use tenka_sim_rules::handoff::{Fields, Route};
struct Destination;
impl<'de> Visitor<'de> for Destination {
    type Value = Fields;
    fn expecting(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("a console destination")
    }
    fn visit_map<M: MapAccess<'de>>(self, mut map: M) -> Result<Fields, M::Error> {
        let mut fields = Fields::default();
        while let Some(key) = map.next_key::<String>()? {
            match key.to_ascii_lowercase().as_str() {
                "region" => {
                    if let Some(value) = map.next_value::<Option<String>>()? {
                        fields.region = value;
                    }
                }
                "parametername" => fields.parameter = map.next_value()?,
                "instanceid" => fields.instance = map.next_value()?,
                "inventoryinstanceid" => fields.inventory = map.next_value()?,
                "cloudshell" => {
                    if let Some(value) = map.next_value::<Option<bool>>()? {
                        fields.shell = value;
                    }
                }
                _ => return Err(de::Error::custom("unknown console destination field")),
            }
        }
        Ok(fields)
    }
}

pub(super) fn decode(body: &[u8], inventory_available: bool) -> Result<Scope, Reply> {
    let invalid = || error(400, "Invalid console destination");
    if body.len() > MAX_BODY {
        return Err(invalid());
    }
    let mut decoder = serde_json::Deserializer::from_slice(body);
    let fields =
        de::Deserializer::deserialize_map(&mut decoder, Destination).map_err(|_| invalid())?;
    decoder.end().map_err(|_| invalid())?;
    Scope::validate(fields, inventory_available).map_err(|why| error(400, why))
}
pub(super) fn allows(scope: &Scope, r: &Input) -> bool {
    let h = r.headers();
    let value = |name: &str| h.get(name).map(|v| v.as_bytes()).unwrap_or_default();
    scope.allows(Route {
        method: r.method().as_str(),
        path: r.uri().path(),
        query: !r.uri().query().unwrap_or_default().is_empty(),
        signed: !value("authorization").is_empty() || !value("x-amz-security-token").is_empty(),
        origin: !value("origin").is_empty(),
        duplicate: [
            "content-type",
            "x-amz-target",
            "x-simulator-service",
            "x-simulator-region",
            "x-simulator-principal",
        ]
        .iter()
        .any(|k| h.get_all(*k).iter().count() > 1),
        service: value("x-simulator-service"),
        content: value("content-type"),
        target: value("x-amz-target"),
        region: value("x-simulator-region"),
        credentials: [
            "authorization",
            "x-amz-security-token",
            "x-simulator-token",
            "x-simulator-principal",
        ]
        .iter()
        .any(|k| h.contains_key(*k)),
    })
}
