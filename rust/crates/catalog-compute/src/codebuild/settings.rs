//! What one build takes from its project and its request. A project that the
//! simulator cannot run is refused by naming the member that is the reason.
use super::{
    build::object, buildspec, container::course::MAX_QUEUED_MINUTES, invalid, plan::Plan,
    ports::Container,
};
use tenka_sim_aws_catalog::{attach::text, dispatch::Fields, raw::Raw, value::Failure};
use tenka_sim_rules::aws::codebuild::{MAX_MINUTES, source};

/// The environment members that a build may have.
pub const ENVIRONMENT: [&str; 6] = [
    "type",
    "image",
    "computeType",
    "environmentVariables",
    "privilegedMode",
    "imagePullCredentialsType",
];
/// The project members that no build can honour.
const UNSERVED: [&str; 6] = [
    "secondarySources",
    "secondarySourceVersions",
    "secondaryArtifacts",
    "sourceVersion",
    "vpcConfig",
    "fileSystemLocations",
];

/// How a build does its work.
pub enum Work {
    Interpreted(Box<Plan>),
    /// The same, once the source has been read from S3.
    Download,
    Contained(Box<dyn Container>),
}

pub struct Settings {
    pub work: Work,
    pub limits: Limits,
    /// The members that the build reports as they are now.
    pub snapshot: Fields,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Limits {
    /// Minutes.
    pub timeout: i64,
    pub queued: i64,
    /// The builds of the project that may run at once.
    pub concurrent: Option<i64>,
}

pub fn refuse(member: &str, reason: &str) -> Failure {
    invalid(format!(
        "The simulator cannot run a build of this project: {member} {reason}."
    ))
}

pub fn number(value: Option<&Raw>) -> Option<f64> {
    match value {
        Some(Raw::Number(n)) => n.parse::<f64>().ok().filter(|n| n.is_finite()),
        _ => None,
    }
}

/// A whole number of minutes in the range that the model has for it. Every
/// write keeps the range, so only a damaged row is outside it.
fn minutes(value: Option<f64>, longest: i64) -> Option<i64> {
    value
        .filter(|n| n.fract() == 0. && *n >= 5. && *n <= longest as f64)
        .map(|n| n as i64)
}

pub fn limits(project: &Fields, input: &Fields) -> Result<Limits, Failure> {
    // The documented defaults are 60 minutes, and 480 in the queue.
    let set = |fields: &Fields, member: &str| fields.get(member).map(|value| number(Some(value)));
    let timeout = set(input, "timeoutInMinutesOverride")
        .or_else(|| set(project, "timeoutInMinutes"))
        .unwrap_or(Some(60.));
    let timeout = minutes(timeout, MAX_MINUTES).ok_or_else(|| {
        refuse(
            "timeoutInMinutes",
            "is stored outside 5 to 2160 minutes; update the project with a valid timeout",
        )
    })?;
    let queued = match set(project, "queuedTimeoutInMinutes") {
        None => MAX_QUEUED_MINUTES,
        Some(stored) => minutes(stored, MAX_QUEUED_MINUTES).ok_or_else(|| {
            refuse(
                "queuedTimeoutInMinutes",
                "is stored outside 5 to 480 minutes; update the project with a valid timeout",
            )
        })?,
    };
    let concurrent = match set(project, "concurrentBuildLimit") {
        None => None,
        Some(Some(limit)) if limit >= 1. => Some(limit as i64),
        // A row stored before the limit was validated on write.
        Some(_) => {
            return Err(refuse(
                "concurrentBuildLimit",
                "is stored as a value below 1; update the project with a limit of at least 1, or -1 to remove it",
            ));
        }
    };
    Ok(Limits {
        timeout,
        queued,
        concurrent,
    })
}

/// Add the project members that a build reports unchanged.
pub fn keep(snapshot: &mut Fields, project: &Fields) {
    for member in [
        "serviceRole",
        "queuedTimeoutInMinutes",
        "encryptionKey",
        "cache",
    ] {
        if let Some(value) = project.get(member) {
            snapshot.insert(member.into(), value.clone());
        }
    }
}

pub fn filled(value: Option<&Raw>) -> bool {
    match value {
        None | Some(Raw::Null) => false,
        Some(Raw::String(text)) => !text.is_empty(),
        Some(Raw::Array(items)) => !items.is_empty(),
        Some(Raw::Object(fields)) => !fields.is_empty(),
        Some(_) => true,
    }
}

fn retries(project: &Fields) -> bool {
    number(project.get("autoRetryLimit")).unwrap_or(0.) != 0.
}

/// A filled project member that no build honours.
pub fn unserved(project: &Fields) -> Option<&'static str> {
    UNSERVED
        .into_iter()
        .find(|member| filled(project.get(*member)))
        .or_else(|| retries(project).then_some("autoRetryLimit"))
}

/// What the configuration of the process lets an interpreted build have.
#[derive(Clone, Copy, Debug, Default)]
pub struct Abilities {
    /// A source in S3.
    pub sources: bool,
    /// The default log of a build in the worker.
    pub worker_logs: bool,
}

/// The settings of a build that the simulator interprets itself.
pub fn interpreted(project: &Fields, input: &Fields, can: Abilities) -> Result<Settings, Failure> {
    let empty = Fields::new();
    let member = |name: &str| object(project, name);
    let source = member("source").unwrap_or(&empty);
    let s3 = text(source, "type") == "S3" && can.sources;
    if s3 {
        if !source::location(text(source, "location")) {
            return Err(refuse(
                "source.location",
                "must name a supported bucket/object key",
            ));
        }
        for (name, value) in source {
            let known = matches!(name.as_str(), "type" | "location" | "buildspec");
            if !known && !(name == "insecureSsl" && *value == Raw::Bool(false)) {
                return Err(refuse(&format!("source.{name}"), "is unsupported for S3"));
            }
        }
    } else if text(source, "type") != "NO_SOURCE" {
        return Err(refuse(
            "source.type",
            "must be NO_SOURCE, because no source is downloaded",
        ));
    }
    if object(source, "auth").is_some_and(|auth| text(auth, "type") == "SECRETS_MANAGER") {
        return Err(refuse(
            "source.auth",
            "names a Secrets Manager secret, which the simulator cannot resolve",
        ));
    }
    match unserved(project) {
        Some("autoRetryLimit") => {
            return Err(refuse(
                "autoRetryLimit",
                "is set, and builds are not retried",
            ));
        }
        Some(member) => {
            return Err(refuse(
                member,
                "is set, and the simulator has no source, artifact store, VPC or file system for a build",
            ));
        }
        None => {}
    }
    if text(member("artifacts").unwrap_or(&empty), "type") != "NO_ARTIFACTS" {
        return Err(refuse(
            "artifacts.type",
            "must be NO_ARTIFACTS, because no artifact is uploaded",
        ));
    }
    if member("cache").is_some_and(|cache| text(cache, "type") != "NO_CACHE") {
        return Err(refuse(
            "cache.type",
            "must be NO_CACHE, because nothing is cached",
        ));
    }
    let environment = member("environment").unwrap_or(&empty);
    check_environment(environment)?;
    let logs = object(input, "logsConfigOverride").or_else(|| member("logsConfig"));
    let status = |kind: &str| {
        logs.and_then(|logs| object(logs, kind))
            .map(|log| text(log, "status"))
    };
    let worker_log = can.worker_logs && s3 && logs.is_none();
    if status("cloudWatchLogs") != Some("DISABLED") && !worker_log {
        return Err(refuse(
            "logsConfig.cloudWatchLogs.status",
            "must be DISABLED (CloudWatch Logs are enabled by default), because no build log is delivered",
        ));
    }
    if status("s3Logs").is_some_and(|status| status != "DISABLED") {
        return Err(refuse(
            "logsConfig.s3Logs.status",
            "must be DISABLED, because no build log is delivered",
        ));
    }
    let spec = match text(input, "buildspecOverride") {
        "" => text(source, "buildspec"),
        override_ => override_,
    };
    let work = if s3 {
        Work::Download
    } else {
        Work::Interpreted(Box::new(buildspec::plan(spec, None).map_err(|error| {
            refuse(
                "the buildspec",
                &format!("is outside what the simulator runs: {error}"),
            )
        })?))
    };
    let limits = limits(project, input)?;
    let mut built = source.clone();
    built.insert("buildspec".into(), Raw::String(spec.into()));
    let mut snapshot = Fields::from([
        ("source".into(), Raw::Object(built)),
        ("environment".into(), Raw::Object(environment.clone())),
    ]);
    if let Some(logs) = logs {
        snapshot.insert("logs".into(), Raw::Object(logs.clone()));
    }
    keep(&mut snapshot, project);
    Ok(Settings {
        work,
        limits,
        snapshot,
    })
}

fn check_environment(environment: &Fields) -> Result<(), Failure> {
    if !matches!(
        text(environment, "type"),
        "LINUX_CONTAINER" | "ARM_CONTAINER"
    ) {
        return Err(refuse(
            "environment.type",
            "must be LINUX_CONTAINER or ARM_CONTAINER, the environments whose shell has the commands the simulator runs",
        ));
    }
    if let Some(member) = environment
        .keys()
        .find(|member| !ENVIRONMENT.contains(&member.as_str()))
    {
        return Err(refuse(
            &format!("environment.{member}"),
            "is set, and no image is pulled and no compute is provisioned",
        ));
    }
    let Some(Raw::Array(variables)) = environment.get("environmentVariables") else {
        return Ok(());
    };
    for variable in variables {
        let kind = match variable {
            Raw::Object(variable) => text(variable, "type"),
            _ => "",
        };
        if !matches!(kind, "" | "PLAINTEXT") {
            return Err(refuse(
                "environment.environmentVariables",
                &format!("holds a {kind} variable, which the simulator cannot resolve"),
            ));
        }
    }
    Ok(())
}
