//! The asset types of the user guide and what their metadata has to be.
use super::{
    invalid,
    upload::{File, too_large},
};
use tenka_sim_aws_catalog::{dispatch::Fields, raw::Raw, value::Failure};

/// "up to 6 MB of base64-encoded binary content". The model writes the 6 MB as
/// 6291456 bytes.
pub(super) const ASSET_BYTES: usize = 6 << 20;
/// "at most 100 files" of an imported skill.
pub(super) const SKILL_FILES: usize = 100;
/// "must not exceed 25 KB", and "100 KB" for a memory.
const GUIDE_BYTES: usize = 25 << 10;
const MEMORY_BYTES: usize = 100 << 10;
/// "minimum 10 characters, maximum 50,000 characters" for a system prompt.
const PROMPT: std::ops::RangeInclusive<usize> = 10..=50_000;
/// "Skills per custom agent".
const AGENT_SKILLS: usize = 200;
/// Bounds of the simulator.
pub(super) const METADATA_BYTES: usize = 32 << 10;
const ITEMS: usize = 500;

const AGENT_TYPES: &[&str] = &[
    "GENERIC",
    "CHAT",
    "INCIDENT_TRIAGE",
    "INCIDENT_RCA",
    "INCIDENT_MITIGATION",
    "INCIDENT_UI",
    "PREVENTION",
    "CODE_CHANGE_RISK_ANALYSIS",
    "RELEASE_TESTING",
];

enum Rule {
    /// A whole number that is not negative.
    Number,
    OneOf(&'static [&'static str]),
    /// The most characters, and the documented form.
    Text(usize, Option<fn(&str) -> bool>),
}

#[derive(Clone, Copy)]
enum Preset {
    Text(&'static str),
    Empty,
}

/// A key of the metadata of an asset.
struct Key {
    name: &'static str,
    rule: Rule,
    required: bool,
    /// The most values of a list.
    many: Option<usize>,
    /// The asset type that a value is the ID of.
    of: Option<&'static str>,
    preset: Option<Preset>,
    /// Only the request that creates the asset sets it.
    fixed: bool,
}

const fn key(name: &'static str, rule: Rule) -> Key {
    Key {
        name,
        rule,
        required: false,
        many: None,
        of: None,
        preset: None,
        fixed: false,
    }
}
const fn text(name: &'static str, most: usize) -> Key {
    key(name, Rule::Text(most, None))
}
const fn formed(name: &'static str, most: usize, form: fn(&str) -> bool) -> Key {
    key(name, Rule::Text(most, Some(form)))
}
const fn required(key: Key) -> Key {
    Key {
        required: true,
        ..key
    }
}
const fn many(key: Key) -> Key {
    Key {
        many: Some(ITEMS),
        ..key
    }
}
/// A list of the IDs of other assets, empty in a new asset.
const fn named(name: &'static str, most: usize, of: &'static str) -> Key {
    Key {
        many: Some(most),
        of: Some(of),
        preset: Some(Preset::Empty),
        ..text(name, 128)
    }
}
const fn preset(key: Key, value: &'static str) -> Key {
    Key {
        preset: Some(Preset::Text(value)),
        ..key
    }
}
const AGENTS: Key = many(required(key("agent_types", Rule::OneOf(AGENT_TYPES))));
const MUST_SAY: Key = required(text("description", 1024));

pub(super) struct Kind {
    pub name: &'static str,
    pub says: &'static str,
    /// The most assets of the type in a space, and of memories in a store.
    pub limit: Option<i64>,
    /// The most files of one asset.
    pub files: usize,
    /// The most bytes of a file, which then has to be text.
    bytes: Option<usize>,
    /// The key that no two assets of the type share.
    pub unique: Option<&'static str>,
    /// Whether the agent types tell which agents load the asset.
    scoped: bool,
    keys: &'static [Key],
}

const KIND: Kind = Kind {
    name: "",
    says: "",
    limit: None,
    files: 1,
    bytes: None,
    unique: None,
    scoped: false,
    keys: &[],
};

/// In the order of their names, as are the keys of each.
pub(super) const KINDS: &[Kind] = &[
    Kind {
        name: "agents_md",
        says: "Standing instructions for one agent type.",
        bytes: Some(GUIDE_BYTES),
        unique: Some("agent_type"),
        scoped: true,
        keys: &[required(key("agent_type", Rule::OneOf(AGENT_TYPES)))],
        ..KIND
    },
    Kind {
        name: "attachment",
        says: "A text or binary file that an agent can refer to.",
        keys: &[
            required(formed("extension", 32, extension)),
            required(text("filename", 255)),
            required(key("size", Rule::Number)),
        ],
        ..KIND
    },
    Kind {
        name: "custom_agent",
        says: "An agent with its own system prompt, tools, skills and memory stores.",
        limit: Some(200),
        bytes: Some(4 * *PROMPT.end()),
        unique: Some("name"),
        keys: &[
            named("memory_stores", ITEMS, "memory_store"),
            required(formed("name", 64, slug)),
            named("skills", AGENT_SKILLS, "skill"),
            Key {
                preset: Some(Preset::Empty),
                ..many(text("tools", 256))
            },
        ],
        ..KIND
    },
    Kind {
        name: "feedback",
        says: "A customer's feedback on one agent execution.",
        keys: &[
            AGENTS,
            Key {
                fixed: true,
                ..text("execution_id", 128)
            },
        ],
        ..KIND
    },
    Kind {
        name: "memory",
        says: "A memory file that belongs to a memory store.",
        limit: Some(200),
        bytes: Some(MEMORY_BYTES),
        keys: &[
            MUST_SAY,
            Key {
                of: Some("memory_store"),
                ..required(text("memory_store_id", 128))
            },
            required(formed("name", 255, slug_path)),
        ],
        ..KIND
    },
    Kind {
        name: "memory_store",
        says: "A container of related memories.",
        limit: Some(50),
        unique: Some("name"),
        scoped: true,
        keys: &[AGENTS, MUST_SAY, required(formed("name", 128, slug))],
        ..KIND
    },
    Kind {
        name: "skill",
        says: "Instructions and reference material that an agent loads when they are relevant.",
        limit: Some(200),
        files: SKILL_FILES,
        scoped: true,
        keys: &[
            AGENTS,
            MUST_SAY,
            many(text("enable_tools", 256)),
            required(formed("name", 64, slug)),
            preset(key("skill_type", Rule::OneOf(&["USER"])), "USER"),
            preset(
                key("status", Rule::OneOf(&["ACTIVE", "INACTIVE"])),
                "ACTIVE",
            ),
        ],
        ..KIND
    },
    Kind {
        name: "test_profile",
        says: "The configuration of a release test.",
        keys: &[
            text("api_spec", METADATA_BYTES),
            formed("credentials_secret_arn", 2048, secret_arn),
            text("description", 1024),
            formed("name", 128, slug),
            required(formed("target_url", 2048, http)),
            required(key(
                "test_agent_type",
                Rule::OneOf(&["releaseUiTesting", "releaseApiTesting"]),
            )),
            many(key(
                "test_personas",
                Rule::OneOf(&["guest", "authenticated"]),
            )),
        ],
        ..KIND
    },
];

fn lower(b: u8) -> bool {
    b.is_ascii_lowercase() || b.is_ascii_digit()
}
fn blank(c: char) -> bool {
    matches!(c, '\t' | '\n' | '\x0c' | '\r' | ' ')
}
fn slug(text: &str) -> bool {
    let whole = text.bytes().all(|b| lower(b) || b == b'-');
    whole && !text.is_empty() && !text.starts_with('-') && !text.ends_with('-')
}
fn slug_path(text: &str) -> bool {
    text.split(['/', '-'])
        .all(|part| !part.is_empty() && part.bytes().all(lower))
}
fn extension(text: &str) -> bool {
    !text.contains(|c| blank(c) || matches!(c, '.' | '/' | '\\'))
}
/// The host has no @: credentials belong in `credentials_secret_arn`, and an
/// asset is shown to everyone who reads the space.
fn http(text: &str) -> bool {
    let rest = text
        .strip_prefix("https://")
        .or_else(|| text.strip_prefix("http://"));
    let host = rest.and_then(|rest| rest.split(['/', '?', '#']).next());
    host.is_some_and(|host| {
        !host.is_empty() && !host.contains(|c| blank(c) || c == '@' || c == '\\')
    })
}
fn secret_arn(text: &str) -> bool {
    let word = |text: &str, digits: bool| {
        !text.is_empty()
            && text
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b == b'-' || (digits && b.is_ascii_digit()))
    };
    let parts = text.splitn(7, ':').collect::<Vec<_>>();
    matches!(parts[..], ["arn", partition, "secretsmanager", region, account, "secret", name]
        if word(partition, false)
            && word(region, true)
            && account.len() == 12
            && account.bytes().all(|b| b.is_ascii_digit())
            && !name.is_empty()
            && !name.contains(blank))
}

impl Key {
    fn check(&self, value: &Raw) -> Result<(), Failure> {
        let name = self.name;
        if let Rule::Number = self.rule {
            return match value {
                Raw::Number(text) if text.parse::<i64>().is_ok_and(|n| n >= 0) => Ok(()),
                _ => Err(invalid(format!(
                    "metadata.{name} must be a whole number that is not negative."
                ))),
            };
        }
        let text = match value {
            Raw::String(text) if !text.is_empty() => text,
            _ => return Err(invalid(format!("metadata.{name} must be text."))),
        };
        match self.rule {
            Rule::OneOf(values) if !values.contains(&text.as_str()) => Err(invalid(format!(
                "metadata.{name} must be one of {}.",
                values.join(", ")
            ))),
            Rule::Text(most, _) if text.chars().count() > most => Err(invalid(format!(
                "metadata.{name} must have at most {most} characters."
            ))),
            Rule::Text(_, Some(form)) if !form(text) => Err(invalid(format!(
                "metadata.{name} does not have the documented form."
            ))),
            _ => Ok(()),
        }
    }

    /// The values of a key, which are one or a list.
    fn values<'a>(&self, value: &'a Raw) -> Result<&'a [Raw], Failure> {
        let Some(most) = self.many else {
            return Ok(std::slice::from_ref(value));
        };
        match value {
            Raw::Array(values) if values.len() <= most && !(self.required && values.is_empty()) => {
                Ok(values)
            }
            _ => Err(invalid(format!(
                "metadata.{} must be a list of at most {most} values, and of at least one if the key is required.",
                self.name
            ))),
        }
    }
}

impl Kind {
    pub(super) fn of(name: &str) -> Result<&'static Self, Failure> {
        KINDS.iter().find(|kind| kind.name == name).ok_or_else(|| {
            let names = KINDS.iter().map(|kind| kind.name).collect::<Vec<_>>();
            invalid(format!("assetType must be one of {}.", names.join(", ")))
        })
    }

    /// The metadata of the next version: what the asset has, or what a new one
    /// starts with, and what the request sets.
    pub(super) fn merged(
        &self,
        held: Option<&Fields>,
        sent: Option<&Fields>,
    ) -> Result<Fields, Failure> {
        let mut metadata = held.cloned().unwrap_or_default();
        for key in self.keys {
            let preset = key
                .preset
                .filter(|_| held.is_none())
                .map(|preset| match preset {
                    Preset::Text(text) => Raw::String(text.into()),
                    Preset::Empty => Raw::Array(Vec::new()),
                });
            if let Some(preset) = preset {
                metadata.insert(key.name.into(), preset);
            }
            if key.fixed && held.is_some() && sent.is_some_and(|sent| sent.contains_key(key.name)) {
                return Err(invalid(format!("metadata.{} cannot be changed.", key.name)));
            }
        }
        metadata.extend(sent.cloned().unwrap_or_default());
        if !self.keys.iter().any(|key| key.name == "status") {
            // "the field is dropped from the response"
            metadata.remove("status");
        }
        Ok(metadata)
    }

    /// Compare metadata with the documented keys of the type.
    pub(super) fn check(&self, metadata: &Fields) -> Result<(), Failure> {
        for key in self.keys {
            let Some(value) = metadata.get(key.name) else {
                if key.required {
                    return Err(invalid(format!("metadata.{} is required.", key.name)));
                }
                continue;
            };
            let values = key.values(value)?;
            for (at, value) in values.iter().enumerate() {
                key.check(value)?;
                if let Raw::String(id) = value
                    && key.of.is_some()
                    && values[..at].contains(value)
                {
                    return Err(invalid(format!("metadata.{} names {id} twice.", key.name)));
                }
            }
        }
        for name in metadata.keys() {
            if !self.keys.iter().any(|key| key.name == name) {
                let name = name.chars().take(100).collect::<String>();
                return Err(invalid(format!(
                    "metadata.{name} is not a documented key of this asset type."
                )));
            }
        }
        match self.scoped {
            true => scope(metadata),
            false => Ok(()),
        }
    }

    /// Check the files that a request brings.
    pub(super) fn accepts(&self, files: &[File]) -> Result<(), Failure> {
        for file in files {
            if self.files > 1 && (file.path == "scripts" || file.path.starts_with("scripts/")) {
                return Err(invalid(
                    "A skill with a scripts/ directory is not accepted.",
                ));
            }
            let (Some(body), Some(most)) = (&file.body, self.bytes) else {
                continue;
            };
            if !file.text {
                return Err(invalid("The file of this asset type must be text."));
            }
            if body.len() > most {
                return Err(too_large(format!(
                    "The file of this asset type must be at most {most} bytes."
                )));
            }
            let length = String::from_utf8_lossy(body).chars().count();
            if self.name == "custom_agent" && !PROMPT.contains(&length) {
                return Err(invalid(format!(
                    "The system prompt of a custom agent must have {} to {} characters.",
                    PROMPT.start(),
                    PROMPT.end()
                )));
            }
        }
        Ok(())
    }

    /// The asset types and the IDs that the metadata names.
    pub(super) fn names<'a>(&self, metadata: &'a Fields) -> Vec<(&'static str, &'a str)> {
        let named = |key: &Key| Some((key.of?, key.values(metadata.get(key.name)?).ok()?));
        let ids = self.keys.iter().filter_map(named);
        ids.flat_map(|(of, ids)| {
            ids.iter().filter_map(move |id| match id {
                Raw::String(id) => Some((of, id.as_str())),
                _ => None,
            })
        })
        .collect()
    }
}

/// Whether the agent types can be chosen together.
fn scope(metadata: &Fields) -> Result<(), Failure> {
    let agents = match (metadata.get("agent_types"), metadata.get("agent_type")) {
        (Some(Raw::Array(agents)), _) => agents.as_slice(),
        (_, Some(agent)) => std::slice::from_ref(agent),
        _ => &[],
    };
    let is = |agent: &Raw, name: &str| matches!(agent, Raw::String(text) if text == name);
    if matches!(agents, [agent] if is(agent, "RELEASE_TESTING")) {
        return Err(invalid("RELEASE_TESTING cannot be the only agent type."));
    }
    if agents.len() > 1 && agents.iter().any(|agent| is(agent, "GENERIC")) {
        return Err(invalid(
            "GENERIC cannot be combined with other agent types.",
        ));
    }
    Ok(())
}
