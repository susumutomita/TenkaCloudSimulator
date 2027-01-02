//! The reads of repositories and the events of AWS CodePipeline. A provider
//! cannot send a webhook to a simulator on a private address, so the branches
//! and tags are compared from time to time.
use anyhow::Result;
use std::{sync::Arc, time::Duration};
use tenka_simulator::{NativeHost, Simulator};
use tokio::{
    sync::watch::Receiver,
    task::JoinSet,
    time::{Instant, MissedTickBehavior, interval_at},
};

const PERIOD: Duration = Duration::from_secs(10);
const LOOK: Duration = Duration::from_millis(50);

pub async fn worker(sim: Arc<Simulator<NativeHost>>, mut closing: Receiver<bool>) -> Result<()> {
    let mut period = interval_at(Instant::now() + PERIOD, PERIOD);
    let mut look = interval_at(Instant::now(), LOOK);
    for timer in [&mut period, &mut look] {
        timer.set_missed_tick_behavior(MissedTickBehavior::Skip);
    }
    let mut tasks = JoinSet::new();
    // One comparison and one delivery at a time.
    let (mut watch, mut events) = (JoinSet::new(), JoinSet::new());
    let mut waiting = false;
    loop {
        tokio::select! {
            biased;
            _ = closing.changed() => break,
            Some(done) = tasks.join_next(), if !tasks.is_empty() => done?,
            Some(done) = watch.join_next(), if !watch.is_empty() => done?,
            Some(done) = events.join_next(), if !events.is_empty() => done?,
            _ = period.tick() => {
                waiting = true;
                if watch.is_empty() {
                    let (sim, stop) = (sim.clone(), closing.clone());
                    watch.spawn_blocking(move || sim.watch_sources(|| *stop.borrow()));
                }
            }
            _ = look.tick() => {
                while let Some(task) = sim.next_pipeline_task() {
                    let (sim, stop) = (sim.clone(), closing.clone());
                    tasks.spawn_blocking(move || sim.run_pipeline_task(&task, || *stop.borrow()));
                }
                waiting |= sim.pipelines_changed();
                if waiting && events.is_empty() {
                    waiting = false;
                    let (sim, stop) = (sim.clone(), closing.clone());
                    events.spawn_blocking(move || sim.send_pipeline_events(|| *stop.borrow()));
                }
            }
        }
    }
    sim.stop_sources();
    for mut work in [tasks, watch, events] {
        while let Some(done) = work.join_next().await {
            done?;
        }
    }
    Ok(())
}
