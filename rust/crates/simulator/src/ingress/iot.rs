//! The worker of AWS IoT rules. It holds the database only while it reads a
//! message and while it stores what the actions of the rule did.
use super::{Host, Simulator};
use crate::catalog::Neighbors;
use std::panic::{AssertUnwindSafe, catch_unwind};
use tenka_sim_catalog_network::rules::{self, Broken, Outcome, Process};
use tenka_sim_rules::aws::ACCOUNT;
use time::OffsetDateTime;

impl<H: Host> Simulator<H> {
    fn now(&self) -> Result<OffsetDateTime, Broken> {
        OffsetDateTime::from_unix_timestamp_nanos(self.host.unix_nanos()).map_err(|_| Broken)
    }

    /// Nothing in one message or event can stop the simulator.
    fn guarded<T>(&self, work: impl FnOnce() -> Result<T, Broken>) -> Result<T, Broken> {
        catch_unwind(AssertUnwindSafe(work)).unwrap_or_else(|_| {
            self.host
                .log("The simulator failed while it ran an AWS IoT rule");
            Err(Broken)
        })
    }

    /// Count this start for the message that is first to run.
    pub fn count_iot_start(&self) -> bool {
        self._state
            .lock()
            .is_ok_and(|db| rules::count_start(&db).is_ok())
    }

    /// Run the rules of the waiting messages.
    pub fn run_iot_rules(&self, stopping: &dyn Fn() -> bool) {
        while !stopping() && matches!(self.run_iot_rule(), Ok(true)) {}
    }

    /// Run the rule of the oldest waiting message. False when none waits.
    fn run_iot_rule(&self) -> Result<bool, Broken> {
        let mut entropy = |bytes: &mut [u8]| self.host.random(bytes);
        let lock = || self._state.lock().map_err(|_| Broken);
        let Some(waiting) = rules::oldest(&*lock()?, &mut entropy)? else {
            return Ok(false);
        };
        let process = Process {
            account: ACCOUNT,
            now: self.now()?,
            platform: &Neighbors::of(&self.host),
        };
        let exhausted = waiting.exhausted();
        if exhausted.is_none() {
            let ran = self.guarded(|| {
                let evaluated = waiting.evaluate(&process, &mut entropy)?;
                waiting.finish(&*lock()?, &process, &evaluated)
            });
            match ran {
                Ok(Outcome::Ran(ran)) => {
                    for message in &ran.published {
                        self.catalog.mqtt.deliver(&ran.region, message);
                    }
                    return Ok(true);
                }
                Ok(Outcome::Replaced) => return Ok(true),
                Err(Broken) => {}
            }
        }
        waiting.drop_it(&*lock()?, &process, exhausted)?;
        Ok(true)
    }

    /// A number that no other start of the simulator takes events under.
    pub fn event_runner(&self) -> Result<i64, String> {
        let mut bytes = [0; 8];
        self.host.random(&mut bytes)?;
        Ok((u64::from_le_bytes(bytes) >> 2) as i64 + 1)
    }

    /// Run the functions for the events that Lambda accepted from rules. A
    /// function that is stopped with the simulator runs again at the next
    /// start, under another `runner`.
    #[cfg(feature = "python")]
    pub fn run_iot_functions(&self, runner: i64, stopping: &dyn Fn() -> bool) {
        while !stopping() && matches!(self.run_iot_function(runner, stopping), Ok(true)) {}
    }

    #[cfg(feature = "python")]
    fn run_iot_function(&self, runner: i64, stopping: &dyn Fn() -> bool) -> Result<bool, Broken> {
        use tenka_sim_aws::shared::deliver;
        let Some(event) = rules::EVENTS.take(&*self._state.lock()?, runner)? else {
            return Ok(false);
        };
        let ran = if event.is_stale(self.now()?) {
            None
        } else {
            let context = self.lambda_context("", false);
            let data = event.event.clone();
            let ran = self
                .guarded(|| Ok(deliver::run(&context, &event.function, data, stopping)))
                .unwrap_or_else(|_| Err("the simulator failed while it ran".into()));
            if stopping() {
                return Ok(false);
            }
            Some(ran)
        };
        event.finish(&*self._state.lock()?, ran)?;
        Ok(true)
    }
}
