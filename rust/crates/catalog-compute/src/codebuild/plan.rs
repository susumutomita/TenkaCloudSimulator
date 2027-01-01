//! A build that the simulator interprets itself. Its plan says how long each
//! buildspec phase takes and which command fails it. Nothing runs in the
//! background: every read evaluates the plan at its own time.
use super::container::course::{self, FAILED, IN_PROGRESS, STOPPED, SUCCEEDED, TIMED_OUT, View};
use serde::{Deserialize, Serialize};
use tenka_sim_rules::aws::codebuild::{RUNTIME_MISSING, WORKER_FAILURE, command::exit_status};

/// The buildspec phases in the order CodeBuild runs them, and the
/// BuildPhaseType that each one is reported as.
pub const PHASES: [&str; 4] = ["install", "pre_build", "build", "post_build"];
const TYPES: [&str; 4] = ["INSTALL", "PRE_BUILD", "BUILD", "POST_BUILD"];
const MINUTE: i64 = 60_000;

/// What one buildspec phase does: it takes `seconds` of the clock and then
/// succeeds, or fails on the command that `failed` names.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct Phase {
    #[serde(default)]
    pub seconds: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub failed: String,
    /// Why the source could not be used. Only the first phase has it.
    #[serde(
        default,
        rename = "sourceError",
        skip_serializing_if = "String::is_empty"
    )]
    pub source_error: String,
}

/// The outcome of a buildspec, one entry for each of its phases.
pub type Plan = [Phase; 4];

/// A build whose source could not be used.
pub fn unusable(reason: &str) -> Plan {
    let mut plan = Plan::default();
    plan[0].source_error = reason.into();
    plan
}

/// When the build ends unless it is stopped: the end of its last phase, or
/// its timeout when that comes first.
pub fn natural_end(start: i64, plan: &Plan, timeout: i64) -> i64 {
    let end = schedule(start, plan).0.last().map_or(start, |p| p.end);
    end.min(start.saturating_add(timeout.saturating_mul(MINUTE)))
}

fn context(kind: &str, failed: &str) -> (String, String) {
    if failed == WORKER_FAILURE
        || kind == "DOWNLOAD_SOURCE"
        || kind == "INSTALL" && failed == RUNTIME_MISSING
    {
        return ("CLIENT_ERROR".into(), failed.into());
    }
    let status = exit_status(failed);
    (
        "COMMAND_EXECUTION_ERROR".into(),
        format!("Error while executing command: {failed}. Reason: exit status {status}"),
    )
}

/// A phase that ended, with the command that failed it or none.
fn ended(kind: &str, start: i64, end: i64, failed: &str) -> course::Phase {
    let (code, message) = if failed.is_empty() {
        Default::default()
    } else {
        context(kind, failed)
    };
    course::Phase {
        kind: kind.into(),
        status: if failed.is_empty() { SUCCEEDED } else { FAILED }.into(),
        start,
        end,
        code,
        message,
    }
}

/// The phases as they run when nothing interrupts them, and whether one
/// fails. They follow the diagram "Build phase transitions" of the user guide:
/// a failed INSTALL or PRE_BUILD ends the buildspec phases, and a failed BUILD
/// still runs POST_BUILD.
fn schedule(start: i64, plan: &Plan) -> (Vec<course::Phase>, bool) {
    let mut schedule = vec![ended("SUBMITTED", start, start, "")];
    let (mut at, mut failed) = (start, false);
    for (i, phase) in plan.iter().enumerate() {
        let end = at.saturating_add(phase.seconds.saturating_mul(1000));
        schedule.push(ended(TYPES[i], at, end, &phase.failed));
        at = end;
        failed |= !phase.failed.is_empty();
        if !phase.failed.is_empty() && i < 2 {
            break;
        }
    }
    (schedule, failed)
}

/// The build at `now`. `stop` is when StopBuild was accepted.
pub fn timeline(start: i64, plan: &Plan, timeout: i64, stop: Option<i64>, now: i64) -> View {
    // A build never reads earlier than its own start, so one that takes no
    // time stays ended when the clock steps back behind it.
    let mut now = now.max(start);
    let (schedule, failed) = schedule(start, plan);
    let (mut end, mut cut) = (natural_end(start, plan, timeout), None);
    if schedule.last().is_some_and(|phase| phase.end > end) {
        cut = Some(TIMED_OUT);
    }
    if let Some(stop) = stop.filter(|stop| *stop < end) {
        // A recorded stop is final, also for a clock that stepped back.
        (end, cut, now) = (stop, Some(STOPPED), now.max(stop));
    }
    let complete = now >= end;
    let mut view = View {
        status: IN_PROGRESS.into(),
        complete,
        end,
        current: "COMPLETED".into(),
        phases: Vec::new(),
    };
    for phase in schedule {
        if phase.end <= now.min(end) {
            view.phases.push(phase);
            continue;
        }
        // The first phase that still runs: in progress, or the one that the
        // stop or the timeout interrupted.
        if !complete {
            view.current.clone_from(&phase.kind);
        }
        view.phases.push(course::Phase {
            status: cut.filter(|_| complete).unwrap_or(IN_PROGRESS).into(),
            end: if complete { end } else { phase.end },
            code: String::new(),
            message: String::new(),
            ..phase
        });
        break;
    }
    if complete {
        view.status = cut
            .unwrap_or(if failed { FAILED } else { SUCCEEDED })
            .into();
    }
    view
}

/// The same for a build that read its source from S3, which reports the
/// download as a phase of its own.
pub fn downloaded(mut view: View, start: i64, plan: &Plan) -> View {
    let refused = &plan[0].source_error;
    if !refused.is_empty() {
        view.phases.truncate(1);
        view.status = FAILED.into();
    }
    let phase = ended("DOWNLOAD_SOURCE", start, start, refused);
    view.phases.insert(1, phase);
    view
}

#[cfg(test)]
mod tests {
    use super::*;

    fn plan(phases: [(i64, &str); 4]) -> Plan {
        phases.map(|(seconds, failed)| Phase {
            seconds,
            failed: failed.into(),
            ..Phase::default()
        })
    }

    #[test]
    fn the_clock_decides_what_a_build_shows() {
        let slow = plan([(0, ""), (10, ""), (0, "false"), (5, "")]);
        let at = |stop, now| timeline(1000, &slow, 5, stop, now);
        assert_eq!(natural_end(1000, &slow, 5), 16_000);
        let running = at(None, 0);
        let phases = running.phases.iter().map(|p| (&*p.kind, &*p.status));
        assert_eq!(
            phases.collect::<Vec<_>>(),
            [
                ("SUBMITTED", SUCCEEDED),
                ("INSTALL", SUCCEEDED),
                ("PRE_BUILD", IN_PROGRESS)
            ]
        );
        assert_eq!(
            (&*running.status, &*running.current, running.complete),
            (IN_PROGRESS, "PRE_BUILD", false)
        );
        // A failed BUILD still runs POST_BUILD.
        let done = at(None, 16_000);
        assert_eq!(
            (&*done.status, done.end, done.phases.len()),
            (FAILED, 16_000, 5)
        );
        assert!(
            done.phases[3]
                .message
                .ends_with("false. Reason: exit status 1")
        );
        // The stop stays final when the clock steps back behind it.
        for now in [0, 5000, 90_000] {
            let stopped = at(Some(4000), now);
            assert_eq!((&*stopped.status, stopped.end), (STOPPED, 4000));
            assert_eq!(stopped.phases[2].status, STOPPED);
        }
        let early = plan([(0, ""), (0, "false"), (900, ""), (0, "")]);
        assert_eq!(natural_end(0, &early, 5), 0);
        let long = plan([(0, ""), (0, ""), (900, ""), (0, "")]);
        let late = timeline(0, &long, 5, None, 300_000);
        assert_eq!((&*late.status, late.end), (TIMED_OUT, 300_000));
        let refused = unusable("gone");
        let view = downloaded(timeline(7, &refused, 5, None, 7), 7, &refused);
        assert_eq!((&*view.status, view.phases.len()), (FAILED, 2));
        assert_eq!(view.phases[1].code, "CLIENT_ERROR");
    }
}
