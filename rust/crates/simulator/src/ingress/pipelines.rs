//! The work of AWS CodePipeline beside the requests. The caller runs each
//! function on a blocking thread, because repositories answer slowly.
use super::{Host, Simulator};
use crate::catalog::pipelines::Beside;
use std::sync::Arc;
use tenka_sim_catalog_integration::{
    codepipeline::{self, Sources, Task, events::Events},
    repositories::Repositories,
};

impl<H: Host> Simulator<H> {
    /// The repositories of the connections that the operator completed, and the
    /// receiver of the events of pipelines. Without a receiver the database
    /// notes no events, also not for a later process that has one.
    pub fn with_pipelines(
        mut self,
        repositories: Option<Arc<dyn Repositories>>,
        events: Option<Box<dyn Events>>,
    ) -> Result<Self, &'static str> {
        let db = self._state.lock().map_err(|_| "state unavailable")?;
        codepipeline::events::prepare(&db, events.is_some())
            .map_err(|_| "cannot prepare the events of pipelines")?;
        drop(db);
        self.catalog.pipelines = Arc::new(Sources::new(repositories, events));
        Ok(self)
    }

    fn beside<T>(&self, stopping: &dyn Fn() -> bool, work: impl FnOnce(&Beside<'_>) -> T) -> T {
        work(&Beside {
            state: &self._state,
            host: &self.host,
            runtime: &self.catalog,
            stopping,
        })
    }

    /// The next thing that a pipeline waits for.
    pub fn next_pipeline_task(&self) -> Option<Task> {
        for note in self.catalog.pipelines.notes() {
            self.host.log(&note);
        }
        self.catalog.pipelines.next()
    }

    pub fn run_pipeline_task(&self, task: &Task, stopping: impl Fn() -> bool) {
        self.beside(&stopping, |desk| {
            codepipeline::work(desk, &self.catalog.pipelines, task)
        });
    }

    /// Whether a change since the last call can have noted events for somebody.
    pub fn pipelines_changed(&self) -> bool {
        self.catalog.pipelines.changed() && self.catalog.pipelines.events.is_some()
    }

    pub fn send_pipeline_events(&self, stopping: impl Fn() -> bool) {
        self.beside(&stopping, |desk| {
            codepipeline::send(desk, &self.catalog.pipelines)
        });
    }

    /// Start the pipelines whose branches or tags changed.
    pub fn watch_sources(&self, stopping: impl Fn() -> bool) {
        if self.catalog.pipelines.repositories.is_some() {
            self.beside(&stopping, |desk| {
                codepipeline::watch(desk, &self.catalog.pipelines)
            });
        }
    }

    /// End the reads that go on, so that the process can end.
    pub fn stop_sources(&self) {
        if let Some(repositories) = &self.catalog.pipelines.repositories {
            repositories.stop();
        }
    }
}
