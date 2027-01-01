//! AWS IoT Jobs: snapshot jobs and their executions, one for each thing. An
//! execution binds the identifier of its thing, so a thing that is deleted and
//! created again under the same name starts without executions.
mod control;
mod device;
mod executions;
mod store;
mod validate;

use super::registry::request;
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, Input},
    lookup::Lookup,
    references::Result,
    store::{fingerprint, page},
    value::{Canonical, Failure},
};

pub(super) const HOOKS: &[Attachment] = &[
    ("iot.CreateJob.check", Hook::Check(validate::create)),
    ("iot.CreateJob.handle", Hook::Handle(control::create)),
    ("iot.DescribeJob.handle", Hook::Handle(control::describe)),
    ("iot.GetJobDocument.handle", Hook::Handle(control::describe)),
    ("iot.ListJobs.handle", Hook::Handle(control::list)),
    ("iot.UpdateJob.check", Hook::Check(validate::update)),
    ("iot.UpdateJob.handle", Hook::Handle(control::change)),
    ("iot.CancelJob.check", Hook::Check(validate::state)),
    ("iot.CancelJob.handle", Hook::Handle(control::change)),
    ("iot.DeleteJob.check", Hook::Check(validate::state)),
    ("iot.DeleteJob.handle", Hook::Handle(control::change)),
    (
        "iot.DescribeJobExecution.handle",
        Hook::Handle(executions::describe),
    ),
    (
        "iot.ListJobExecutionsForJob.handle",
        Hook::Handle(executions::list),
    ),
    (
        "iot.ListJobExecutionsForThing.handle",
        Hook::Handle(executions::list),
    ),
    ("iot.CancelJobExecution.check", Hook::Check(validate::state)),
    (
        "iot.CancelJobExecution.handle",
        Hook::Handle(executions::change),
    ),
    ("iot.DeleteJobExecution.check", Hook::Check(validate::state)),
    (
        "iot.DeleteJobExecution.handle",
        Hook::Handle(executions::change),
    ),
];

/// The side of a job that a device calls.
pub(crate) const DEVICE: &[Attachment] = &[
    (
        "iot-jobs-data.GetPendingJobExecutions.handle",
        Hook::Handle(device::pending),
    ),
    (
        "iot-jobs-data.StartNextPendingJobExecution.check",
        Hook::Check(validate::device),
    ),
    (
        "iot-jobs-data.StartNextPendingJobExecution.handle",
        Hook::Handle(device::start),
    ),
    (
        "iot-jobs-data.DescribeJobExecution.handle",
        Hook::Handle(device::describe),
    ),
    (
        "iot-jobs-data.UpdateJobExecution.check",
        Hook::Check(validate::progress),
    ),
    (
        "iot-jobs-data.UpdateJobExecution.handle",
        Hook::Handle(device::update),
    ),
];

/// One page of a list, whose token belongs to the caller and the request.
struct Page {
    limit: i64,
    after: i64,
    scope: String,
}

impl Page {
    fn read(q: &Lookup<'_, '_, '_, '_>, input: &Input) -> Result<Self> {
        let scope = format!(
            "{}\0{}",
            q.call.principal,
            fingerprint(input, &["nextToken", "maxResults"]).map_err(Failure::from)?
        );
        let limit = match input.get("maxResults") {
            Some(Canonical::Integer(n)) => *n,
            _ => 100,
        };
        let after = match input.get("nextToken") {
            Some(Canonical::String(token)) => {
                page::page_after(token, q.call.name, &q.call.region, &scope)
                    .ok_or_else(|| request("The nextToken was not issued for this request."))?
            }
            _ => 0,
        };
        Ok(Self {
            limit,
            after,
            scope,
        })
    }

    /// Cut one item more than a page to the page, and say where the next starts.
    fn close<T>(
        self,
        q: &Lookup<'_, '_, '_, '_>,
        items: &mut Vec<T>,
        seq: impl Fn(&T) -> i64,
    ) -> Option<String> {
        let limit = usize::try_from(self.limit).unwrap_or(0);
        if items.len() <= limit {
            return None;
        }
        items.truncate(limit);
        let last = items.last().map_or(0, seq);
        Some(page::page_token(
            q.call.name,
            &q.call.region,
            &self.scope,
            last,
        ))
    }
}
