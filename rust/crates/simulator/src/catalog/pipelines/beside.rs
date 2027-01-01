//! The state of the process for the work beside the requests.
use super::{super::Runtime, Local};
use crate::{Host, catalog::Neighbors, schema};
use std::{sync::Mutex, time::Duration};
use tenka_sim_aws_catalog::{authorize::internal, rds::clock, references::Result};
use tenka_sim_catalog_integration::codepipeline::{Desk, Job, Scene};
use tenka_sim_rules::aws::{ACCOUNT, codebuild::PipelineRegion};
use time::OffsetDateTime;

pub(crate) struct Beside<'a> {
    pub state: &'a Mutex<schema::Database>,
    pub host: &'a dyn Host,
    pub runtime: &'a Runtime,
    pub stopping: &'a dyn Fn() -> bool,
}

impl Desk for Beside<'_> {
    fn change(
        &self,
        region: &str,
        change: &mut dyn FnMut(&Job<'_, '_>) -> Result<()>,
    ) -> Result<()> {
        let db = self.state.lock().map_err(|_| internal())?;
        let now = OffsetDateTime::from_unix_timestamp_nanos(self.host.unix_nanos())
            .map_err(|_| internal())?;
        let platform = Neighbors(Local(self.host, self.runtime.elsewhere()));
        let mut extensions = http::Extensions::new();
        self.runtime.extend(&mut extensions);
        extensions.insert(PipelineRegion(region.into()));
        let scene = Scene {
            region,
            account: ACCOUNT,
            now: clock(now),
            random: &|bytes| self.host.random(bytes).is_ok(),
            platform: &platform,
            extensions: &extensions,
            sources: &self.runtime.pipelines,
        };
        let tx = db.unchecked_transaction()?;
        scene.change(tx, |tx| Ok(tx.commit()?), change)
    }

    fn now(&self) -> i64 {
        self.host.unix_millis()
    }

    fn pause(&self) -> bool {
        (0..10).all(|_| {
            !self.closing() && self.host.blocking_sleep(Duration::from_millis(100)).is_ok()
        })
    }

    fn closing(&self) -> bool {
        (self.stopping)()
    }

    fn log(&self, line: &str) {
        self.host.log(line);
    }
}
