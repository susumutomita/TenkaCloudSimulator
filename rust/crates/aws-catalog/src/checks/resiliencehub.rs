//! Stored policy and application metadata. No assessment or application execution.
use super::{Fields, Validator, Value, text};
use crate::{
    attach::{Attachment, Hook},
    raw::{Fault, Raw},
    value::Failure,
};
use regex::Regex;
use std::sync::LazyLock;

static ARN: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^arn:(aws|aws-cn|aws-iso|aws-iso-[a-z]{1}|aws-us-gov):[A-Za-z0-9][A-Za-z0-9_/.-]{0,62}:([a-z]{2}-((iso[a-z]{0,1}-)|(gov-)){0,1}[a-z]+-[0-9]):[0-9]{12}:[A-Za-z0-9/][A-Za-z0-9:_/+.-]{0,1023}$")
        .expect("Resilience Hub Arn shape")
});

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "resiliencehub.Resources.app.projectResponse",
        Hook::Document(|doc| {
            doc.entry("assessmentSchedule".to_string())
                .or_insert_with(|| Raw::String("Disabled".into()));
        }),
    ),
    (
        "resiliencehub.DescribeApp.check",
        Hook::Check(|fields| arns(fields)),
    ),
    (
        "resiliencehub.ListApps.check",
        Hook::Check(|fields| arns(fields)),
    ),
    (
        "resiliencehub.DeleteResiliencyPolicy.check",
        Hook::Check(|fields| arns(fields)),
    ),
    (
        "resiliencehub.TagResource.check",
        Hook::Check(|fields| arns(fields)),
    ),
    (
        "resiliencehub.UntagResource.check",
        Hook::Check(|fields| arns(fields)),
    ),
    (
        "resiliencehub.ListTagsForResource.check",
        Hook::Check(|fields| arns(fields)),
    ),
];

pub(crate) fn arns(input: &Fields) -> Result<(), Failure> {
    for member in ["appArn", "awsApplicationArn", "policyArn", "resourceArn"] {
        if let Some(Raw::String(arn)) = input.get(member)
            && !ARN.is_match(arn)
        {
            return Err(
                Fault::invalid(format!("{member} must be an Amazon Resource Name.")).into(),
            );
        }
    }
    Ok(())
}

fn validate(input: &Fields) -> Result<(), Failure> {
    arns(input)?;
    // Updates may omit the policy. The shape decoder requires it on creation.
    if let Some(Raw::Object(policy)) = input.get("policy")
        && ["Software", "Hardware", "AZ"]
            .iter()
            .any(|key| !policy.contains_key(*key))
    {
        return Err(Failure {
            fault: Fault::invalid(
                "A resiliency policy needs RTO and RPO targets for the Software, Hardware and AZ disruption types.",
            ),
            code: Some("ValidationException".into()),
            fields: Fields::new(),
        });
    }
    Ok(())
}

pub(super) fn validator(spec: &Value) -> Option<Validator> {
    let name = text(spec, "Name");
    if spec["Resource"] != "resiliencyPolicy"
        || text(spec, "Check") != format!("resiliencehub.{name}.check")
    {
        return None;
    }
    match (name, text(spec, "Kind"), text(spec, "Lookup")) {
        ("CreateResiliencyPolicy", "create", "")
        | ("DescribeResiliencyPolicy", "read", "policyArn")
        | ("ListResiliencyPolicies", "list", "")
        | ("UpdateResiliencyPolicy", "update", "policyArn") => Some(validate),
        _ => None,
    }
}

#[test]
fn resiliencehub_stored_policy_and_description() {
    let create = crate::raw::json_object(
        br#"{"policyName":"fixture-gold","tier":"Critical","policy":{
            "Software":{"rpoInSecs":300,"rtoInSecs":600},
            "Hardware":{"rpoInSecs":300,"rtoInSecs":600},
            "AZ":{"rpoInSecs":600,"rtoInSecs":1800}
        }}"#,
    )
    .unwrap();
    assert!(validate(&create).is_ok());
    let update = crate::raw::json_object(
        br#"{
            "policyArn":"arn:aws:resiliencehub:us-east-1:000000000000:resiliency-policy/00000000-0000-4000-8000-000000000001",
            "policyDescription":"Gold tier"
        }"#,
    )
    .unwrap();
    assert!(validate(&update).is_ok());
}
