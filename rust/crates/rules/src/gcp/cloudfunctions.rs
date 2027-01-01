//! Decisions for Cloud Functions v2: what a function may be, which files its
//! source may have and what a request to it may hold.
use super::rest::{Refusal, invalid};
use alloc::{collections::BTreeMap, format, string::String, vec::Vec};
use serde::{Deserialize, Deserializer, Serialize};

pub const REGIONS: [&str; 5] = [
    "us-central1",
    "us-east1",
    "us-west1",
    "europe-west1",
    "asia-northeast1",
];
pub const RUNTIME: &str = "python312";
pub const MOST_FUNCTIONS: usize = 50;
/// The seconds that a function may take.
pub const MOST_SECONDS: i64 = 20;
const MEMORY: &str = "128Mi";
const ACTIVE: &str = "ACTIVE";
const OPEN: &str = "ALLOW_ALL";
const ONCE: &str = "RETRY_POLICY_DO_NOT_RETRY";
const AGAIN: &str = "RETRY_POLICY_RETRY";

/// A google.cloud.functions.v2.Function.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Function {
    #[serde(skip_serializing_if = "unset")]
    pub name: String,
    #[serde(skip_serializing_if = "unset")]
    pub description: String,
    #[serde(skip_serializing_if = "unset")]
    pub build_config: BuildConfig,
    #[serde(skip_serializing_if = "unset")]
    pub service_config: ServiceConfig,
    #[serde(skip_serializing_if = "unset")]
    pub event_trigger: EventTrigger,
    #[serde(skip_serializing_if = "unset", deserialize_with = "specified")]
    pub state: String,
    #[serde(skip_serializing_if = "unset", deserialize_with = "specified")]
    pub environment: String,
    #[serde(skip_serializing_if = "unset")]
    pub labels: BTreeMap<String, String>,
    #[serde(skip_serializing_if = "unset")]
    pub create_time: String,
    #[serde(skip_serializing_if = "unset")]
    pub update_time: String,
    #[serde(skip_serializing_if = "unset")]
    pub url: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct BuildConfig {
    #[serde(skip_serializing_if = "unset")]
    pub runtime: String,
    #[serde(skip_serializing_if = "unset")]
    pub entry_point: String,
    #[serde(skip_serializing_if = "unset")]
    pub source: Source,
    #[serde(skip_serializing_if = "unset")]
    pub source_provenance: Provenance,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Source {
    #[serde(skip_serializing_if = "unset")]
    pub storage_source: StorageSource,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Provenance {
    #[serde(skip_serializing_if = "unset")]
    pub resolved_storage_source: StorageSource,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct StorageSource {
    #[serde(skip_serializing_if = "unset")]
    pub bucket: String,
    #[serde(skip_serializing_if = "unset")]
    pub object: String,
    #[serde(skip_serializing_if = "unset")]
    pub generation: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct ServiceConfig {
    #[serde(skip_serializing_if = "unset")]
    pub timeout_seconds: i64,
    #[serde(skip_serializing_if = "unset")]
    pub available_memory: String,
    #[serde(skip_serializing_if = "unset")]
    pub environment_variables: BTreeMap<String, String>,
    #[serde(skip_serializing_if = "unset")]
    pub max_instance_count: i64,
    #[serde(
        skip_serializing_if = "unset",
        rename = "maxInstanceRequestConcurrency"
    )]
    pub concurrency: i64,
    #[serde(skip_serializing_if = "unset", deserialize_with = "specified")]
    pub ingress_settings: String,
    #[serde(skip_serializing_if = "unset", rename = "allTrafficOnLatestRevision")]
    pub all_traffic: Option<bool>,
    #[serde(skip_serializing_if = "unset")]
    pub revision: String,
    #[serde(skip_serializing_if = "unset")]
    pub uri: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub struct EventTrigger {
    #[serde(skip_serializing_if = "unset")]
    pub trigger: String,
    #[serde(skip_serializing_if = "unset")]
    pub trigger_region: String,
    #[serde(skip_serializing_if = "unset")]
    pub event_type: String,
    #[serde(skip_serializing_if = "unset")]
    pub event_filters: Vec<Filter>,
    #[serde(skip_serializing_if = "unset", deserialize_with = "specified")]
    pub retry_policy: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(default)]
pub struct Filter {
    pub attribute: String,
    pub value: String,
    #[serde(skip_serializing_if = "unset")]
    pub operator: String,
}

fn unset<T: Default + PartialEq>(value: &T) -> bool {
    *value == T::default()
}

/// The unspecified value of an enum is the same as none.
fn specified<'de, D: Deserializer<'de>>(d: D) -> Result<String, D::Error> {
    let name = String::deserialize(d)?;
    Ok(if name.ends_with("_UNSPECIFIED") {
        String::new()
    } else {
        name
    })
}

fn or(text: &str, other: &str) -> String {
    (if text.is_empty() { other } else { text }).into()
}

impl EventTrigger {
    /// Whether the function gets events. The name of the trigger alone is what
    /// the service said of it.
    pub fn receives(&self) -> bool {
        !self.event_type.is_empty()
            || !self.event_filters.is_empty()
            || !self.trigger_region.is_empty()
            || !self.retry_policy.is_empty()
    }

    pub fn once(&self) -> bool {
        self.retry_policy != AGAIN
    }
}

impl Function {
    /// Takes the settings of given without what the service sets itself.
    pub fn configure(&mut self, given: Self) {
        let build = BuildConfig {
            source_provenance: core::mem::take(&mut self.build_config.source_provenance),
            ..given.build_config
        };
        let service = ServiceConfig {
            revision: core::mem::take(&mut self.service_config.revision),
            uri: core::mem::take(&mut self.service_config.uri),
            ..given.service_config
        };
        self.description = given.description;
        self.labels = given.labels;
        self.event_trigger = given.event_trigger;
        self.build_config = build;
        self.service_config = service;
    }

    /// Refuses what the simulator cannot do and fills in the defaults. shown is
    /// the runtime as a refusal writes it.
    pub fn settle(&mut self, shown: &str) -> Result<(), Refusal<'static>> {
        if self.description.chars().count() > 1000 {
            return Err(invalid("The description has more than 1000 characters."));
        }
        if self.environment == "GEN_1" {
            return Err(invalid(
                "The simulator has no 1st gen functions, so environment can only be GEN_2.",
            ));
        }
        self.build_config.check(shown)?;
        self.service_config.check()?;
        let t = &mut self.event_trigger;
        if t.receives() {
            let [filter] = &t.event_filters[..] else {
                return Err(one_filter());
            };
            if filter.attribute != "bucket" || !filter.operator.is_empty() {
                return Err(one_filter());
            }
            t.retry_policy = or(&t.retry_policy, ONCE);
        } else {
            *t = EventTrigger::default();
        }
        self.state = ACTIVE.into();
        self.environment = "GEN_2".into();
        let s = &mut self.service_config;
        if s.timeout_seconds == 0 {
            s.timeout_seconds = MOST_SECONDS;
        }
        s.available_memory = MEMORY.into();
        s.concurrency = 1;
        s.ingress_settings = OPEN.into();
        s.all_traffic = Some(true);
        Ok(())
    }
}

fn one_filter() -> Refusal<'static> {
    invalid(
        "eventTrigger.eventFilters must have one filter, for the attribute bucket. The simulator delivers the events of Cloud Storage.",
    )
}

impl BuildConfig {
    fn check(&self, shown: &str) -> Result<(), Refusal<'static>> {
        if self.runtime.is_empty() {
            return Err(invalid(format!(
                "buildConfig.runtime is required. The simulator has {RUNTIME}."
            )));
        }
        if self.runtime != RUNTIME {
            return Err(invalid(format!(
                "The simulator has no runtime {shown}, only {RUNTIME}."
            )));
        }
        if !self.entry_point.is_empty() && !valid_entry(&self.entry_point) {
            return Err(invalid(
                "buildConfig.entryPoint must be the name of a Python function.",
            ));
        }
        Ok(())
    }
}

const RESERVED: [&str; 6] = [
    "FUNCTION_TARGET",
    "FUNCTION_SIGNATURE_TYPE",
    "K_SERVICE",
    "K_REVISION",
    "K_CONFIGURATION",
    "PORT",
];
const MOST_VARIABLES: usize = 50;
/// The bytes of the names and the values.
const MOST_VARIABLE_BYTES: usize = 7 << 10;

impl ServiceConfig {
    fn check(&self) -> Result<(), Refusal<'static>> {
        if !(0..=MOST_SECONDS).contains(&self.timeout_seconds) {
            return Err(invalid(format!(
                "The simulator runs a function for at most {MOST_SECONDS} seconds, so serviceConfig.timeoutSeconds can be from 1 to {MOST_SECONDS}."
            )));
        }
        if !matches!(self.available_memory.as_str(), "" | MEMORY | "128M") {
            return Err(invalid(format!(
                "The simulator gives a function 128 MiB of memory, so serviceConfig.availableMemory can only be {MEMORY}."
            )));
        }
        if !(0..=1000).contains(&self.max_instance_count) {
            return Err(invalid(
                "serviceConfig.maxInstanceCount must be from 1 to 1000.",
            ));
        }
        if !matches!(self.concurrency, 0 | 1) {
            return Err(invalid(
                "The simulator runs one request at a time, so serviceConfig.maxInstanceRequestConcurrency can only be 1.",
            ));
        }
        if !matches!(self.ingress_settings.as_str(), "" | OPEN) {
            return Err(invalid(
                "The simulator does not filter where requests come from, so serviceConfig.ingressSettings can only be ALLOW_ALL.",
            ));
        }
        if self.all_traffic == Some(false) {
            return Err(invalid(
                "The simulator keeps only the latest revision, so serviceConfig.allTrafficOnLatestRevision can only be true.",
            ));
        }
        if self.environment_variables.len() > MOST_VARIABLES {
            return Err(invalid(format!(
                "A function has at most {MOST_VARIABLES} environment variables in the simulator."
            )));
        }
        let mut size = 0;
        for (name, value) in &self.environment_variables {
            size += name.len() + value.len();
            if size > MOST_VARIABLE_BYTES {
                return Err(invalid(format!(
                    "The environment variables of a function are larger than the limit of the simulator, {MOST_VARIABLE_BYTES} bytes."
                )));
            }
            if RESERVED.contains(&name.as_str()) {
                return Err(invalid(format!(
                    "The environment variable {name} is reserved."
                )));
            }
            if !is_name(name) || name.starts_with("X_GOOGLE_") || value.contains('\0') {
                return Err(invalid(
                    "The name of an environment variable has letters, digits and underscores, does not begin with a digit and does not begin with X_GOOGLE_.",
                ));
            }
        }
        Ok(())
    }
}

pub fn valid_id(id: &str) -> bool {
    let bytes = id.as_bytes();
    (4..=63).contains(&bytes.len())
        && bytes[0].is_ascii_lowercase()
        && !id.ends_with('-')
        && bytes
            .iter()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || *b == b'-')
}

/// A name of Python that has only ASCII characters.
fn is_name(text: &str) -> bool {
    text.bytes()
        .enumerate()
        .all(|(i, b)| b.is_ascii_alphabetic() || b == b'_' || i > 0 && b.is_ascii_digit())
        && !text.is_empty()
}

/// Whether text can be the name of the function that is called.
pub fn valid_entry(text: &str) -> bool {
    text.len() <= 128 && is_name(text)
}

/// The packages of which the simulator has a part, sorted.
const PROVIDED: [&str; 4] = ["cloudevents", "flask", "functions-framework", "markupsafe"];
/// The files of a source. The module of the simulator is one more.
const MOST_FILES: usize = 63;

/// A file in the source of a function.
pub struct File<'a> {
    /// None when it is not UTF-8.
    pub name: Option<&'a str>,
    /// The name as a refusal writes it.
    pub shown: &'a str,
    pub regular: bool,
    /// Whether another file has the name.
    pub taken: bool,
    /// Whether it is metadata of a package, which nothing loads.
    pub metadata: bool,
    /// How many files came before.
    pub before: usize,
}

impl File<'_> {
    /// quote writes a name as a refusal does.
    pub fn check(&self, quote: impl Fn(&str) -> String) -> Result<(), Refusal<'static>> {
        let safe = self.name.filter(|name| {
            (*name == "." || name.split('/').all(|part| !matches!(part, "" | "." | "..")))
                && !name.contains(['\\', '\0'])
        });
        let Some(name) = safe.filter(|_| self.regular && !self.taken) else {
            return Err(invalid(format!(
                "The source has a file that is not a regular one with a safe path of its own: {}.",
                self.shown
            )));
        };
        if !name.ends_with(".py") && !self.metadata {
            return Err(invalid(format!(
                "The source has the file {}. The simulator takes only Python files and requirements.txt.",
                self.shown
            )));
        }
        let top = top(name);
        if top.starts_with("_tcsim") || PROVIDED.contains(&top.replace('_', "-").as_str()) {
            return Err(invalid(format!(
                "The source has a module {} of its own. The simulator provides it.",
                quote(top)
            )));
        }
        if self.before == MOST_FILES {
            return Err(invalid(format!(
                "The source has more than {MOST_FILES} files."
            )));
        }
        Ok(())
    }
}

/// The module or the package of a path.
fn top(name: &str) -> &str {
    let name = name.strip_suffix(".py").unwrap_or(name);
    name.split('/').next().unwrap_or(name)
}

/// Whether the simulator has the package of a line of requirements.txt, which
/// has no comment and no white space around it.
fn provides(line: &str) -> bool {
    let end = line
        .find(|c: char| !(c.is_ascii_alphanumeric() || matches!(c, '.' | '_' | '-')))
        .unwrap_or(line.len());
    let (name, rest) = line.split_at(end);
    let mut rest = rest.trim_ascii_start();
    if let Some(extras) = rest.strip_prefix('[') {
        let Some((_, after)) = extras.split_once(']') else {
            return false;
        };
        rest = after.trim_ascii_start();
    }
    name.starts_with(|c: char| c.is_ascii_alphanumeric())
        && (rest.is_empty() || rest.starts_with(['<', '>', '=', '!', '~', ';']))
        && PROVIDED.contains(&name.replace('_', "-").to_ascii_lowercase().as_str())
}

/// Refuses a package that no one would install. quote writes a line as a refusal
/// does, also one that is not UTF-8.
pub fn check_requirements(
    file: &[u8],
    quote: impl Fn(&[u8]) -> String,
) -> Result<(), Refusal<'static>> {
    for line in file.split(|b| *b == b'\n') {
        let line = line.split(|b| *b == b'#').next().unwrap_or(line);
        let text = core::str::from_utf8(line);
        let line = text.map_or(line.trim_ascii(), |text| text.trim().as_bytes());
        if !line.is_empty() && !text.is_ok_and(|text| provides(text.trim())) {
            return Err(invalid(format!(
                "requirements.txt: the simulator installs no packages, so it cannot serve {}. It provides parts of {}.",
                quote(line),
                PROVIDED.join(", ")
            )));
        }
    }
    Ok(())
}

/// Whether a function may set a header of its answer. Cookies, caching and the
/// security policy stay with the simulator.
pub fn returns(header: &str) -> bool {
    [
        "content-type",
        "content-language",
        "content-disposition",
        "etag",
        "last-modified",
        "vary",
    ]
    .contains(&header.to_ascii_lowercase().as_str())
}
