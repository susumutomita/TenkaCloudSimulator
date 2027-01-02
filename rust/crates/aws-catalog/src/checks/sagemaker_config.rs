//! SageMaker configuration rules on shape-checked fields. No runtime work.
use super::{Check, Fault, Fields};
use crate::{
    attach::{Attachment, Hook, Input, refuse},
    raw::Raw,
    references::Result as CatalogResult,
    store::{self, Row, read},
    value::Canonical,
};
use rusqlite::Transaction;
use sha2::{Digest, Sha256};
use std::collections::BTreeSet;

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "sagemaker.UpdateDomain.merged",
        Hook::Merged(|next, _| {
            (CONNECTION.run)(next).map_err(|f| refuse("ValidationException", f.message))
        }),
    ),
    (
        "sagemaker.UpdateDomain.checkReplacement",
        Hook::Replacement(|old, new| {
            replacement(old, new).map_err(|f| refuse("ValidationException", f.message))
        }),
    ),
    (
        "sagemaker.Resources.model.checkCreate",
        Hook::Stored(|_, tx, row| {
            let image = match row.document.get("PrimaryContainer") {
                Some(Raw::Object(container)) => text(container, "Image").unwrap_or_default(),
                _ => "",
            };
            create(tx, row, Some((&row.region, image)))
        }),
    ),
    (
        "sagemaker.Resources.endpointConfig.checkCreate",
        Hook::Stored(|_, tx, row| create(tx, row, None)),
    ),
    (
        "sagemaker.ListTrainingJobs.keep",
        Hook::Keep(|input, doc| listed("ListTrainingJobs", input, doc)),
    ),
    (
        "sagemaker.ListModels.keep",
        Hook::Keep(|input, doc| listed("ListModels", input, doc)),
    ),
    (
        "sagemaker.ListEndpointConfigs.keep",
        Hook::Keep(|input, doc| listed("ListEndpointConfigs", input, doc)),
    ),
    (
        "sagemaker.ListEndpoints.keep",
        Hook::Keep(|input, doc| listed("ListEndpoints", input, doc)),
    ),
];

fn create(tx: &Transaction<'_>, row: &Row, image: Option<(&str, &str)>) -> CatalogResult<()> {
    let exists = match read::find_arn(tx, &row.service, &row.arn) {
        Ok(_) => true,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => false,
        Err(err) => return Err(err.into()),
    };
    check_create(&row.name, exists, image)
        .map_err(|f| refuse("ValidationException", f.message).into())
}

fn listed(operation: &str, input: &Input, document: &Fields) -> bool {
    let at = |key: &str| match input.get(key) {
        Some(Canonical::Timestamp(at)) => Some(*at),
        _ => None,
    };
    let part = match input.get("NameContains") {
        Some(Canonical::String(part)) => part.as_str(),
        _ => "",
    };
    keep(
        operation,
        part,
        document,
        &Window {
            after: at("CreationTimeAfter"),
            before: at("CreationTimeBefore"),
        },
        &Window {
            after: at("LastModifiedTimeAfter"),
            before: at("LastModifiedTimeBefore"),
        },
    )
}

pub(super) const UI: Check = Check {
    sites: &["sagemaker.CreateHumanTaskUi.check"],
    code: Some("ValidationException"),
    run: |input| {
        let Some(Raw::Object(template)) = input.get("UiTemplate") else {
            return Err(Fault::invalid("UiTemplate is required."));
        };
        let Some(Raw::String(content)) = template.get("Content") else {
            return Err(Fault::invalid("UiTemplate.Content is required."));
        };
        use std::fmt::Write;
        let mut digest = String::with_capacity(64);
        for byte in Sha256::digest(content.as_bytes()) {
            write!(&mut digest, "{byte:02x}").expect("writing to a String cannot fail");
        }
        input.insert(
            "UiTemplate".into(),
            Raw::Object(Fields::from([(
                "ContentSha256".into(),
                Raw::String(digest),
            )])),
        );
        Ok(())
    },
};

pub(super) const FLOW: Check = Check {
    sites: &["sagemaker.CreateFlowDefinition.check"],
    code: Some("ValidationException"),
    run: |input| {
        if input.contains_key("HumanLoopActivationConfig")
            && !input.contains_key("HumanLoopRequestSource")
        {
            return Err(Fault::invalid(
                "HumanLoopActivationConfig needs an AWS managed HumanLoopRequestSource.",
            ));
        }
        Ok(())
    },
};

pub(super) const DOMAIN: Check = Check {
    sites: &[
        "sagemaker.CreateDomain.check",
        "sagemaker.UpdateDomain.check",
    ],
    code: Some("ValidationException"),
    run: |input| domain(input),
};

pub(super) const CONNECTION: Check = Check {
    sites: &["sagemaker.UpdateDomain.merged"],
    code: Some("ValidationException"),
    run: |document| connection(document),
};

fn text<'a>(input: &'a Fields, key: &str) -> Option<&'a str> {
    match input.get(key) {
        Some(Raw::String(s)) => Some(s),
        _ => None,
    }
}

fn domain(input: &Fields) -> Result<(), Fault> {
    if text(input, "AuthMode").is_some_and(|v| v != "IAM") {
        return Err(Fault::invalid(
            "AuthMode SSO is not supported: the simulator has no IAM Identity Center.",
        ));
    }
    for key in [
        "DomainSettings",
        "DomainSettingsForUpdate",
        "DefaultSpaceSettings",
        "KmsKeyId",
        "HomeEfsFileSystemKmsKeyId",
    ] {
        if input.contains_key(key) {
            return Err(Fault::invalid(format!(
                "{key}: the simulator runs no Studio application and creates no Amazon EFS or encryption."
            )));
        }
    }
    if text(input, "TagPropagation").is_some_and(|v| v != "DISABLED") {
        return Err(Fault::invalid(
            "TagPropagation ENABLED is not supported: no resource is created in the domain.",
        ));
    }
    if !input.contains_key("DomainId") {
        connection(input)?;
    }
    if let Some(Raw::Object(settings)) = input.get("DefaultUserSettings") {
        for key in settings.keys() {
            if !matches!(key.as_str(), "ExecutionRole" | "SecurityGroups") {
                return Err(Fault::invalid(format!(
                    "DefaultUserSettings.{key} is not supported: only ExecutionRole and SecurityGroups are stored."
                )));
            }
        }
    }
    Ok(())
}

fn connection(document: &Fields) -> Result<(), Fault> {
    if text(document, "AppNetworkAccessType") == Some("VpcOnly")
        && (text(document, "VpcId").is_none()
            || !matches!(document.get("SubnetIds"), Some(Raw::Array(_))))
    {
        return Err(Fault::invalid(
            "AppNetworkAccessType VpcOnly needs VpcId and SubnetIds.",
        ));
    }
    Ok(())
}

/// UpdateDomain.checkReplacement runs on the old and merged documents.
pub(crate) fn replacement(previous: &Fields, next: &Fields) -> Result<(), Fault> {
    if let Some(old) = text(previous, "VpcId")
        && text(next, "VpcId") != Some(old)
    {
        return Err(Fault::invalid(
            "VpcId can only be added to a domain created without VPC settings.",
        ));
    }
    Ok(())
}

fn only(fields: &Fields, prefix: &str, allowed: &[&str]) -> Result<(), Fault> {
    for (name, value) in fields {
        if allowed.contains(&name.as_str())
            || match value {
                Raw::Bool(false) => true,
                Raw::Array(a) => a.is_empty(),
                Raw::Object(m) => m.is_empty(),
                _ => false,
            }
        {
            continue;
        }
        return Err(Fault::invalid(format!(
            "{prefix}{name} is not supported by the simulator."
        )));
    }
    Ok(())
}

pub(super) const MODEL: Check = Check {
    sites: &["sagemaker.CreateModel.check"],
    code: Some("ValidationException"),
    run: |input| model(input),
};

fn model(input: &Fields) -> Result<(), Fault> {
    only(
        input,
        "",
        &["ModelName", "PrimaryContainer", "ExecutionRoleArn", "Tags"],
    )?;
    let container = match input.get("PrimaryContainer") {
        Some(Raw::Object(fields)) => {
            only(
                fields,
                "PrimaryContainer.",
                &["Image", "ModelDataUrl", "Mode"],
            )?;
            Some(fields)
        }
        _ => None,
    };
    let Some(container) = container.filter(|_| text(input, "ExecutionRoleArn").is_some()) else {
        return Err(Fault::invalid(
            "PrimaryContainer and ExecutionRoleArn are required: the simulator loads ModelDataUrl with that role.",
        ));
    };
    if text(container, "Mode").is_some_and(|v| v != "SingleModel") {
        return Err(Fault::invalid(
            "PrimaryContainer.Mode must be SingleModel in the simulator.",
        ));
    }
    let rest = text(container, "ModelDataUrl")
        .and_then(|s| s.strip_prefix("s3://"))
        .unwrap_or_default();
    let (bucket, key) = rest.split_once('/').unwrap_or((rest, ""));
    let alnum = |b: u8| b.is_ascii_lowercase() || b.is_ascii_digit();
    if !(3..=63).contains(&bucket.len())
        || !alnum(bucket.as_bytes()[0])
        || !alnum(bucket.as_bytes()[bucket.len() - 1])
        || !bucket.bytes().all(|b| alnum(b) || matches!(b, b'.' | b'-'))
        || key.chars().any(char::is_control)
    {
        return Err(Fault::invalid(
            "PrimaryContainer.ModelDataUrl must be s3://bucket/key with a valid bucket name and no control characters.",
        ));
    }
    if key.is_empty() {
        return Err(Fault::invalid(
            "PrimaryContainer.ModelDataUrl must name the model.tar.gz object.",
        ));
    }
    Ok(())
}

pub(super) const CONFIG: Check = Check {
    sites: &["sagemaker.CreateEndpointConfig.check"],
    code: Some("ValidationException"),
    run: config,
};

fn config(input: &mut Fields) -> Result<(), Fault> {
    only(
        input,
        "",
        &["EndpointConfigName", "ProductionVariants", "Tags"],
    )?;
    let Some(Raw::Array(variants)) = input.get_mut("ProductionVariants") else {
        return Err(Fault::invalid("ProductionVariants is required."));
    };
    let mut names = BTreeSet::new();
    for item in variants {
        let Raw::Object(v) = item else {
            return Err(Fault::invalid("Expected a production variant."));
        };
        only(
            v,
            "ProductionVariants.",
            &[
                "VariantName",
                "ModelName",
                "InstanceType",
                "InitialInstanceCount",
                "InitialVariantWeight",
            ],
        )?;
        if ["ModelName", "InstanceType", "InitialInstanceCount"]
            .iter()
            .any(|k| matches!(v.get(*k), None | Some(Raw::Null)))
        {
            return Err(Fault::invalid(
                "Every production variant needs ModelName, InstanceType and InitialInstanceCount.",
            ));
        }
        let name = text(v, "VariantName").unwrap_or_default();
        if !names.insert(name.to_owned()) {
            return Err(Fault::invalid(format!(
                "The variant name {name} is used twice."
            )));
        }
        if matches!(v.get("InitialVariantWeight"), None | Some(Raw::Null)) {
            v.insert("InitialVariantWeight".into(), Raw::Number("1".into()));
        }
    }
    Ok(())
}

/// Pass the result of the transaction's ARN lookup. Propagate lookup errors before calling.
pub(crate) fn check_create(
    name: &str,
    exists: bool,
    model_image: Option<(&str, &str)>,
) -> Result<(), Fault> {
    if exists {
        return Err(Fault::invalid(format!(
            "The name {name} is already used in this Region."
        )));
    }
    if let Some((region, image)) = model_image {
        let account = match region {
            "us-east-1" => "382416733822",
            "us-west-2" => "174872318107",
            "ap-northeast-1" => "351501993468",
            "eu-west-1" => "438346466558",
            _ => "",
        };
        let expected = format!("{account}.dkr.ecr.{region}.amazonaws.com/linear-learner:1");
        if account.is_empty() || image != expected {
            return Err(Fault::invalid(format!(
                "The simulator runs no containers. The only image it can use in this Region is the built-in Linear Learner algorithm, {expected}."
            )));
        }
    }
    Ok(())
}

/// The list adapter supplies parsed instants. Only the creation lower bound
/// for models, endpoint configurations and endpoints is inclusive.
#[derive(Default)]
pub(crate) struct Window {
    pub(crate) after: Option<time::OffsetDateTime>,
    pub(crate) before: Option<time::OffsetDateTime>,
}

impl Window {
    fn contains(&self, at: Option<time::OffsetDateTime>, inclusive: bool) -> bool {
        let Some(at) = at else {
            return self.after.is_none() && self.before.is_none();
        };
        self.after.is_none_or(|a| at > a || (inclusive && at == a))
            && self.before.is_none_or(|b| at < b)
    }
}

pub(crate) fn keep(
    operation: &str,
    part: &str,
    document: &Fields,
    creation: &Window,
    modified: &Window,
) -> bool {
    let (field, inclusive) = match operation {
        "ListTrainingJobs" => ("TrainingJobName", false),
        "ListModels" => ("ModelName", true),
        "ListEndpointConfigs" => ("EndpointConfigName", true),
        "ListEndpoints" => ("EndpointName", true),
        _ => return false,
    };
    let stamp = |key| {
        text(document, key).and_then(|v| {
            time::OffsetDateTime::parse(v, &time::format_description::well_known::Rfc3339).ok()
        })
    };
    text(document, field).unwrap_or_default().contains(part)
        && creation.contains(stamp("CreationTime"), inclusive)
        && modified.contains(stamp("LastModifiedTime"), false)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn fields(pairs: &[(&str, &str)]) -> Fields {
        pairs
            .iter()
            .map(|(k, v)| (k.to_string(), Raw::String(v.to_string())))
            .collect()
    }

    #[test]
    fn replace_template_and_preserve_flow_settings() {
        let mut input = Fields::from([(
            "UiTemplate".into(),
            Raw::Object(fields(&[("Content", "abc")])),
        )]);
        (UI.run)(&mut input).unwrap();
        assert_eq!(
            input["UiTemplate"],
            Raw::Object(fields(&[(
                "ContentSha256",
                "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
            )]))
        );
        let mut flow = Fields::from([(
            "HumanLoopActivationConfig".into(),
            Raw::Object(Fields::new()),
        )]);
        assert!((FLOW.run)(&mut flow).is_err());
        flow.insert("HumanLoopRequestSource".into(), Raw::Object(Fields::new()));
        let original = flow.clone();
        (FLOW.run)(&mut flow).unwrap();
        assert_eq!(flow, original);
    }

    #[test]
    fn partial_update_checks_connection_after_merge() {
        let mut d = fields(&[("AppNetworkAccessType", "VpcOnly")]);
        assert!((DOMAIN.run)(&mut d).is_err());
        d.insert("DomainId".into(), Raw::String("d-test".into()));
        (DOMAIN.run)(&mut d).unwrap();
        assert!((CONNECTION.run)(&mut d).is_err());
        let previous = d.clone();
        d.insert("VpcId".into(), Raw::String("vpc-a".into()));
        d.insert(
            "SubnetIds".into(),
            Raw::Array(vec![Raw::String("subnet-a".into())]),
        );
        (CONNECTION.run)(&mut d).unwrap();
        replacement(&previous, &d).unwrap();
        replacement(&d, &d).unwrap();
        assert!(replacement(&d, &previous).is_err());
        d.extend(fields(&[
            ("AuthMode", "SSO"),
            ("TagPropagation", "ENABLED"),
        ]));
        assert!(
            (DOMAIN.run)(&mut d)
                .unwrap_err()
                .message
                .starts_with("AuthMode")
        );
    }

    #[test]
    fn validate_model_and_default_variant_weight() {
        let mut m = fields(&[("ExecutionRoleArn", "role")]);
        for (url, valid) in [
            ("s3://bucket/key", true),
            ("s3://bucket/", false),
            ("s3://BAD/k", false),
            ("s3://bucket/k\n", false),
        ] {
            m.insert(
                "PrimaryContainer".into(),
                Raw::Object(fields(&[("ModelDataUrl", url)])),
            );
            assert_eq!((MODEL.run)(&mut m).is_ok(), valid);
        }
        check_create(
            "test",
            false,
            Some((
                "us-east-1",
                "382416733822.dkr.ecr.us-east-1.amazonaws.com/linear-learner:1",
            )),
        )
        .unwrap();
        assert!(
            check_create("test", true, Some(("us-east-1", "other")))
                .unwrap_err()
                .message
                .contains("already used")
        );
        assert!(check_create("test", false, Some(("us-east-1", "other"))).is_err());
        check_create("test", false, None).unwrap();
        let mut variant = fields(&[
            ("VariantName", "all"),
            ("ModelName", "test"),
            ("InstanceType", "ml.m5.large"),
        ]);
        variant.insert("InitialInstanceCount".into(), Raw::Number("1".into()));
        let item = Raw::Object(variant.clone());
        let mut input =
            Fields::from([("ProductionVariants".into(), Raw::Array(vec![item.clone()]))]);
        (CONFIG.run)(&mut input).unwrap();
        variant.insert("InitialVariantWeight".into(), Raw::Number("1".into()));
        assert_eq!(
            input["ProductionVariants"],
            Raw::Array(vec![Raw::Object(variant)])
        );
        input.insert(
            "ProductionVariants".into(),
            Raw::Array(vec![item.clone(), item]),
        );
        assert_eq!(
            (CONFIG.run)(&mut input).unwrap_err().message,
            "The variant name all is used twice."
        );
    }

    #[test]
    fn list_time_edges() {
        let at = time::OffsetDateTime::UNIX_EPOCH;
        let lower = Window {
            after: Some(at),
            before: None,
        };
        let upper = Window {
            after: None,
            before: Some(at),
        };
        let all = Window::default();
        let input = "amp";
        for (op, key, inclusive) in [
            ("ListModels", "ModelName", true),
            ("ListEndpointConfigs", "EndpointConfigName", true),
            ("ListEndpoints", "EndpointName", true),
            ("ListTrainingJobs", "TrainingJobName", false),
        ] {
            let doc = fields(&[
                (key, "sample"),
                ("CreationTime", "1970-01-01T00:00:00Z"),
                ("LastModifiedTime", "1970-01-01T00:00:00Z"),
            ]);
            assert_eq!(keep(op, input, &doc, &lower, &all), inclusive);
            assert!(!keep(op, input, &doc, &upper, &all));
            assert!(!keep(op, input, &doc, &all, &lower));
            assert!(!keep(op, "AMP", &doc, &all, &all));
        }
    }
}
