//! A build for the isolated worker: a shell script with the variables and the
//! commands of the build, next to its source.
use super::{
    build::{Build, object},
    buildspec::mapping,
    container::yaml::{self, Kind, Node},
    invalid,
    source::Entry,
    tar::Writer,
};
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_aws_catalog::{attach::text, dispatch::Fields, raw::Raw, value::Failure};
use tenka_sim_rules::aws::codebuild::{MAX_COMMANDS, control, history_value, worker_variable};

/// The most bytes that a worker gets.
const LONGEST: usize = 80 << 20;
const VARIABLES: usize = 128;
const VARIABLE_BYTES: usize = 64 << 10;

/// A build that the worker can run.
pub struct Work {
    install: Vec<String>,
    commands: Vec<String>,
    environment: BTreeMap<String, String>,
    source: Vec<Entry>,
}

/// The values of a mapping that has exactly these keys.
fn exactly<'a, const N: usize>(node: Option<&'a Node>, names: [&str; N]) -> Option<[&'a Node; N]> {
    let fields = mapping(node?, "").ok()?;
    if fields.len() != N {
        return None;
    }
    let found = names.map(|name| fields.iter().find(|(key, _)| *key == name));
    let mut values = Vec::with_capacity(N);
    for field in found {
        values.push(field?.1);
    }
    values.try_into().ok()
}

fn lines(node: &Node) -> Option<Vec<String>> {
    let (Kind::Sequence(items), false) = (&node.kind, node.anchor) else {
        return None;
    };
    if items.len() > MAX_COMMANDS {
        return None;
    }
    let lines = items.iter().map(|item| match &item.kind {
        Kind::Scalar {
            text, string: true, ..
        } if !item.anchor && !text.trim().is_empty() && !text.contains('\0') => Some(text.clone()),
        _ => None,
    });
    lines
        .collect::<Option<Vec<_>>>()
        .filter(|lines| !lines.is_empty())
}

/// The commands of the one shape of a buildspec that the worker runs, whatever
/// the order of its keys: those of the install phase and of the build phase.
fn commands(spec: &str) -> Option<(Vec<String>, Vec<String>)> {
    let root = yaml::document(spec).ok()?;
    let [version, phases] = exactly(Some(&root), ["version", "phases"])?;
    let [install, build] = exactly(Some(phases), ["install", "build"])?;
    let (runtime, install) = match exactly(Some(install), ["runtime-versions"]) {
        Some([runtime]) => (runtime, Vec::new()),
        None => {
            let [runtime, commands] = exactly(Some(install), ["runtime-versions", "commands"])?;
            (runtime, lines(commands)?)
        }
    };
    let [node] = exactly(Some(runtime), ["nodejs"])?;
    let [commands] = exactly(Some(build), ["commands"])?;
    let is = |node: &Node, value: &str| {
        !node.anchor && matches!(node.kind, Kind::Scalar { .. }) && node.text() == value
    };
    (is(version, "0.2") && is(node, "24"))
        .then(|| lines(commands))?
        .map(|commands| (install, commands))
}

/// The variables of the project and then of the request, which replace them.
fn variables(
    environment: &Fields,
    input: &Fields,
    region: &str,
) -> Result<BTreeMap<String, String>, Failure> {
    let refused = || invalid("Invalid, reserved or unsupported worker environment variable.");
    let (mut out, mut total) = (BTreeMap::new(), 0);
    for list in [
        environment.get("environmentVariables"),
        input.get("environmentVariablesOverride"),
    ] {
        let list = match list {
            None | Some(Raw::Null) => continue,
            Some(Raw::Array(list)) if list.len() <= VARIABLES => list,
            Some(_) => return Err(invalid("Invalid worker environment variables.")),
        };
        let mut seen = BTreeSet::new();
        for variable in list {
            let Raw::Object(variable) = variable else {
                return Err(refused());
            };
            let name = text(variable, "name");
            let Some(Raw::String(value)) = variable.get("value") else {
                return Err(refused());
            };
            total += name.len() + value.len();
            let plain = match variable.get("type") {
                None | Some(Raw::Null) => true,
                Some(kind) => *kind == Raw::String("PLAINTEXT".into()),
            };
            if !plain
                || total > VARIABLE_BYTES
                || control(value, false)
                || !worker_variable(name, value, region)
                || !seen.insert(name)
            {
                return Err(refused());
            }
            out.insert(name.into(), value.clone());
        }
    }
    Ok(out)
}

/// Keep the variables of the request that the operator selected in what the
/// build reports. The project and every other variable stay as they are.
fn record(
    snapshot: &mut Fields,
    input: &Fields,
    history: &BTreeSet<String>,
) -> Result<(), Failure> {
    let (Some(Raw::Object(environment)), Some(Raw::Array(overrides))) = (
        snapshot.get_mut("environment"),
        input.get("environmentVariablesOverride"),
    ) else {
        return Ok(());
    };
    let mut kept = match environment.get("environmentVariables") {
        Some(Raw::Array(variables)) => variables.clone(),
        _ => Vec::new(),
    };
    for variable in overrides {
        let Raw::Object(variable) = variable else {
            continue;
        };
        let (name, value) = (text(variable, "name"), text(variable, "value"));
        if !history.contains(name) {
            continue;
        }
        if !history_value(value) {
            return Err(invalid(
                "Selected history fields must be 1 to 128 characters using only letters, digits, dot, dash or underscore.",
            ));
        }
        let field = [("name", name), ("value", value), ("type", "PLAINTEXT")];
        let field = field.map(|(member, text)| (member.into(), Raw::String(text.into())));
        let field = Raw::Object(Fields::from(field));
        let same = |known: &Raw| matches!(known, Raw::Object(known) if text(known, "name") == name);
        match kept.iter().position(same) {
            Some(at) => kept[at] = field,
            None => kept.push(field),
        }
    }
    if !kept.is_empty() {
        environment.insert("environmentVariables".into(), Raw::Array(kept));
    }
    Ok(())
}

impl Work {
    /// Check that the worker can run the build, and add to its snapshot what
    /// the history keeps of its request.
    pub fn of(
        spec: &str,
        source: Vec<Entry>,
        snapshot: &mut Fields,
        input: &Fields,
        region: &str,
        history: &BTreeSet<String>,
    ) -> Result<Self, Failure> {
        let empty = Fields::new();
        let environment = object(snapshot, "environment").unwrap_or(&empty);
        if environment.get("privilegedMode") == Some(&Raw::Bool(true))
            || text(environment, "type") != "LINUX_CONTAINER"
            || text(environment, "image") != "aws/codebuild/standard:7.0"
        {
            return Err(invalid(
                "The isolated worker requires the unprivileged standard:7.0 Linux profile.",
            ));
        }
        let (install, commands) = commands(spec).ok_or_else(|| {
            invalid("The worker supports only version 0.2, install.runtime-versions.nodejs 24, optional install.commands and build.commands.")
        })?;
        let environment = variables(environment, input, region)?;
        record(snapshot, input, history)?;
        Ok(Self {
            install,
            commands,
            environment,
            source,
        })
    }

    pub fn installs(&self) -> bool {
        !self.install.is_empty()
    }

    fn script(&self, region: &str, arn: &str, build: &Build) -> String {
        let mut environment = self.environment.clone();
        for (name, value) in [
            ("AWS_REGION", region),
            ("AWS_DEFAULT_REGION", region),
            ("AWS_EC2_METADATA_DISABLED", "true"),
            ("CODEBUILD_BUILD_ID", &build.id),
            ("CODEBUILD_BUILD_ARN", arn),
            ("CODEBUILD_BUILD_NUMBER", &build.number.to_string()),
            ("CODEBUILD_SRC_DIR", "/job/src"),
        ] {
            environment.insert(name.into(), value.into());
        }
        let mut script = String::from("set -e\n");
        for (name, value) in environment {
            let value = value.replace('\'', "'\"'\"'");
            script.push_str(&format!("export {name}='{value}'\n"));
        }
        if self.installs() {
            script.push_str(&self.install.join("\n"));
            script.push_str("\n: > /job/build.ready\n");
        }
        script.push_str(&self.commands.join("\n"));
        script.push('\n');
        script
    }

    /// What the worker unpacks, or none when that is too much for it.
    pub fn archive(&self, region: &str, arn: &str, build: &Build) -> Option<Vec<u8>> {
        let mut tar = Writer::default();
        tar.file("build.sh", self.script(region, arn, build).as_bytes());
        for entry in &self.source {
            let name = format!("src/{}", entry.name);
            if entry.directory {
                tar.directory(&name);
            } else {
                tar.file(&name, &entry.data);
            }
            if tar.len() > LONGEST {
                return None;
            }
        }
        Some(tar.finish()).filter(|tar| tar.len() <= LONGEST)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_one_shape_of_a_buildspec_reaches_the_worker() {
        let spec = |install: &str, build: &str| {
            format!("phases:\n  build: {build}\n  install: {install}\nversion: 0.2\n")
        };
        let node = "{runtime-versions: {nodejs: 24}}";
        let found = commands(&spec(node, "{commands: [npm test, 'true']}")).unwrap();
        assert_eq!(found, (vec![], vec!["npm test".into(), "true".into()]));
        let both = "{commands: [npm ci], runtime-versions: {nodejs: 24}}";
        let found = commands(&spec(both, "{commands: [a]}")).unwrap();
        assert_eq!(found.0, ["npm ci"]);
        for (install, build) in [
            (node, "{commands: []}"),
            (node, "{commands: [true]}"),
            (node, "{commands: [0x1F]}"),
            (node, "{commands: [2027-01-01]}"),
            (node, "{commands: [a], finally: [b]}"),
            ("{runtime-versions: {nodejs: 22}}", "{commands: [a]}"),
            (
                "{runtime-versions: {nodejs: 24, python: 3}}",
                "{commands: [a]}",
            ),
            (
                "{runtime-versions: {nodejs: 24}, commands: []}",
                "{commands: [a]}",
            ),
        ] {
            assert!(
                commands(&spec(install, build)).is_none(),
                "{install} {build}"
            );
        }
    }
}
