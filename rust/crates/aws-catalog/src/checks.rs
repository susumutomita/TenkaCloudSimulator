//! Bind each validation hook by its generated declaration site. A service
//! with any remaining callback stays out of the table dispatcher.
use crate::{dispatch::Fields, raw::Fault, value::Failure};
use std::{collections::BTreeSet, sync::OnceLock};
mod batch_metadata;
mod ecs;
pub(crate) mod personalize;
pub(crate) mod sagemaker_config;
mod sagemaker_metadata;
mod sagemaker_project;
mod service;
pub(crate) mod storage;
mod transcribe;
mod translate;

struct Check {
    sites: &'static [&'static str],
    code: Option<&'static str>,
    run: fn(&mut Fields) -> Result<(), Fault>,
}

static CHECKS: &[Check] = &[
    Check {
        sites: &[
            "b2bi.CreatePartnership.check",
            "b2bi.UpdatePartnership.check",
        ],
        code: Some("ValidationException"),
        run: |v| {
            if v.get("capabilities").is_some_and(
                |caps| !matches!(caps,crate::raw::Raw::Array(items) if !items.is_empty()),
            ) {
                return Err(Fault::invalid(
                    "Specify at least one trading capability for the partnership.",
                ));
            }
            Ok(())
        },
    },
    Check {
        sites: &["chime-sdk-media-pipelines.CreateMediaInsightsPipelineConfiguration.check"],
        code: Some("BadRequestException"),
        run: |v| service::chime_no_tags(v),
    },
    Check {
        sites: &[
            "emr-serverless.CreateApplication.check",
            "emr-serverless.UpdateApplication.check",
        ],
        code: None,
        run: |v| service::emr_serverless_image_scope(v),
    },
    Check {
        sites: &["translate.CreateParallelData.check"],
        code: Some("InvalidParameterValueException"),
        run: |v| translate::parallel_data_source(v),
    },
    Check {
        sites: &["translate.ImportTerminology.check"],
        code: Some("InvalidParameterValueException"),
        run: translate::terminology_file,
    },
];

/// Checks of services that are served operation by operation.
static ATTACHED: &[Check] = &[
    Check {
        sites: &["comprehend.TagResource.check"],
        code: Some("InvalidRequestException"),
        run: service::comprehend_tags,
    },
    Check {
        sites: &[
            "repostspace.TagResource.check",
            "repostspace.UntagResource.check",
            "repostspace.ListTagsForResource.check",
        ],
        code: None,
        run: service::space_arn,
    },
    Check {
        sites: &[
            "workspaces.CreateIpGroup.check",
            "workspaces.UpdateRulesOfIpGroup.check",
        ],
        code: Some("InvalidParameterValuesException"),
        run: service::workspace_rules,
    },
    Check {
        sites: &["workspaces.CreateConnectionAlias.check"],
        code: Some("InvalidParameterValuesException"),
        run: service::workspace_no_tags,
    },
    Check {
        sites: &[
            "rekognition.TagResource.check",
            "rekognition.UntagResource.check",
            "rekognition.ListTagsForResource.check",
        ],
        code: None,
        run: service::collection_arn,
    },
    Check {
        sites: &[
            "workspaces-thin-client.ListDevices.check",
            "workspaces-thin-client.TagResource.check",
            "workspaces-thin-client.UntagResource.check",
            "workspaces-thin-client.ListTagsForResource.check",
        ],
        code: Some("ValidationException"),
        run: service::thin_client_metadata,
    },
    Check {
        sites: &[
            "appflow.TagResource.check",
            "appflow.UntagResource.check",
            "appflow.ListTagsForResource.check",
        ],
        code: Some("ValidationException"),
        run: |input| service::appflow_taggable(input),
    },
    Check {
        sites: &[
            "macie2.CreateAllowList.check",
            "macie2.UpdateAllowList.check",
        ],
        code: Some("ValidationException"),
        run: |input| service::allow_list(input),
    },
    Check {
        sites: &[
            "macie2.CreateFindingsFilter.check",
            "macie2.UpdateFindingsFilter.check",
        ],
        code: Some("ValidationException"),
        run: |input| service::findings_filter(input),
    },
    Check {
        sites: &["iotwireless.TagResource.check"],
        code: Some("ValidationException"),
        run: service::wireless_tags,
    },
    Check {
        sites: &["kinesis.CreateStream.check"],
        code: Some("InvalidArgumentException"),
        run: |v| service::kinesis_capacity(v),
    },
    Check {
        sites: &[
            "kinesis.DescribeStreamSummary.check",
            "kinesis.DeleteStream.check",
        ],
        code: Some("InvalidArgumentException"),
        run: service::kinesis_stream,
    },
    batch_metadata::SERVICE_ENVIRONMENT,
    batch_metadata::SCHEDULING_POLICY,
    batch_metadata::CONSUMABLE_RESOURCE,
    personalize::DATASET,
    personalize::GROUP,
    personalize::SCHEMA,
    personalize::SOLUTION,
    personalize::VERSION,
    sagemaker_config::CONFIG,
    sagemaker_config::DOMAIN,
    sagemaker_config::FLOW,
    sagemaker_config::MODEL,
    sagemaker_config::UI,
    sagemaker_metadata::EXPERIMENT,
    sagemaker_metadata::LIFECYCLE,
    sagemaker_metadata::REPOSITORY,
    sagemaker_project::CREATE,
    sagemaker_project::LIST,
    sagemaker_project::UPDATE,
    storage::POOL,
    storage::PREFERENCES,
    transcribe::FILTER,
    transcribe::VOCABULARY,
];

pub(crate) fn attached(model: &str) -> Vec<crate::attach::Attachment> {
    if model == "ecs" {
        return ecs::HOOKS.to_vec();
    }
    if model == "cloudtrail" {
        use crate::attach::Hook;
        return vec![
            (
                "cloudtrail.CreateTrail.check",
                Hook::Check(service::trail_create),
            ),
            (
                "cloudtrail.UpdateTrail.check",
                Hook::Check(service::no_organization_trail),
            ),
        ];
    }
    let of = |site: &str| site.split_once('.').is_some_and(|(name, _)| name == model);
    ATTACHED
        .iter()
        .flat_map(|check| check.sites.iter().map(move |site| (*site, check)))
        .filter(|(site, _)| of(site))
        .map(|(site, check)| (site, crate::attach::Hook::Listed(check.run, check.code)))
        .collect()
}

pub(crate) fn sites() -> &'static BTreeSet<String> {
    static SITES: OnceLock<BTreeSet<String>> = OnceLock::new();
    SITES.get_or_init(|| {
        CHECKS
            .iter()
            .flat_map(|check| check.sites)
            .chain(crate::elasticache::checks::SITES)
            .chain(crate::memorydb::checks::SITES)
            .map(|s| s.to_string())
            .collect()
    })
}

pub(crate) fn apply(id: &str, fields: &mut Fields) -> Result<(), Failure> {
    if let Some(op) = id
        .strip_prefix("rds.")
        .and_then(|s| s.strip_suffix(".check"))
    {
        return crate::rds::input::check(op, fields);
    }
    if id.starts_with("memorydb.") {
        return crate::memorydb::checks::apply(id, fields);
    }
    if id.starts_with("elasticache.") {
        return crate::elasticache::checks::apply(id, fields);
    }
    let check = CHECKS
        .iter()
        .chain(ATTACHED)
        .find(|check| check.sites.contains(&id))
        .ok_or_else(crate::authorize::internal)?;
    (check.run)(fields).map_err(|fault| Failure {
        fault,
        code: check.code.map(String::from),
        fields: Fields::new(),
    })
}

#[cfg(all(test, feature = "all-services"))]
#[test]
fn every_site_exists_once_and_incomplete_services_stay_unavailable() {
    assert_eq!(
        sites().len(),
        CHECKS.iter().map(|c| c.sites.len()).sum::<usize>()
            + crate::elasticache::checks::SITES.len()
            + crate::memorydb::checks::SITES.len()
    );
    assert!(!crate::table::supported(
        &crate::load("dms").unwrap(),
        "CreateReplicationInstance"
    ));
    let rds = crate::load("rds").unwrap();
    assert_eq!(rds.definition().ops.len(), 44);
    for op in &rds.definition().ops {
        let name = op["Name"].as_str().unwrap();
        assert!(crate::table::supported(&rds, name), "{name}");
    }
    for id in sites() {
        let mut path = id.split('.');
        let service = crate::load(path.next().unwrap()).unwrap();
        let op = path.next().unwrap();
        let crate::Route::Declared { spec, .. } = service.route(op) else {
            panic!("{id}")
        };
        let key = match path.next() {
            Some("check") => "Check",
            Some("merged") => "Merged",
            _ => panic!("{id}"),
        };
        assert_eq!(spec[key], id.as_str());
        assert!(crate::table::supported(&service, op), "{id}");
    }
}
