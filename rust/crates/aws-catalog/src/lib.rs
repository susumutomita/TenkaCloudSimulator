pub const COMPONENT: &str = "aws-catalog";

pub mod sector {
    pub const BUSINESS: &str = "business";
    pub const COMPUTE: &str = "compute";
    pub const DATA: &str = "data";
    pub const INTEGRATION: &str = "integration";
    pub const MANAGEMENT: &str = "management";
    pub const MEDIA: &str = "media";
    pub const ML: &str = "ml";
    pub const NETWORK: &str = "network";
    pub const SECURITY: &str = "security";
}

pub const SECTORS: &[&str] = &[
    sector::BUSINESS,
    sector::COMPUTE,
    sector::DATA,
    sector::INTEGRATION,
    sector::MANAGEMENT,
    sector::MEDIA,
    sector::ML,
    sector::NETWORK,
    sector::SECURITY,
];

pub mod admit;
pub mod agent_records;
pub mod attach;
pub mod authorize;
pub mod b2bi;
mod bcm_data_exports;
mod bedrock;
mod catalog_labels;
mod checks;
mod codeartifact;
mod connect;
pub mod connections;
pub mod container;
pub mod control;
mod controltower;
pub mod cron;
pub mod csv;
mod deadline;
pub mod deliver;
pub mod describe;
mod detail;
pub mod dispatch;
pub mod docdb;
pub mod ecr;
mod effective;
pub mod elasticache;
pub mod failure;
mod forecast;
pub mod form;
mod frauddetector;
pub mod generate;
pub mod guest;
pub mod handover;
pub mod history;
pub mod inference;
mod inventory;
mod ivs_realtime;
mod kinesisanalyticsv2;
mod kinesisvideo;
pub mod list;
pub mod lookup;
mod managedblockchain;
mod marketplace_views;
mod mediapackage_vod;
mod mediapackagev2;
pub mod members;
pub mod memorydb;
pub mod model;
pub mod mutation;
pub mod operator;
mod pcs;
pub mod personalize;
pub mod ports;
pub mod prepare;
pub mod project;
pub mod python_package;
pub mod query;
pub mod quota;
pub mod raw;
pub mod rds;
pub mod redis;
mod redshift;
pub mod references;
pub mod region;
pub mod remove;
mod resource_explorer;
pub mod response;
pub mod rest;
pub mod route;
mod security_ir;
mod spec;
mod stack;
pub mod store;
mod swf;
pub mod table;
pub mod tagging;
pub mod tags;
pub mod traffic;
pub mod validate;
pub mod value;
pub mod wire;
pub mod xml;
use anyhow::{Context, Result};
pub use spec::{Definition, OperationKind, Route, Service};

struct Source {
    name: &'static str,
    spec: &'static [u8],
    model: &'static [u8],
    hooks: &'static [&'static str],
}
static SOURCES: &[Source] = include!(concat!(env!("OUT_DIR"), "/catalog.rs"));

/// Only services compiled into this target are enumerable or loadable.
pub fn names() -> impl ExactSizeIterator<Item = &'static str> {
    SOURCES.iter().map(|s| s.name)
}

pub fn load(name: &str) -> Result<Service> {
    let pos = SOURCES
        .binary_search_by_key(&name, |s| s.name)
        .map_err(|_| anyhow::anyhow!("catalog model {name} is not embedded"))?;
    Service::bind(&SOURCES[pos]).with_context(|| format!("catalog {name}"))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::BTreeSet;

    #[test]
    fn every_selected_model_resolves_with_its_own_function_sites() -> Result<()> {
        if cfg!(feature = "service-rds") {
            assert!(names().any(|n| n == "rds"));
        }
        if !cfg!(any(feature = "all-services", feature = "service-rds")) {
            assert!(load("rds").is_err());
        }
        let mut counts = [0usize; 3];
        let mut resources = 0;
        let mut routes = 0;
        let mut shapes = 0;
        let mut functions = BTreeSet::new();
        for name in names() {
            let service = load(name)?;
            resources += service.definition().resources.len();
            shapes += service.model().shapes.len();
            for op in service.model().routes.keys() {
                routes += 1;
                match service.route(op) {
                    Route::Declared { kind, .. } => counts[kind as usize] += 1,
                    Route::OfficialOnly => assert!(!service.model().operations.contains_key(op)),
                    Route::Unknown => panic!("lost official route {name}.{op}"),
                }
            }
            for id in service.missing(&BTreeSet::new()) {
                assert!(functions.insert(id.to_owned()));
            }
            assert!(service.missing(&functions).next().is_none());
        }
        if cfg!(feature = "all-services") {
            assert_eq!(
                (names().len(), resources, routes, shapes, functions.len()),
                (239, 603, 12746, 39027, 4205)
            );
            assert_eq!(counts, [1604, 1080, 2160]);
        }
        Ok(())
    }
}
