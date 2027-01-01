//! Schedules in the unix-cron format:
//! https://docs.cloud.google.com/scheduler/docs/configuring/cron-job-schedules
use super::zone::{Zone, date, days, weekday};
use alloc::vec::Vec;

pub const MAX_SCHEDULE: usize = 500;
const DAY: i64 = 86_400;
/// The longest time between two runs in milliseconds: a schedule for February 29
/// waits eight years around 2100.
const LONGEST_GAP: i64 = 9 * 366 * DAY * 1000;

const MONTHS: &[&str] = &[
    "JAN", "FEB", "MAR", "APR", "MAY", "JUN", "JUL", "AUG", "SEP", "OCT", "NOV", "DEC",
];
const WEEKDAYS: &[&str] = &["SUN", "MON", "TUE", "WED", "THU", "FRI", "SAT"];

/// A field of a schedule: its name, its first and last value, and the names of
/// the values from the first on.
#[derive(Debug, PartialEq, Eq)]
pub struct Field {
    pub name: &'static str,
    pub first: u32,
    pub last: u32,
    names: &'static [&'static str],
}
const fn field(name: &'static str, first: u32, last: u32, names: &'static [&'static str]) -> Field {
    Field {
        name,
        first,
        last,
        names,
    }
}
static FIELDS: [Field; 5] = [
    field("minute", 0, 59, &[]),
    field("hour", 0, 23, &[]),
    field("day of the month", 1, 31, &[]),
    field("month", 1, 12, MONTHS),
    field("day of the week", 0, 7, WEEKDAYS),
];

fn digits(text: &str) -> Option<u32> {
    let short = (1..=2).contains(&text.len()) && text.bytes().all(|b| b.is_ascii_digit());
    short.then(|| text.parse().ok())?
}

impl Field {
    fn value(&self, text: &str) -> Option<u32> {
        if let Some(at) = self.names.iter().position(|name| *name == text) {
            return Some(self.first + at as u32);
        }
        digits(text).filter(|n| (self.first..=self.last).contains(n))
    }

    /// A bit for each value that a text names.
    fn bits(&self, text: &str) -> Option<u64> {
        let mut bits = 0;
        for part in text.split(',') {
            let (span, step) = match part.split_once('/') {
                Some((span, step)) => (span, Some(step)),
                None => (part, None),
            };
            let (low, high) = match span.split_once('-') {
                Some((from, to)) => (self.value(from)?, self.value(to)?),
                // Seven would repeat Sunday, a step away from Saturday.
                None if span == "*" && self.last == 7 => (0, 6),
                None if span == "*" => (self.first, self.last),
                None => (self.value(span)?, self.value(span)?),
            };
            let is_range = span == "*" || span.contains('-');
            if is_range && low >= high {
                return None;
            }
            let step = match step {
                Some(text) => digits(text).filter(|n| is_range && (1..=self.last).contains(n))?,
                None => 1,
            };
            for n in (low..=high).step_by(step as usize) {
                bits |= 1 << n;
            }
        }
        Some(bits)
    }
}

#[derive(Debug, PartialEq, Eq)]
pub enum Wrong<'a> {
    Long,
    Fields,
    Value(&'a str, &'static Field),
}

/// A set of bits for each field.
#[derive(Debug, Clone)]
pub struct Schedule {
    minutes: u64,
    hours: u64,
    days: u64,
    months: u64,
    weekdays: u64,
    any_day: bool,
    any_weekday: bool,
}

impl Schedule {
    pub fn read(text: &str) -> Result<Self, Wrong<'_>> {
        if text.len() > MAX_SCHEDULE {
            return Err(Wrong::Long);
        }
        let parts: Vec<&str> = text.split_whitespace().collect();
        if parts.len() != FIELDS.len() {
            return Err(Wrong::Fields);
        }
        let mut bits = [0; 5];
        for ((bits, part), field) in bits.iter_mut().zip(&parts).zip(&FIELDS) {
            *bits = field.bits(part).ok_or(Wrong::Value(part, field))?;
        }
        let [minutes, hours, days, months, weekdays] = bits;
        Ok(Self {
            minutes,
            hours,
            days,
            months,
            weekdays: weekdays | weekdays >> 7, // 7 is Sunday as well.
            any_day: parts[2] == "*",
            any_weekday: parts[4] == "*",
        })
    }

    /// Joins the two fields of days: each restricts, and a day that one of two
    /// restricted fields names is enough.
    fn is_on(&self, day: i64, weekday: i64) -> bool {
        let (day, weekday) = (has(self.days, day), has(self.weekdays, weekday));
        if self.any_day || self.any_weekday {
            day && weekday
        } else {
            day || weekday
        }
    }
}

fn has(bits: u64, n: i64) -> bool {
    bits & (1 << n) != 0
}

#[derive(Debug, Clone)]
pub struct Cron {
    pub schedule: Schedule,
    pub zone: Zone,
}

impl Cron {
    /// The first time after a time, both in milliseconds, at which the clocks of
    /// the zone match, or an error with the end of the search. A time that
    /// daylight saving skips does not come, and one that it repeats comes twice.
    pub fn next(&self, after: i64) -> Result<i64, i64> {
        let s = &self.schedule;
        let end = after + LONGEST_GAP;
        let mut t = (after.div_euclid(60_000) + 1) * 60;
        while t * 1000 < end {
            let shown = t + self.zone.offset(t);
            let today = shown.div_euclid(DAY);
            let (year, month, day) = date(today);
            let minute = shown.rem_euclid(3600) / 60;
            let midnight = |days: i64| self.zone.instant(days * DAY);
            let skip = if !has(s.months, month) {
                midnight(days(year, month + 1, 1))
            } else if !s.is_on(day, weekday(today)) {
                midnight(today + 1)
            } else if !has(s.hours, shown.rem_euclid(DAY) / 3600) {
                t + (60 - minute) * 60
            } else if !has(s.minutes, minute) {
                t + 60
            } else {
                return Ok(t * 1000);
            };
            // Calendar jumps are valid only while the offset is constant.
            // At a transition, inspect the first UTC minute at or after the
            // transition: a wall-clock minute may occur again within this jump.
            let skip = if skip > t { skip } else { t + 60 };
            t = self.zone.next_transition(t).map_or(skip, |transition| {
                let first_minute =
                    (transition.div_euclid(60) + i64::from(transition.rem_euclid(60) != 0)) * 60;
                skip.min(first_minute)
            });
        }
        Err(end)
    }

    /// The same where the end of the search will do for a schedule that never
    /// comes.
    pub fn next_or_end(&self, after: i64) -> i64 {
        self.next(after).unwrap_or_else(|end| end)
    }
}
