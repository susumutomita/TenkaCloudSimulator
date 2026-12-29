use super::super::{Input, MAX_BODY, Reply, error};
use serde::{
    Serialize,
    de::{self, MapAccess, Visitor},
};

#[derive(Clone, Serialize)]
pub struct Scope {
    pub region: String,
    #[serde(flatten)]
    pub target: Target,
}

#[derive(Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub enum Target {
    ParameterName(String),
    InventoryInstanceId(String),
    InstanceId(String),
    CloudShell(bool),
}

#[derive(Default)]
struct Fields {
    region: String,
    parameter: Option<String>,
    instance: Option<String>,
    inventory: Option<String>,
    shell: bool,
}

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

fn instance(id: &str) -> bool {
    id.strip_prefix("i-").is_some_and(|s| {
        (8..=32).contains(&s.len()) && s.bytes().all(|b| matches!(b,b'0'..=b'9' | b'a'..=b'f'))
    })
}

fn parameter(name: &str) -> bool {
    name.len() <= 1011
        && name
            .strip_prefix('/')
            .unwrap_or(name)
            .split('/')
            .all(|part| {
                !part.is_empty()
                    && part
                        .bytes()
                        .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-' | b'.'))
            })
}

impl Scope {
    pub(super) fn decode(body: &[u8], inventory_available: bool) -> Result<Self, Reply> {
        let invalid = || error(400, "Invalid console destination");
        if body.len() > MAX_BODY {
            return Err(invalid());
        }
        let mut decoder = serde_json::Deserializer::from_slice(body);
        let Fields {
            region,
            parameter: name,
            instance: id,
            inventory,
            shell,
        } = de::Deserializer::deserialize_map(&mut decoder, Destination).map_err(|_| invalid())?;
        decoder.end().map_err(|_| invalid())?;
        let valid_region = matches!(
            region.as_str(),
            "us-east-1" | "us-west-2" | "ap-northeast-1" | "eu-west-1"
        );
        let target = match (name, id, inventory, shell) {
            (None, None, Some(id), false) => {
                if !inventory_available || !valid_region || !instance(&id) {
                    return Err(error(400, "Managed inventory destination unavailable"));
                }
                Target::InventoryInstanceId(id)
            }
            (None, None, None, true) if valid_region => Target::CloudShell(true),
            (None, Some(id), None, false) if valid_region && instance(&id) => {
                Target::InstanceId(id)
            }
            (Some(name), None, None, false) if valid_region && parameter(&name) => {
                Target::ParameterName(name)
            }
            _ => return Err(invalid()),
        };
        Ok(Self { region, target })
    }

    pub(super) fn destination(&self) -> String {
        let page = match self.target {
            Target::InventoryInstanceId(_) => "ssm-inventory",
            Target::CloudShell(_) => "cloudshell",
            _ => "home",
        };
        format!("/_simulator/console/#/{page}?region={}", self.region)
    }

    // This is the route boundary. The original STS binding separately enforces the
    // specific parameter, instance, inventory entry and role on every operation.
    pub(super) fn allows(&self, r: &Input) -> bool {
        let path = r.uri().path();
        let method = r.method().as_str();
        if method == "GET"
            && (path == "/_simulator/v1/capabilities"
                || path.starts_with("/_simulator/console/")
                || path.starts_with("/_simulator/docs/"))
        {
            return true;
        }
        let h = r.headers();
        let value = |name: &str| h.get(name).map(|v| v.as_bytes()).unwrap_or_default();
        if !r.uri().query().unwrap_or_default().is_empty()
            || !value("authorization").is_empty()
            || !value("x-amz-security-token").is_empty()
        {
            return false;
        }
        let origin = !value("origin").is_empty();
        match path {
            "/_simulator/v1/cloudshell" => return method == "GET" || origin,
            "/_simulator/v1/cloudshell/channel" => return method == "GET" && origin,
            _ => {}
        }
        if [
            "content-type",
            "x-amz-target",
            "x-simulator-service",
            "x-simulator-region",
            "x-simulator-principal",
        ]
        .iter()
        .any(|k| h.get_all(*k).iter().count() > 1)
        {
            return false;
        }
        let service = value("x-simulator-service");
        let content = value("content-type");
        let target = value("x-amz-target");
        let ssm = method == "POST"
            && path == "/"
            && content == b"application/x-amz-json-1.1"
            && (service.is_empty() || service == b"ssm");
        match self.target {
            Target::CloudShell(_) => false,
            Target::InstanceId(_) => match (method, path) {
                ("POST", "/") => {
                    service == b"ec2"
                        && target.is_empty()
                        && content.starts_with(b"application/x-www-form-urlencoded")
                }
                ("POST", "/_simulator/v1/terminal-control")
                | ("GET", "/_simulator/v1/terminal-readiness") => true,
                ("GET", path) => origin && path.starts_with("/_simulator/v1/terminal-channel/"),
                _ => false,
            },
            Target::InventoryInstanceId(_) => {
                let region = value("x-simulator-region");
                ssm && matches!(
                    target,
                    b"AmazonSSM.PutInventory" | b"AmazonSSM.ListInventoryEntries"
                ) && (region.is_empty() || region == self.region.as_bytes())
                    && [
                        "authorization",
                        "x-amz-security-token",
                        "x-simulator-token",
                        "x-simulator-principal",
                    ]
                    .iter()
                    .all(|k| !h.contains_key(*k))
            }
            Target::ParameterName(_) => {
                ssm && matches!(
                    target,
                    b"AmazonSSM.GetParameter" | b"AmazonSSM.PutParameter"
                )
            }
        }
    }
}
