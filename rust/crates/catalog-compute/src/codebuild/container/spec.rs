//! The buildspec of a build that runs in a container. The shell of the
//! container interprets the commands. A key whose effect the simulator cannot
//! give is refused, so that no build silently differs from its buildspec.
use super::yaml::{self, Invalid, Kind, Node};
use std::collections::BTreeMap;
use tenka_sim_rules::policy::quoted_key as quote;

/// The longest buildspec of a container build, in bytes.
pub const LIMIT: usize = 256 << 10;
/// The phases of a buildspec in the order in which they run.
pub const PHASES: [&str; 4] = ["install", "pre_build", "build", "post_build"];

type Result<T> = std::result::Result<T, String>;

#[derive(Clone, Copy, Debug, Default, PartialEq)]
pub enum OnFailure {
    /// The documented transitions: a failed install or pre_build phase ends
    /// the commands, and a failed build phase does not.
    #[default]
    Default,
    Abort,
    Continue,
}

#[derive(Clone, Debug, Default, PartialEq)]
pub struct Phase {
    pub commands: Vec<String>,
    pub finally: Vec<String>,
    pub on_failure: OnFailure,
}

#[derive(Clone, Debug, Default, PartialEq)]
pub struct Artifacts {
    pub files: Vec<String>,
    pub exclude: Vec<String>,
    pub base: String,
    pub name: String,
    pub discard: bool,
}

#[derive(Clone, Debug, Default, PartialEq)]
pub struct Spec {
    pub shell: String,
    pub variables: BTreeMap<String, String>,
    pub parameters: BTreeMap<String, String>,
    pub secrets: BTreeMap<String, String>,
    pub exported: Vec<String>,
    pub phases: [Phase; 4],
    pub artifacts: Option<Artifacts>,
    /// Lines for the log about settings that have no effect here.
    pub notices: Vec<String>,
}

/// The name of an environment variable that a build can have.
pub fn variable_name(name: &str) -> bool {
    (1..=128).contains(&name.len())
        && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
        && !name.as_bytes()[0].is_ascii_digit()
}

/// The fields of a plain mapping. An empty value is an empty mapping.
fn fields<'a>(node: &'a Node, what: &str) -> Result<Vec<(&'a str, &'a Node)>> {
    if node.null() {
        return Ok(Vec::new());
    }
    let Kind::Mapping(pairs) = &node.kind else {
        return Err(format!("{what} must be a plain YAML mapping"));
    };
    if node.anchor {
        return Err(format!("{what} must be a plain YAML mapping"));
    }
    let mut fields: Vec<(&str, &Node)> = Vec::with_capacity(pairs.len());
    for (key, value) in pairs {
        if key.anchor || !matches!(key.kind, Kind::Scalar { .. }) {
            return Err(format!("{what} must have plain scalar keys"));
        }
        if fields.iter().any(|(seen, _)| *seen == key.text()) {
            return Err(format!("{what} repeats the key {}", quote(key.text())));
        }
        fields.push((key.text(), value));
    }
    Ok(fields)
}

fn text(node: &Node, what: &str) -> Result<String> {
    match &node.kind {
        Kind::Scalar {
            text, null: false, ..
        } if !text.contains('\0') => Ok(text.clone()),
        _ => Err(format!("{what} must be text")),
    }
}

/// A sequence of scalars, or one scalar.
fn lines(node: &Node, what: &str) -> Result<Vec<String>> {
    match &node.kind {
        Kind::Scalar { null: true, .. } => Ok(Vec::new()),
        Kind::Scalar { .. } => Ok(vec![text(node, what)?]),
        Kind::Sequence(items) => items.iter().map(|item| text(item, what)).collect(),
        _ => Err(format!("{what} must be a list of text")),
    }
}

fn flag(node: &Node, what: &str) -> Result<bool> {
    match node.text().to_lowercase().as_str() {
        "yes" | "true" => Ok(true),
        "no" | "false" => Ok(false),
        _ => Err(format!("{what} must be yes or no")),
    }
}

fn unsupported<T>(what: &str) -> Result<T> {
    Err(format!("{what} is not supported by a container build"))
}

pub fn parse(source: &str) -> Result<Spec> {
    if source.trim().is_empty() {
        return Err("the build needs a buildspec".into());
    }
    if source.len() > LIMIT {
        return Err(format!(
            "the buildspec is longer than the simulator limit of {LIMIT} bytes"
        ));
    }
    let root = yaml::document(source).map_err(|e| match e {
        Invalid::Document => "the buildspec is not a YAML buildspec",
        Invalid::Second => "the buildspec must be one YAML document",
    })?;
    let mut spec = Spec {
        shell: "/bin/sh".into(),
        ..Spec::default()
    };
    let (mut version, mut phases) = (false, false);
    for (key, value) in fields(&root, "the buildspec")? {
        match key {
            "version" => {
                if value.text() != "0.2" {
                    return Err("the buildspec version must be 0.2".into());
                }
                version = true;
            }
            "env" => spec.read_env(value)?,
            "phases" => {
                spec.read_phases(value)?;
                phases = true;
            }
            "artifacts" => spec.artifacts = Some(artifacts(value)?),
            "cache" => check_cache(value)?,
            _ => return unsupported(&format!("the buildspec key {}", quote(key))),
        }
    }
    if !version || !phases {
        return Err("the buildspec needs version and phases".into());
    }
    // The variables of the project and the request decide which one is a secret.
    if let Some(name) = spec
        .exported
        .iter()
        .find(|name| !variable_name(name) || name.starts_with("AWS_"))
    {
        return Err(format!(
            "env/exported-variables cannot export {}",
            quote(name)
        ));
    }
    Ok(spec)
}

/// Accept the documented keys. The project decides if there is a cache, and
/// its notice says that no build has one here.
/// https://docs.aws.amazon.com/codebuild/latest/userguide/build-spec-ref.html
fn check_cache(node: &Node) -> Result<()> {
    for (key, value) in fields(node, "cache")? {
        let what = format!("cache/{key}");
        if !matches!(key, "key" | "fallback-keys" | "action" | "paths") {
            return Err(format!("{what} is not a key of the buildspec reference"));
        }
        lines(value, &what)?;
    }
    Ok(())
}

fn values(node: &Node, what: &str) -> Result<BTreeMap<String, String>> {
    let mut values = BTreeMap::new();
    for (name, value) in fields(node, what)? {
        values.insert(name.to_owned(), text(value, &format!("{what}/{name}"))?);
        if !variable_name(name) {
            return Err(format!(
                "{what} holds the invalid variable name {}",
                quote(name)
            ));
        }
    }
    Ok(values)
}

fn artifacts(node: &Node) -> Result<Artifacts> {
    let mut artifacts = Artifacts::default();
    for (key, value) in fields(node, "artifacts")? {
        let what = format!("artifacts/{key}");
        match key {
            "files" => artifacts.files = lines(value, &what)?,
            "exclude-paths" => artifacts.exclude = lines(value, &what)?,
            "base-directory" => artifacts.base = text(value, &what)?,
            "name" => artifacts.name = text(value, &what)?,
            "discard-paths" => artifacts.discard = flag(value, &what)?,
            _ => return unsupported(&what),
        }
    }
    if artifacts.files.is_empty() {
        return Err("artifacts/files names no file".into());
    }
    Ok(artifacts)
}

impl Spec {
    fn read_env(&mut self, node: &Node) -> Result<()> {
        for (key, value) in fields(node, "env")? {
            let what = format!("env/{key}");
            match key {
                "shell" => match value.text() {
                    shell @ ("bash" | "/bin/bash" | "/bin/sh") => self.shell = shell.into(),
                    "sh" => {}
                    _ => return Err("env/shell must be bash or /bin/sh".into()),
                },
                "variables" => self.variables = values(value, &what)?,
                "parameter-store" => self.parameters = values(value, &what)?,
                "secrets-manager" => self.secrets = values(value, &what)?,
                "exported-variables" => self.exported = lines(value, &what)?,
                "git-credential-helper" => {
                    if flag(value, &what)? {
                        self.notices.push("env/git-credential-helper has no effect, because the simulator holds no source credentials".into());
                    }
                }
                _ => return unsupported(&what),
            }
        }
        Ok(())
    }

    fn read_phases(&mut self, node: &Node) -> Result<()> {
        for (name, value) in fields(node, "phases")? {
            let Some(index) = PHASES.iter().position(|known| *known == name) else {
                return Err(format!(
                    "the buildspec phase {} is not a build phase",
                    quote(name)
                ));
            };
            for (key, value) in fields(value, &format!("phases/{name}"))? {
                let what = format!("phases/{name}/{key}");
                let phase = &mut self.phases[index];
                match (key, value.text()) {
                    ("commands", _) => phase.commands = lines(value, &what)?,
                    ("finally", _) => phase.finally = lines(value, &what)?,
                    ("on-failure", "ABORT") => phase.on_failure = OnFailure::Abort,
                    ("on-failure", "CONTINUE") => phase.on_failure = OnFailure::Continue,
                    ("runtime-versions", _) if index == 0 => self.notices.push("phases/install/runtime-versions selects nothing, the runtimes are those of the local image".into()),
                    _ => return unsupported(&what),
                }
            }
        }
        Ok(())
    }
}
