//! What the builds and the pipelines of this simulator use in the official AWS
//! Emulator: roles, projects, sources, logs and objects.
use super::{Host, Simulator, builds::LocalLogs};
use crate::schema::Database;
use http::Extensions;
use rusqlite::Connection;
use std::sync::{Arc, Mutex};
use tenka_sim_aws::{roles::trusts, sdk::Verified};
use tenka_sim_catalog_compute::codebuild::ports::Config;
use tenka_sim_catalog_integration::codepipeline::notices::{self, Notice};
use tenka_sim_hybrid::{
    builds::{Delegated, Natives},
    pipelines::Stock,
};
use tenka_sim_rules::aws::codebuild::PipelineRegion;

pub struct Delegation {
    pub builds: Arc<Delegated>,
    pub stock: Arc<Stock>,
}

/// A pipeline that its source started has no request.
fn operator(extensions: &Extensions, region: &str) -> bool {
    let signed = extensions
        .get::<Verified>()
        .and_then(|proof| proof.operator(&["codebuild", "codepipeline"]));
    let pipeline = extensions.get::<PipelineRegion>();
    signed == Some(region) || pipeline.is_some_and(|known| known.0 == region)
}

/// What the parts beside the emulator ask of this process.
pub fn natives() -> Natives {
    Natives { operator, trusts }
}

/// The notification rules for pipelines that stacks of the emulator have.
#[derive(Clone)]
pub struct Rules(Arc<Mutex<Database>>);

impl Rules {
    /// The function gets the database, so it asks nobody else.
    pub fn with<T>(&self, work: impl FnOnce(&Connection) -> T) -> Result<T, String> {
        let db = self.0.lock().map_err(|_| "state unavailable")?;
        Ok(work(&db))
    }

    pub fn of_pipeline(&self, pipeline: &str) -> Result<Vec<Notice>, String> {
        self.with(|db| notices::of_pipeline(db, pipeline))?
            .map_err(|error| format!("{error:?}"))
    }
}

impl<H: Host> Simulator<H> {
    /// Call this after the local stores of the builds are known.
    pub fn with_delegation(mut self, delegation: Option<Delegation>) -> Self {
        if let Some(parts) = delegation {
            let config = Config::clone(&self.catalog.codebuild);
            let local = Arc::new(LocalLogs::default());
            self.catalog.codebuild = Arc::new(parts.builds.configure(config, Some(local)));
            self.catalog.delegation = Some(parts);
        }
        self
    }

    /// The store of the notification rules, for a start whose stacks make them.
    pub fn notification_rules(&self) -> Result<Rules, &'static str> {
        let rules = Rules(self._state.clone());
        match rules.with(notices::prepare) {
            Ok(Ok(())) => Ok(rules),
            _ => Err("cannot prepare the notification rules of pipelines"),
        }
    }

    /// The part that reads the roles of builds, if the emulator has them.
    pub(super) fn delegated_roles(&self) -> Option<&Arc<Delegated>> {
        let builds = &self.catalog.delegation.as_ref()?.builds;
        builds.has_roles().then_some(builds)
    }
}
