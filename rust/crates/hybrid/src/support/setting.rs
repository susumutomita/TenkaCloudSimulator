//! What a setting of an AWS account is, and which request changes which one. It
//! reads nothing and asks nobody.
use crate::{
    failure::EmulatorFailure,
    sign::{Signature, hex},
};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};
use sha2::{Digest, Sha256};
use std::fmt;
use tenka_sim_rules::sdk::OPERATOR;

pub const PARAMETERS: &str = "AmazonSSM.";
pub const SHIELD: &str = "AWSShield_20160616.";
/// Shield is a global service.
pub const SHIELD_REGION: &str = "us-east-1";
pub const DEFAULT_KEY: &str = "alias/aws/ssm";

/// One thing that somebody sets once in an AWS account.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", default)]
pub struct Setting {
    pub service: String,
    pub region: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    /// The input that creates a Systems Manager parameter.
    #[serde(skip_serializing_if = "Map::is_empty")]
    pub parameter: Map<String, Value>,
}

impl Setting {
    pub fn subscription() -> Self {
        Self {
            service: "shield".into(),
            region: SHIELD_REGION.into(),
            ..Self::default()
        }
    }

    pub fn named_parameter(region: &str, name: &str) -> Self {
        Self {
            service: "ssm".into(),
            region: region.into(),
            name: name.into(),
            parameter: Map::new(),
        }
    }

    pub fn id(&self) -> String {
        let text = format!("{}\0{}\0{}", self.service, self.region, self.name);
        hex(&Sha256::digest(text))
    }

    pub fn is_parameter(&self) -> bool {
        self.service == "ssm"
    }

    pub fn value(&self) -> &str {
        self.parameter
            .get("Value")
            .and_then(Value::as_str)
            .unwrap_or_default()
    }

    /// Whether a request means this parameter by its name or its ARN.
    fn named(&self, name: &str) -> bool {
        name == self.name
            || name.ends_with(&format!(
                ":parameter/{}",
                self.name.strip_prefix('/').unwrap_or(&self.name)
            ))
    }
}

/// It leaves the value out, so that no message can show it.
impl fmt::Display for Setting {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        if self.service == "shield" {
            return f.write_str("the Shield Advanced subscription");
        }
        write!(f, "the parameter {:?} in {}", self.name, self.region)
    }
}

/// Why the emulator does not have a kept setting.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Lack {
    /// The simulator still tries to give it.
    Owed,
    /// The emulator refuses it, or has another value under this name.
    Refused,
}

/// What the emulator has in the place of a setting.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Unlike {
    Another,
    Missing,
}

impl fmt::Display for Unlike {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            Self::Another => "the AWS Emulator has another one with this name",
            Self::Missing => "the AWS Emulator does not have it",
        })
    }
}

impl std::error::Error for Unlike {}

/// Whether a request can change a setting that is kept.
pub fn changes(service: &str, target: &str) -> bool {
    match service {
        "ssm" => matches!(
            target.strip_prefix(PARAMETERS),
            Some(
                "PutParameter"
                    | "DeleteParameter"
                    | "DeleteParameters"
                    | "AddTagsToResource"
                    | "RemoveTagsFromResource"
            )
        ),
        "shield" => matches!(
            target.strip_prefix(SHIELD),
            Some("CreateSubscription" | "DeleteSubscription")
        ),
        _ => false,
    }
}

/// What a request says about settings. Go reads the names of members without
/// regard to their case, and so does this.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Asked {
    pub name: String,
    pub value: String,
    pub overwrite: bool,
    resource: String,
    resource_type: String,
    names: Vec<String>,
}

impl Asked {
    /// Nothing if a member has another type than AWS gives it.
    pub fn read(body: &[u8]) -> Option<Self> {
        let mut asked = Self::default();
        let input: Option<Map<String, Value>> = serde_json::from_slice(body).ok()?;
        for (member, value) in input.unwrap_or_default() {
            if value.is_null() {
                continue;
            }
            let text = || value.as_str().map(str::to_owned);
            match member.to_ascii_lowercase().as_str() {
                "name" => asked.name = text()?,
                "value" => asked.value = text()?,
                "resourceid" => asked.resource = text()?,
                "resourcetype" => asked.resource_type = text()?,
                "overwrite" => asked.overwrite = value.as_bool()?,
                "names" => asked.names = serde_json::from_value(value).ok()?,
                _ => {}
            }
        }
        Some(asked)
    }
}

/// What a request did to its settings.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Outcome {
    pub operator: bool,
    pub deletion: bool,
    pub tags: bool,
    /// As the request has them.
    names: Vec<String>,
    /// The value that it sets, if any.
    pub value: String,
    /// Nothing if the answer is lost, because the change can have happened.
    pub status: Option<u16>,
}

impl Outcome {
    pub fn good(&self) -> bool {
        self.status == Some(200)
    }

    /// Whether the answer alone shows that a setting is gone. The deletion of
    /// several parameters also succeeds if it does not take a name, such as an ARN.
    /// The subscription has the empty name of a request without one.
    pub fn deleted(&self, setting: &Setting) -> bool {
        self.deletion && self.good() && self.names.contains(&setting.name)
    }

    /// The operator can also delete a setting that the emulator does not take any
    /// more, and gets the answer that it does not exist.
    pub fn leaves_all(&self) -> bool {
        self.status.is_some() && !self.good() && !(self.operator && self.deletion)
    }

    /// Whether a setting that the emulator does not have is gone for good. Without
    /// an answer, nobody knows whether the role may delete it.
    pub fn ends_missing(&self) -> bool {
        self.deletion && (self.operator || self.good())
    }
}

/// The kept settings that a request names, because the emulator can lack another
/// one that nobody has deleted. If the request creates a setting that is not kept
/// yet, `created` is that one. The outcome has what is known before the answer. A
/// role that only creates a missing parameter sets no value: the emulator has the
/// kept one.
pub struct Meant {
    pub kept: Vec<Setting>,
    pub created: Option<Setting>,
    pub outcome: Outcome,
}

pub fn meant<'a>(
    all: impl Iterator<Item = &'a Setting>,
    signature: &Signature,
    target: &str,
    body: &[u8],
) -> Meant {
    let mut meant = Meant {
        kept: Vec::new(),
        created: None,
        outcome: Outcome {
            operator: signature.key == OPERATOR,
            deletion: target.contains(".Delete"),
            tags: target.contains("Tags"),
            ..Outcome::default()
        },
    };
    let shield = signature.service == "shield";
    let asked = if signature.service == "ssm" {
        match Asked::read(body) {
            Some(asked) => asked,
            None => return meant,
        }
    } else {
        Asked::default()
    };
    let names = &mut meant.outcome.names;
    names.clone_from(&asked.names);
    names.push(asked.name.clone());
    if asked.resource_type == "Parameter" {
        names.push(asked.resource);
    }
    meant.kept = all
        .filter(|one| {
            one.service == signature.service
                && (shield
                    || one.region == signature.region && names.iter().any(|name| one.named(name)))
        })
        .cloned()
        .collect();
    if meant.kept.is_empty() {
        meant.created = if shield {
            Some(Setting::subscription())
        } else {
            target
                .ends_with(".PutParameter")
                .then(|| Setting::named_parameter(&signature.region, &asked.name))
        };
    }
    if meant.outcome.operator || asked.overwrite {
        meant.outcome.value = asked.value;
    }
    meant
}

/// Whether the emulator refuses a setting itself, so that another attempt has the
/// same end.
pub fn is_final(error: &anyhow::Error) -> bool {
    EmulatorFailure::of(error).is_some_and(|failure| {
        failure.status < 500
            && failure.status != 429
            && !failure.code.contains("Throttl")
            && failure.code != "TooManyUpdates"
    })
}

/// Leaves the emulator's message out, which can repeat a value.
pub fn public_failure(error: &anyhow::Error) -> String {
    match EmulatorFailure::of(error) {
        Some(EmulatorFailure {
            operation, code, ..
        }) => {
            let code = if code.is_empty() { "an error" } else { code };
            format!("the AWS Emulator answered {operation} with {code}")
        }
        None => format!("{error:#}"),
    }
}

#[test]
fn a_request_names_the_settings_that_it_changes() {
    let all = [
        Setting::named_parameter("eu-west-1", "/tide/key"),
        Setting::named_parameter("us-east-1", "/tide/key"),
        Setting::named_parameter("us-east-1", "tide"),
        Setting::subscription(),
    ];
    let ask = |key: &str, service: &str, operation: &str, body: &str| {
        let signature = Signature {
            key: key.into(),
            date: String::new(),
            region: "us-east-1".into(),
            service: service.into(),
            headers: String::new(),
            mac: String::new(),
        };
        let target = format!("{PARAMETERS}{operation}");
        meant(all.iter(), &signature, &target, body.as_bytes())
    };
    let arn = r#"{"Names":["arn:aws:ssm:us-east-1:000000000000:parameter/tide/key","tide"]}"#;
    let mut several = ask("ASIAROLE", "ssm", "DeleteParameters", arn);
    assert_eq!(several.kept, all[1..3]);
    several.outcome.status = Some(200);
    assert!(!several.outcome.deleted(&all[1]) && several.outcome.deleted(&all[2]));
    let create = r#"{"Name":"/tide/new","Value":"ebb"}"#;
    let role = ask("ASIAROLE", "ssm", "PutParameter", create);
    assert_eq!(role.created.unwrap().name, "/tide/new");
    assert_eq!(role.outcome.value, "");
    assert_eq!(
        ask(OPERATOR, "ssm", "PutParameter", create).outcome.value,
        "ebb"
    );
    let document = r#"{"ResourceType":"Document","ResourceId":"tide"}"#;
    assert!(
        ask(OPERATOR, "ssm", "AddTagsToResource", document)
            .kept
            .is_empty()
    );
    let wrong = ask(OPERATOR, "ssm", "PutParameter", r#"{"Name":5}"#);
    assert!(wrong.kept.is_empty() && wrong.created.is_none());
    let end = ask("ASIAROLE", "shield", "DeleteSubscription", "");
    assert_eq!(end.kept, all[3..]);
    assert!(changes("shield", "AWSShield_20160616.DeleteSubscription"));
    assert!(!changes("ssm", "AmazonSSM.GetParameter"));
}
