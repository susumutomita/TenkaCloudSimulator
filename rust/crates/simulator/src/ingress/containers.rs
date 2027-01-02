//! Containers of a local engine that run the builds of CodeBuild: their place
//! in this process, its clock and its database.
use crate::{Host, NativeHost, Simulator, schema::Database};
use std::sync::{Arc, Mutex};
use tenka_sim_catalog_compute::codebuild::{
    container::{course::Course, store},
    ports::{Config, Repositories},
};
use tenka_sim_rules::aws::ACCOUNT;
use tenka_sim_workload::{access::Desk, codebuild::Builds, routes::Later, run::Ledger};
pub use tenka_sim_workload::{
    builds::{Options, Prepare, Setup},
    routes::Routes,
};
use time::OffsetDateTime;

#[derive(Default)]
struct Office(NativeHost);

impl Desk for Office {
    fn now(&self) -> OffsetDateTime {
        OffsetDateTime::from_unix_timestamp_nanos(self.0.unix_nanos())
            .expect("the clock of the host shows a date")
    }
    fn log(&self, line: &str) {
        self.0.log(line);
    }
}

/// Check what the operator configured. Nothing without an engine.
pub async fn setup(
    options: Options,
    routes: Option<Arc<dyn Routes>>,
) -> Result<Option<Arc<Setup>>, String> {
    let setup = Setup::new(options, routes, Arc::new(Office::default())).await?;
    Ok(setup.map(Arc::new))
}

/// What the builds keep in the database of this process.
struct Books {
    state: Arc<Mutex<Database>>,
    desk: Arc<dyn Desk>,
}

impl Books {
    /// Requests hold the database as well, so wait for it on another thread.
    fn with<T: Send + 'static>(
        &self,
        work: impl FnOnce(&Database) -> Result<T, String> + Send + 'static,
    ) -> Later<'_, Result<T, String>> {
        let state = self.state.clone();
        Box::pin(async move {
            let done = tokio::task::spawn_blocking(move || {
                work(&*state.lock().map_err(|_| "state unavailable")?)
            });
            done.await.map_err(|error| error.to_string())?
        })
    }
}

impl Ledger for Books {
    fn now(&self) -> OffsetDateTime {
        self.desk.now()
    }

    fn save<'a>(
        &'a self,
        region: &'a str,
        id: &'a str,
        course: &'a Course,
        end: i64,
    ) -> Later<'a, Result<(), String>> {
        let (region, id, course) = (region.to_owned(), id.to_owned(), course.clone());
        self.with(move |db| {
            store::save(db, &region, &id, &course, end).map_err(|error| error.to_string())
        })
    }

    fn connection<'a>(&'a self, arn: &'a str) -> Later<'a, Result<String, String>> {
        let arn = arn.to_owned();
        self.with(move |db| {
            tenka_sim_aws_catalog::connections::available(db, &arn)
                .map_err(|error| format!("{error:?}"))?
        })
    }
}

impl<H: Host> Simulator<H> {
    /// Let containers run every build. Call this in the runtime that runs them.
    pub fn with_container_builds(
        mut self,
        setup: Option<Arc<Setup>>,
        repositories: Option<Arc<dyn Repositories>>,
    ) -> Self {
        let Some(setup) = setup else {
            return self;
        };
        let books = Books {
            state: self._state.clone(),
            desk: setup.desk.clone(),
        };
        let builds = Builds::new(setup, Arc::new(books), repositories.clone(), ACCOUNT);
        self.catalog.codebuild = Arc::new(Config {
            containers: Some(Arc::new(builds.clone())),
            repositories,
            ..Config::clone(&self.catalog.codebuild)
        });
        self.catalog.builds = Some(builds);
        self
    }

    /// End every build that runs in a container, and wait until the engine has
    /// removed the containers.
    pub async fn close_builds(&self) {
        if let Some(builds) = &self.catalog.builds {
            builds.close().await;
        }
    }
}

#[cfg(all(test, unix))]
#[expect(
    clippy::disallowed_methods,
    reason = "the engine and the state of the tests"
)]
mod tests;
