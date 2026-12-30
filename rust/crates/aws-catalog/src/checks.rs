//! Bind each validation hook by its generated declaration site. A service
//! with any remaining callback stays out of the table dispatcher.
use crate::{dispatch::Fields, raw::Fault, value::Failure};
use std::{collections::BTreeSet, sync::OnceLock};
mod developer;
mod service;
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
        sites: &["amplify.CreateApp.check", "amplify.CreateBranch.check"],
        code: Some("BadRequestException"),
        run: |v| developer::no_basic_auth(v),
    },
    Check {
        sites: &["codeconnections.CreateConnection.check"],
        code: Some("ValidationException"),
        run: |v| developer::connection_provider(v),
    },
    Check {
        sites: &[
            "stepfunctions.CreateStateMachine.check",
            "stepfunctions.UpdateStateMachine.check",
        ],
        code: Some("InvalidDefinition"),
        run: |v| developer::state_machine_definition(v),
    },
    Check {
        sites: &["chime-sdk-media-pipelines.CreateMediaInsightsPipelineConfiguration.check"],
        code: Some("BadRequestException"),
        run: |v| service::chime_no_tags(v),
    },
    Check {
        sites: &[
            "appmesh.CreateVirtualService.check",
            "appmesh.UpdateVirtualService.check",
        ],
        code: Some("BadRequestException"),
        run: |v| service::app_mesh_virtual_service(v),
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
        sites: &[
            "mediapackagev2.CreateChannel.check",
            "mediapackagev2.UpdateChannel.merged",
        ],
        code: Some("ValidationException"),
        run: |v| service::media_package_v2_channel(v),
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
        if service.definition().model == "codeconnections" {
            assert_eq!(
                service.missing(sites()).collect::<Vec<_>>(),
                ["codeconnections.CreateConnection.record"]
            );
        }
        assert!(crate::table::supported(&service, op));
    }
}
