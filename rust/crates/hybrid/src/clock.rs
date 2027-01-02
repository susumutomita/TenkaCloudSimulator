//! Time and the end of work. Every call to the AWS Emulator takes a `Ctx`, so
//! nothing that the emulator does not answer can hold a request for ever.
use std::{fmt, time::Duration};
use time::{OffsetDateTime, format_description::BorrowedFormatItem, macros::format_description};
use tokio::{sync::watch, time::Instant};

/// The time of day, which signatures and the sessions of roles need.
pub fn now() -> OffsetDateTime {
    OffsetDateTime::now_utc()
}

const STAMP: &[BorrowedFormatItem<'_>] =
    format_description!("[year][month][day]T[hour][minute][second]Z");

/// The time in the form of the header X-Amz-Date.
pub fn stamp(at: OffsetDateTime) -> String {
    at.format(STAMP).expect("a time of this century")
}

pub fn parse_stamp(text: &str) -> Option<OffsetDateTime> {
    let at = time::PrimitiveDateTime::parse(text, STAMP).ok()?;
    (text.len() == 16).then(|| at.assume_utc())
}

/// How long work may take, and who can end it earlier. A derived one never lasts
/// longer than the one it comes from.
#[derive(Clone, Debug)]
pub struct Ctx {
    until: Instant,
    stops: Vec<watch::Receiver<bool>>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Ended {
    Late,
    Stopped,
}

impl fmt::Display for Ended {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(match self {
            Self::Late => "the time for it is over",
            Self::Stopped => "its caller stopped it",
        })
    }
}

impl std::error::Error for Ended {}

impl Ctx {
    pub fn lasting(limit: Duration) -> Self {
        Self {
            until: Instant::now() + limit,
            stops: Vec::new(),
        }
    }

    /// Work that ends only when somebody stops it.
    pub fn until_stopped(stop: watch::Receiver<bool>) -> Self {
        Self::lasting(Duration::from_secs(100 * 365 * 86400)).stopped_by(stop)
    }

    #[must_use]
    pub fn within(&self, limit: Duration) -> Self {
        self.before(Instant::now() + limit)
    }

    #[must_use]
    pub fn before(&self, end: Instant) -> Self {
        Self {
            until: self.until.min(end),
            stops: self.stops.clone(),
        }
    }

    /// The same, but not after this time of day, such as the end of a session.
    #[must_use]
    pub fn before_time(&self, end: OffsetDateTime) -> Self {
        self.within(Duration::try_from(end - now()).unwrap_or_default())
    }

    #[must_use]
    pub fn stopped_by(&self, stop: watch::Receiver<bool>) -> Self {
        let mut changed = self.clone();
        changed.stops.push(stop);
        changed
    }

    pub fn until(&self) -> Instant {
        self.until
    }

    pub fn left(&self) -> Duration {
        self.until.saturating_duration_since(Instant::now())
    }

    pub fn check(&self) -> Result<(), Ended> {
        if self.stops.iter().any(|stop| *stop.borrow()) {
            Err(Ended::Stopped)
        } else if self.left().is_zero() {
            Err(Ended::Late)
        } else {
            Ok(())
        }
    }

    pub fn ended(&self) -> bool {
        self.check().is_err()
    }

    /// Returns when the work has to end. A stop whose owner is gone never comes.
    pub async fn end(&self) -> Ended {
        let mut stops: tokio::task::JoinSet<()> = tokio::task::JoinSet::new();
        for stop in &self.stops {
            let mut stop = stop.clone();
            stops.spawn(async move {
                if stop.wait_for(|stopped| *stopped).await.is_err() {
                    std::future::pending::<()>().await;
                }
            });
        }
        tokio::select! {
            () = tokio::time::sleep_until(self.until) => Ended::Late,
            Some(_) = stops.join_next(), if !stops.is_empty() => Ended::Stopped,
        }
    }

    /// Waits in a thread that may block. It fails if the work has to end first.
    pub fn pause(&self, limit: Duration) -> Result<(), Ended> {
        let end = Instant::now() + limit;
        loop {
            self.check()?;
            let left = end.saturating_duration_since(Instant::now());
            if left.is_zero() {
                return Ok(());
            }
            sleep(left.min(self.left()).min(TICK));
        }
    }
}

/// How late a wait of a thread can notice a stop.
pub(crate) const TICK: Duration = Duration::from_millis(50);

#[expect(
    clippy::disallowed_methods,
    reason = "a wait of a native blocking thread"
)]
fn sleep(limit: Duration) {
    std::thread::sleep(limit);
}

#[test]
fn a_derived_end_is_never_later_and_a_stop_wins() {
    assert_eq!(stamp(OffsetDateTime::UNIX_EPOCH), "19700101T000000Z");
    assert_eq!(
        parse_stamp("19700101T000000Z"),
        Some(OffsetDateTime::UNIX_EPOCH)
    );
    assert!(parse_stamp("1970-01-01").is_none());
    let (stop, stopped) = watch::channel(false);
    let all = Ctx::lasting(Duration::from_secs(5)).stopped_by(stopped);
    assert!(all.within(Duration::from_secs(60)).left() <= Duration::from_secs(5));
    assert_eq!(all.within(Duration::ZERO).check(), Err(Ended::Late));
    assert_eq!(all.pause(Duration::from_millis(1)), Ok(()));
    stop.send_replace(true);
    assert_eq!(all.check(), Err(Ended::Stopped));
}
