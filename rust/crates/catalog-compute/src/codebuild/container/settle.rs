//! Checks that a container can run a build of a project. A member that would
//! have no effect is refused, so no build depends on it in silence.
use super::{pattern::image_option, spec::Spec};
use crate::codebuild::{
    build::object,
    ports::Pipeline,
    settings::{self, ENVIRONMENT, Limits, filled, refuse},
};
use tenka_sim_aws_catalog::{attach::text, dispatch::Fields, raw::Raw, value::Failure};
use tenka_sim_rules::{
    aws::codebuild::{source, variable_name},
    policy::quoted_key,
};

/// A variable of the project or the request that the build may have to resolve.
#[derive(Clone, Debug, PartialEq)]
pub struct Variable {
    pub name: String,
    pub value: String,
    pub kind: String,
}

/// What a container does for one build.
#[derive(Clone, Debug, Default)]
pub struct Job {
    /// The name of the CodeBuild image.
    pub image: String,
    pub privileged: bool,
    /// The bucket and the key of the source, if the build has one.
    pub source: Option<(String, String)>,
    pub buildspec: String,
    /// Known before the start only without a source.
    pub spec: Option<Spec>,
    pub variables: Vec<Variable>,
    /// Where the project stores its artifacts.
    pub artifacts: Option<Fields>,
    pub notices: Vec<String>,
    pub pipeline: Option<Pipeline>,
}

/// What the operator lets a build have.
#[derive(Clone, Copy)]
pub struct Offer<'a> {
    /// The names of the images. One can end with an asterisk.
    pub images: &'a [String],
    pub privileged: bool,
}

/// Who started a build of a pipeline.
pub fn initiator(pipeline: &Pipeline) -> String {
    format!("codepipeline/{}", pipeline.name)
}

fn variables(raw: Option<&Raw>) -> Option<Vec<Variable>> {
    let Some(Raw::Array(items)) = raw else {
        return Some(Vec::new());
    };
    let variable = |item: &Raw| {
        let Raw::Object(fields) = item else {
            return None;
        };
        let value = text(fields, "value");
        (variable_name(text(fields, "name")) && !value.contains('\0')).then(|| Variable {
            name: text(fields, "name").into(),
            value: value.into(),
            kind: text(fields, "type").into(),
        })
    };
    items.iter().map(variable).collect()
}

fn environment(job: &mut Job, project: &Fields, offer: Offer<'_>) -> Result<Fields, Failure> {
    let environment = object(project, "environment").cloned().unwrap_or_default();
    if !matches!(
        text(&environment, "type"),
        "LINUX_CONTAINER" | "ARM_CONTAINER"
    ) {
        return Err(refuse(
            "environment.type",
            "must be LINUX_CONTAINER or ARM_CONTAINER",
        ));
    }
    let unserved = environment
        .iter()
        .find(|(member, value)| !ENVIRONMENT.contains(&member.as_str()) && filled(Some(value)));
    if let Some((member, _)) = unserved {
        return Err(refuse(
            &format!("environment.{member}"),
            "is set, and a container build does not support it",
        ));
    }
    job.image = text(&environment, "image").into();
    let privileged = environment.get("privilegedMode") == Some(&Raw::Bool(true));
    job.privileged = privileged && offer.privileged;
    // A build must work without its cache, as the first one of a project does.
    if object(project, "cache").is_some_and(|cache| text(cache, "type") != "NO_CACHE") {
        job.notices.push("cache has no effect: the simulator restores and saves nothing, so every build starts without a cache".into());
    }
    if privileged && !job.privileged {
        job.notices.push(
            "privilegedMode has no effect: the simulator was started without --build-privileged"
                .into(),
        );
    }
    if image_option(offer.images.iter().map(String::as_str), &job.image).is_none() {
        let image = &job.image;
        return Err(refuse(
            "environment.image",
            &format!(
                "{} has no local image; start the simulator with --build-image {image}=<local image>",
                quoted_key(image)
            ),
        ));
    }
    Ok(environment)
}

fn logs<'a>(project: &'a Fields, input: &'a Fields) -> Result<Option<&'a Fields>, Failure> {
    let logs = object(input, "logsConfigOverride").or_else(|| object(project, "logsConfig"));
    let s3 = logs.and_then(|logs| object(logs, "s3Logs"));
    if s3.is_some_and(|s3| text(s3, "status") != "DISABLED") {
        return Err(refuse("logsConfig.s3Logs.status", "must be DISABLED"));
    }
    Ok(logs)
}

/// The work of a build, its limits and the members that it reports as they
/// are now.
pub fn settle(
    project: &Fields,
    input: &Fields,
    pipeline: Option<&Pipeline>,
    offer: Offer<'_>,
) -> Result<(Job, Limits, Fields), Failure> {
    if let Some(member) = settings::unserved(project) {
        return Err(refuse(
            member,
            "is set, and a container build does not support it",
        ));
    }
    let mut job = Job {
        pipeline: pipeline.cloned(),
        ..Job::default()
    };
    let environment = environment(&mut job, project, offer)?;
    for raw in [
        environment.get("environmentVariables"),
        input.get("environmentVariablesOverride"),
    ] {
        let more = variables(raw)
            .ok_or_else(|| refuse("environmentVariables", "holds an invalid name or value"))?;
        job.variables.extend(more);
    }
    let mut source = object(project, "source").cloned().unwrap_or_default();
    let mut artifacts = object(project, "artifacts").cloned().unwrap_or_default();
    if pipeline.is_some() {
        let kind = || ("type".to_owned(), Raw::String("CODEPIPELINE".into()));
        let spec = Raw::String(text(&source, "buildspec").into());
        source = Fields::from([kind(), ("buildspec".into(), spec)]);
        artifacts = Fields::from([kind()]);
    }
    let unserved = source.iter().find(|(member, value)| {
        !matches!(member.as_str(), "type" | "location" | "buildspec")
            && filled(Some(value))
            && **value != Raw::Bool(false)
    });
    if let Some((member, _)) = unserved {
        return Err(refuse(
            &format!("source.{member}"),
            "is not supported by a container build",
        ));
    }
    job.buildspec = match text(input, "buildspecOverride") {
        "" => text(&source, "buildspec").into(),
        changed => changed.into(),
    };
    match (text(&source, "type"), pipeline) {
        ("NO_SOURCE", _) => {
            job.spec = Some(super::spec::parse(&job.buildspec).map_err(|error| {
                refuse(
                    "the buildspec",
                    &format!("is outside what the simulator runs: {error}"),
                )
            })?);
        }
        ("S3", _) => {
            let location = text(&source, "location");
            job.source = location
                .split_once('/')
                .filter(|_| source::location(location))
                .map(|(bucket, key)| (bucket.into(), key.into()));
            if job.source.is_none() {
                return Err(refuse(
                    "source.location",
                    "must name a supported bucket/object key",
                ));
            }
        }
        ("CODEPIPELINE", Some(pipeline)) => {
            job.source = Some((pipeline.bucket.clone(), pipeline.key.clone()));
        }
        ("CODEPIPELINE", None) => {
            return Err(refuse(
                "source.type",
                "is CODEPIPELINE, so only an action of a pipeline can start the build",
            ));
        }
        _ => {
            return Err(refuse(
                "source.type",
                "must be NO_SOURCE or S3, or CODEPIPELINE for an action of a pipeline",
            ));
        }
    }
    match (text(&artifacts, "type"), pipeline) {
        ("NO_ARTIFACTS", _) | ("CODEPIPELINE", Some(_)) => {}
        ("S3", _) => {
            if !source::location(&format!("{}/object", text(&artifacts, "location"))) {
                return Err(refuse("artifacts.location", "must name a bucket"));
            }
            job.artifacts = Some(artifacts);
        }
        ("CODEPIPELINE", None) => {
            return Err(refuse(
                "artifacts.type",
                "is CODEPIPELINE, so only an action of a pipeline can start the build",
            ));
        }
        _ => {
            return Err(refuse(
                "artifacts.type",
                "must be NO_ARTIFACTS or S3, or CODEPIPELINE for an action of a pipeline",
            ));
        }
    }
    let logs = logs(project, input)?;
    let limits = settings::limits(project, input)?;
    source.insert("buildspec".into(), Raw::String(job.buildspec.clone()));
    let mut snapshot = Fields::from([
        ("source".into(), Raw::Object(source)),
        ("environment".into(), Raw::Object(environment)),
    ]);
    if let Some(logs) = logs {
        snapshot.insert("logs".into(), Raw::Object(logs.clone()));
    }
    if let Some(pipeline) = pipeline {
        snapshot.insert("initiator".into(), Raw::String(initiator(pipeline)));
        if !pipeline.revision.is_empty() {
            snapshot.insert(
                "resolvedSourceVersion".into(),
                Raw::String(pipeline.revision.clone()),
            );
        }
    }
    settings::keep(&mut snapshot, project);
    Ok((job, limits, snapshot))
}
