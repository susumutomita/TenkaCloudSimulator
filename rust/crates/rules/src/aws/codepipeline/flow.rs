//! How an execution moves through its stages.
use alloc::vec::Vec;

/// What an execution inside a stage does next.
#[derive(Debug, PartialEq, Eq)]
pub enum Step {
    /// An action is still in progress.
    Wait,
    /// The stage and the execution end with this status.
    End(&'static str),
    /// The stage runs its failed or all its actions once more.
    Retry,
    /// Start the declared actions at these places.
    Run(Vec<usize>),
    /// The stage succeeded, and the execution waits before the next one.
    Leave,
}

/// The stage of an execution as it is now.
pub struct Stage<'a> {
    /// What a request decided: nothing, `stop` or `cancel`.
    pub ending: &'a str,
    /// The names and the statuses of the actions that ran.
    pub ran: &'a [(&'a str, &'a str)],
    /// The names and run orders of the declared actions, in their start order.
    pub declared: &'a [(&'a str, i64)],
    /// The stage has a retry that this execution did not use yet.
    pub retry: bool,
    pub last: bool,
}

pub fn step(stage: &Stage<'_>) -> Step {
    if stage.ran.iter().any(|(_, status)| *status == "InProgress") {
        return Step::Wait;
    }
    match stage.ending {
        "stop" => return Step::End("Stopped"),
        "cancel" => return Step::End("Cancelled"),
        _ => {}
    }
    if stage.ran.iter().any(|(_, status)| *status != "Succeeded") {
        return if stage.retry {
            Step::Retry
        } else {
            Step::End("Failed")
        };
    }
    let mut open = stage
        .declared
        .iter()
        .enumerate()
        .filter(|(_, (name, _))| stage.ran.iter().all(|(ran, _)| ran != name))
        .peekable();
    match open.peek() {
        Some(&(_, &(_, order))) => Step::Run(
            open.take_while(|(_, (_, other))| *other == order)
                .map(|(place, _)| place)
                .collect(),
        ),
        None if stage.last => Step::End("Succeeded"),
        None => Step::Leave,
    }
}

/// The executions that a more recent one overtakes in front of a stage, and
/// the one that enters the stage when it is free.
pub fn queue<T>(superseded: bool, waiting: &[T]) -> (&[T], Option<&T>) {
    match waiting {
        [older @ .., newest] if superseded => (older, Some(newest)),
        _ => (&[], waiting.first()),
    }
}

#[test]
fn a_stage_moves_by_run_order() {
    let declared = [("a", 1), ("b", 1), ("c", 2)];
    let next = |ending, ran: &[(&str, &str)], retry| {
        step(&Stage {
            ending,
            ran,
            declared: &declared,
            retry,
            last: false,
        })
    };
    assert_eq!(next("", &[], false), Step::Run([0, 1].into()));
    let (one, two) = (("a", "Succeeded"), ("b", "InProgress"));
    assert_eq!(next("stop", &[one, two], false), Step::Wait);
    assert_eq!(next("stop", &[one], false), Step::End("Stopped"));
    // A retry of the failed actions leaves those that succeeded in place.
    assert_eq!(next("", &[one], false), Step::Run([1].into()));
    let failed = [one, ("b", "Failed")];
    assert_eq!(next("", &failed, true), Step::Retry);
    assert_eq!(next("", &failed, false), Step::End("Failed"));
    let done = [one, ("b", "Succeeded"), ("c", "Succeeded")];
    assert_eq!(next("", &done, true), Step::Leave);
    assert_eq!(queue(true, &[1, 2, 3]), (&[1, 2][..], Some(&3)));
    assert_eq!(queue(false, &[1, 2, 3]), (&[][..], Some(&1)));
}
