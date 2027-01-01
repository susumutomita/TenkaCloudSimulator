//! The state of the process for the work beside the requests.
use super::Local;
use crate::{Host, schema};
use std::{sync::Mutex, time::Duration};
use tenka_sim_aws_catalog::{authorize::internal, rds::clock, references::Result};
use tenka_sim_catalog_integration::codepipeline::{Desk, Job, Scene, Sources};
use tenka_sim_rules::aws::ACCOUNT;
use time::OffsetDateTime;

pub(crate) struct Beside<'a> {
    pub state: &'a Mutex<schema::Database>,
    pub host: &'a dyn Host,
    pub sources: &'a Sources,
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
        let store = Local(self.host);
        let scene = Scene {
            region,
            account: ACCOUNT,
            now: clock(now),
            random: &|bytes| self.host.random(bytes).is_ok(),
            stores: Some(&store),
            sources: self.sources,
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
