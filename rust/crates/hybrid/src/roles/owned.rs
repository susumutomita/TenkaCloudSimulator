//! The resources that IAM checks for the operations of Tenka's own services. An
//! operation that roles cannot use has none.
use super::policy::{Members, members};
use crate::provision::json::{self, Json};
use std::collections::BTreeSet;

/// The services of Tenka that roles can use.
pub const SERVICES: [&str; 2] = ["codebuild", "codepipeline"];

/// What X-Amz-Target has before the name of an operation.
pub fn target(service: &str) -> &'static str {
    match service {
        "codebuild" => "CodeBuild_20161006.",
        _ => "CodePipeline_20150709.",
    }
}

fn letters(text: &str, more: &[u8]) -> bool {
    text.bytes()
        .all(|byte| byte.is_ascii_alphanumeric() || more.contains(&byte))
}

/// The members of a JSON request. The owner may match a member without regard to
/// case, or take the first of two equal ones. Such a request could name one resource
/// here and another one there, so it has no meaning.
fn input(body: &[u8]) -> Option<Json> {
    let input = json::parse(body)?.json;
    let Json::Object(all) = &input else {
        return None;
    };
    let mut seen = BTreeSet::new();
    let clear = all.iter().all(|(name, value)| {
        name.starts_with(|first: char| first.is_ascii_lowercase())
            && letters(name, b"")
            && seen.insert(name.to_lowercase())
            && finite(value)
    });
    clear.then_some(input)
}

/// Whether each number has a value, as Go wants it.
fn finite(json: &Json) -> bool {
    match json {
        Json::Number(text) => text.parse().is_ok_and(f64::is_finite),
        Json::Array(items) => items.iter().all(finite),
        Json::Object(members) => members.iter().all(|(_, value)| finite(value)),
        _ => true,
    }
}

/// The resources of a request in order, or none if roles cannot use the operation
/// with this input.
pub fn resources(
    service: &str,
    region: &str,
    account: &str,
    operation: &str,
    body: &[u8],
) -> Vec<String> {
    let input = input(body);
    let Some(input) = members(input.as_ref()) else {
        return Vec::new();
    };
    let found = match service {
        "codebuild" => builds(region, account, operation, &input),
        _ => pipelines(region, account, operation, &input),
    };
    let found: BTreeSet<_> = found.unwrap_or_default().into_iter().collect();
    found.into_iter().collect()
}

/// An empty text names nothing.
fn text<'a>(value: Option<&&'a Json>) -> &'a str {
    match value {
        Some(Json::String(text)) => text,
        _ => "",
    }
}

/// The Service Authorization Reference says that builds belong to the resource of
/// their project.
fn builds(
    region: &str,
    account: &str,
    operation: &str,
    input: &Members<'_>,
) -> Option<Vec<String>> {
    let arn = |kind: &str| format!("arn:aws:codebuild:{region}:{account}:{kind}/");
    let (build, project) = (arn("build"), arn("project"));
    let one = |name: &str| vec![text(input.get(name))];
    let many = |name: &str| match input.get(name) {
        Some(Json::Array(items)) => items.iter().map(|item| text(Some(&item))).collect(),
        _ => Vec::new(),
    };
    let of_build = |id: &str| {
        let id = id.strip_prefix(&build).unwrap_or(id);
        id.split(':').next().unwrap_or_default().to_owned()
    };
    let names: Vec<String> = match operation {
        "ListProjects" | "ListBuilds" => return Some(vec!["*".into()]),
        "StartBuild" | "ListBuildsForProject" => owned(one("projectName")),
        "BatchGetProjects" => owned(many("names")),
        "StopBuild" | "RetryBuild" => one("id").into_iter().map(of_build).collect(),
        "BatchGetBuilds" => many("ids").into_iter().map(of_build).collect(),
        _ => return None,
    };
    let resource = |name: &String| {
        let name = name.strip_prefix(&project).unwrap_or(name);
        let valid = (2..=150).contains(&name.len())
            && !name.starts_with(['_', '-'])
            && letters(name, b"_-");
        valid.then(|| format!("{project}{name}"))
    };
    names.iter().map(resource).collect()
}

fn owned(names: Vec<&str>) -> Vec<String> {
    names.into_iter().map(str::to_owned).collect()
}

/// The same reference says that an approval belongs to its action, and every other
/// operation to its pipeline.
fn pipelines(
    region: &str,
    account: &str,
    operation: &str,
    input: &Members<'_>,
) -> Option<Vec<String>> {
    let prefix = format!("arn:aws:codepipeline:{region}:{account}:");
    let member = |name: &str| text(input.get(name));
    let names = match operation {
        "ListPipelines" => return Some(vec!["*".into()]),
        "GetPipeline" | "GetPipelineState" | "DeletePipeline" | "StartPipelineExecution" => {
            vec![member("name")]
        }
        "GetPipelineExecution"
        | "ListPipelineExecutions"
        | "ListActionExecutions"
        | "StopPipelineExecution" => vec![member("pipelineName")],
        "PutApprovalResult" => ["pipelineName", "stageName", "actionName"]
            .map(member)
            .into(),
        "ListTagsForResource" | "UntagResource" => {
            vec![member("resourceArn").strip_prefix(&prefix)?]
        }
        // CreatePipeline, UpdatePipeline and TagResource also depend on the roles,
        // connections and tags that they state.
        _ => return None,
    };
    let valid = names
        .iter()
        .all(|name| (1..=100).contains(&name.len()) && letters(name, b".@_-"));
    valid.then(|| vec![format!("{prefix}{}", names.join("/"))])
}

#[test]
fn an_operation_names_the_resources_that_iam_checks() {
    let asked = |service, operation, body: &str| {
        resources(service, "us-east-1", "1", operation, body.as_bytes())
    };
    let build = |operation, body| asked("codebuild", operation, body);
    let project = |name| format!("arn:aws:codebuild:us-east-1:1:project/{name}");
    assert_eq!(build("ListBuilds", "{}"), ["*"]);
    assert_eq!(
        build(
            "BatchGetBuilds",
            r#"{"ids":["b2:1","arn:aws:codebuild:us-east-1:1:build/a1:2","b2:3"]}"#
        ),
        [project("a1"), project("b2")]
    );
    let arn = format!(r#"{{"projectName":"{}"}}"#, project("tide"));
    assert_eq!(build("StartBuild", &arn), [project("tide")]);
    for (operation, body) in [
        ("BatchGetBuilds", r#"{"ids":["a1:1"],"IDs":["b2:1"]}"#),
        ("BatchGetBuilds", r#"{"ids":["a1:1"],"ids":["b2:1"]}"#),
        ("BatchGetBuilds", r#"{"ids":["a1:1",7]}"#),
        ("BatchGetBuilds", r#"{"ids":"a1:1"}"#),
        ("BatchGetProjects", "{}"),
        ("StartBuild", r#"{"projectName":"a/b"}"#),
        (
            "StartBuild",
            r#"{"projectName":"tide","timeoutInMinutes":1e999}"#,
        ),
        ("StartBuild", r#"{"projectName":"tide"} {}"#),
        ("CreateProject", r#"{"name":"tide"}"#),
    ] {
        assert!(build(operation, body).is_empty(), "{operation} {body}");
    }
    let arn = "arn:aws:codepipeline:us-east-1:1:";
    let tagged = format!(r#"{{"resourceArn":"{arn}p"}}"#);
    let pipe = |operation, body| asked("codepipeline", operation, body);
    assert_eq!(
        pipe(
            "PutApprovalResult",
            r#"{"pipelineName":"p","stageName":"s","actionName":"a"}"#
        ),
        [format!("{arn}p/s/a")]
    );
    assert!(
        pipe(
            "PutApprovalResult",
            r#"{"pipelineName":"p","stageName":"s/x","actionName":"a"}"#
        )
        .is_empty()
    );
    assert_eq!(pipe("UntagResource", &tagged), [format!("{arn}p")]);
    assert!(pipe("UntagResource", r#"{"resourceArn":"p"}"#).is_empty());
}
