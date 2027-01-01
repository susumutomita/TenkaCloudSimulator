//! A pull without messages waits on the thread of its caller. It holds the state
//! only while it looks, so that a publisher can commit in between.
use super::*;

const WINDOW: Duration = Duration::from_secs(10);
const STEP: Duration = Duration::from_millis(50);
const SHORTEST: i64 = 10;
/// The pulls that wait at once in this process. One more answers at once.
const SEATS: usize = 32;
static WAITING: AtomicUsize = AtomicUsize::new(0);

struct Seat;
impl Seat {
    fn take() -> Option<Self> {
        // A seat gives its place back when it is dropped, also the one too many.
        let seat = Self;
        (WAITING.fetch_add(1, Ordering::AcqRel) < SEATS).then_some(seat)
    }
}
impl Drop for Seat {
    fn drop(&mut self) {
        WAITING.fetch_sub(1, Ordering::AcqRel);
    }
}

pub(super) fn pull(
    call: &Call<'_>,
    q: &rest::Checked<'_>,
    gone: &dyn Fn() -> bool,
) -> Result<Value> {
    const REQUEST: Fields = &[
        ("maxMessages", Kind::Int64),
        ("returnImmediately", Kind::Flag),
    ];
    const WHY: &str = "a pull has maxMessages and returnImmediately.";
    let given = decode(q.body, "PullRequest", WHY, REQUEST)?;
    let most = given.get("maxMessages").and_then(Value::as_u64);
    let most = most
        .filter(|n| *n > 0)
        .ok_or_else(|| wrong("PullRequest.maxMessages must be a positive number."))?;
    let most = most.min(rules::MOST_MESSAGES as u64) as usize;
    let waits = given.get("returnImmediately") != Some(&Value::Bool(true));
    let seat = if waits { Seat::take() } else { None };
    let start = call.host.elapsed();
    let id = q.ids.first().map_or("", String::as_str);
    loop {
        let (received, soon, seen) = State::transact(call, |state| {
            let (received, soon) = state.lease(call.host, id, most)?;
            Ok((received, soon, state.tx.total_changes()))
        })?;
        if !received.is_empty() {
            return Ok(json!({"receivedMessages": received}));
        }
        // Another look is of use only after a write, or when a deadline or a wait ends.
        let mut look = false;
        while !look {
            let left = WINDOW.saturating_sub(call.host.elapsed().saturating_sub(start));
            if seat.is_none() || left.is_zero() || gone() {
                return Ok(json!({}));
            }
            let due = soon.map(|at| (at - call.host.unix_millis()).max(SHORTEST));
            let due = due.map_or(STEP, |due| Duration::from_millis(due as u64));
            call.host.blocking_sleep(due.min(STEP).min(left))?;
            let db = call.db.lock().map_err(|_| "the state is not available")?;
            look =
                db.total_changes() != seen || soon.is_some_and(|at| at <= call.host.unix_millis());
        }
    }
}
