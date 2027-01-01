//! The buildspec of a build that the simulator interprets itself. Everything
//! outside true, false and sleep, and for a source also test and exit, is
//! refused when the build starts.
use super::{
    container::yaml::{self, Invalid, Kind, Node},
    plan::{PHASES, Plan},
};
use tenka_sim_rules::{
    aws::codebuild::{
        MAX_BUILDSPEC, MAX_COMMANDS,
        command::{Files, effect},
        control,
    },
    policy::quoted_key as quote,
};

#[derive(Debug, PartialEq, Eq)]
pub enum Refusal {
    /// The buildspec asks for a runtime, so only a worker can run it.
    Runtime,
    Other(String),
}
impl std::fmt::Display for Refusal {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(match self {
            Self::Runtime => tenka_sim_rules::aws::codebuild::RUNTIME_MISSING,
            Self::Other(text) => text,
        })
    }
}
impl<T: Into<String>> From<T> for Refusal {
    fn from(text: T) -> Self {
        Self::Other(text.into())
    }
}
type Result<T> = std::result::Result<T, Refusal>;

/// The plan of a buildspec. `files` are those of the source, if it has one.
pub fn plan(text: &str, files: Option<&Files>) -> Result<Plan> {
    if text.trim().is_empty() {
        return Err("a NO_SOURCE build needs an inline buildspec".into());
    }
    if text.len() > MAX_BUILDSPEC {
        return Err(format!(
            "the inline buildspec is longer than the simulator limit of {MAX_BUILDSPEC} bytes"
        )
        .into());
    }
    // The buildspec of a project is stored as given, so it is checked here.
    // YAML reads some controls, such as U+0085, as white space.
    if control(text, true) {
        return Err(
            "the buildspec must not contain control characters other than line breaks and tabs"
                .into(),
        );
    }
    let root = yaml::document(text).map_err(|error| match error {
        Invalid::Document => "the buildspec is not an inline YAML buildspec",
        Invalid::Second => "the buildspec must be one YAML document",
    })?;
    let (mut version, mut plan) = (false, None);
    for (key, value) in mapping(&root, "the buildspec")? {
        match key {
            "version" => {
                if !matches!(&value.kind, Kind::Scalar { text, .. } if text == "0.2") {
                    return Err("the buildspec version must be 0.2".into());
                }
                version = true;
            }
            "phases" => plan = Some(phases(value, files)?),
            _ => {
                return Err(format!(
                    "the buildspec key {} is not run by the simulator",
                    quote(key)
                )
                .into());
            }
        }
    }
    plan.filter(|_| version)
        .ok_or_else(|| "the buildspec needs version and phases".into())
}

/// The fields of a plain mapping without aliases, anchors or repeated keys.
pub(super) fn mapping<'a>(node: &'a Node, what: &str) -> Result<Vec<(&'a str, &'a Node)>> {
    let Kind::Mapping(fields) = &node.kind else {
        return Err(format!("{what} must be a plain YAML mapping").into());
    };
    if node.anchor {
        return Err(format!("{what} must be a plain YAML mapping").into());
    }
    let mut seen = Vec::<(&str, &Node)>::with_capacity(fields.len());
    for (key, value) in fields {
        let (Kind::Scalar { text, .. }, false) = (&key.kind, key.anchor) else {
            return Err(format!("{what} must have plain scalar keys").into());
        };
        if seen.iter().any(|(name, _)| name == text) {
            return Err(format!("{what} repeats the key {}", quote(text)).into());
        }
        seen.push((text, value));
    }
    Ok(seen)
}

fn phases(node: &Node, files: Option<&Files>) -> Result<Plan> {
    let phases = mapping(node, "phases")?;
    // A mapping has no order. Look for the runtime before the commands of any
    // phase, even if build comes before install.
    if files.is_some()
        && let Some((_, install)) = phases.iter().find(|(name, _)| *name == "install")
        && mapping(install, "phases/install")?
            .iter()
            .any(|(key, value)| {
                *key == "runtime-versions" && matches!(value.kind, Kind::Mapping(_))
            })
    {
        return Err(Refusal::Runtime);
    }
    let mut plan = Plan::default();
    for (name, phase) in phases {
        let Some(index) = PHASES.iter().position(|known| *known == name) else {
            return Err(format!("the buildspec phase {} is not a build phase", quote(name)).into());
        };
        let at = format!("phases/{name}");
        let [("commands", commands)] = mapping(phase, &at)?[..] else {
            return Err(format!("{at} may hold only commands in the simulator").into());
        };
        let (Kind::Sequence(commands), false) = (&commands.kind, commands.anchor) else {
            return Err(format!("{at}/commands must be a YAML sequence").into());
        };
        if commands.len() > MAX_COMMANDS {
            return Err(format!(
                "{at}/commands holds more than the simulator limit of {MAX_COMMANDS} commands"
            )
            .into());
        }
        for command in commands {
            let (Kind::Scalar { text, .. }, false) = (&command.kind, command.anchor) else {
                return Err(format!("{at}/commands must hold plain scalars").into());
            };
            let effect = effect(text, files)?;
            // Skipped commands are checked too, but take no time.
            if !plan[index].failed.is_empty() {
                continue;
            }
            plan[index].seconds += effect.seconds;
            if effect.failed {
                plan[index].failed = text.trim_matches(' ').into();
            }
        }
    }
    Ok(plan)
}
