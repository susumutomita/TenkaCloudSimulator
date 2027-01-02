//! A zone of the tz database, read from its TZif file (RFC 9636). Times are in
//! seconds since 1970, and offsets in seconds east of UTC.
use alloc::vec::Vec;

const DAY: i64 = 86_400;

/// The days from 1970-01-01 to a date of the Gregorian calendar. The month may
/// be 13 and the day after the end of its month.
pub fn days(year: i64, month: i64, day: i64) -> i64 {
    let year = year + (month - 3).div_euclid(12);
    let era = year.div_euclid(400);
    let of_era = year - era * 400;
    let of_year = (153 * (month - 3).rem_euclid(12) + 2) / 5 + day - 1;
    era * 146_097 + of_era * 365 + of_era / 4 - of_era / 100 + of_year - 719_468
}

/// The year, month and day of a number of days since 1970-01-01.
pub fn date(days: i64) -> (i64, i64, i64) {
    let z = days + 719_468;
    let era = z.div_euclid(146_097);
    let of_era = z - era * 146_097;
    let year = (of_era - of_era / 1460 + of_era / 36_524 - of_era / 146_096) / 365;
    let of_year = of_era - (365 * year + year / 4 - year / 100);
    let shifted = (5 * of_year + 2) / 153;
    let month = (shifted + 2) % 12 + 1;
    let day = of_year - (153 * shifted + 2) / 5 + 1;
    (year + era * 400 + i64::from(month <= 2), month, day)
}

/// The day of the week of a number of days since 1970-01-01. Sunday is 0.
pub fn weekday(days: i64) -> i64 {
    (days + 4).rem_euclid(7)
}

/// When the clock changes each year, such as M3.2.0/2: a time on the nth day of
/// a weekday in a month. The fifth one is the last.
#[derive(Debug, Clone, Copy)]
struct Change {
    month: i64,
    week: i64,
    weekday: i64,
    time: i64,
}

impl Change {
    fn read(text: &str) -> Option<Self> {
        let (day, time) = text.split_once('/').unwrap_or((text, "2"));
        let mut parts = day.strip_prefix('M')?.split('.').map(str::parse);
        let mut next = || parts.next()?.ok();
        let found = Self {
            month: next()?,
            week: next()?,
            weekday: next()?,
            time: span(time)?.0,
        };
        (time.len() == span(time)?.1).then_some(found)
    }
    /// The time in a year by a clock with this offset.
    fn in_year(&self, year: i64, offset: i64) -> i64 {
        let first = days(year, self.month, 1);
        let end = days(year, self.month + 1, 1);
        let mut day = first + (self.weekday - weekday(first)).rem_euclid(7) + 7 * (self.week - 1);
        while day >= end {
            day -= 7;
        }
        day * DAY + self.time - offset
    }
}

/// Reads hh[:mm[:ss]] with a sign, and returns the seconds and the length.
fn span(text: &str) -> Option<(i64, usize)> {
    let end = text
        .find(|c: char| !matches!(c, '0'..='9' | '+' | '-' | ':'))
        .unwrap_or(text.len());
    let (negative, digits) = match text[..end].strip_prefix('-') {
        Some(rest) => (true, rest),
        None => (false, text[..end].trim_start_matches('+')),
    };
    let mut seconds = 0;
    for (part, unit) in digits.split(':').zip([3600, 60, 1]) {
        seconds += part.parse::<i64>().ok()? * unit;
    }
    Some((if negative { -seconds } else { seconds }, end))
}

/// The time after the last transition of the file: one offset for good, or two
/// that take turns every year.
#[derive(Debug, Clone, Copy)]
struct Rule {
    standard: i64,
    summer: Option<(i64, Change, Change)>,
}

impl Rule {
    /// Reads a TZ text such as CET-1CEST,M3.5.0,M10.5.0/3. Its numbers are
    /// seconds west of UTC.
    fn read(text: &str) -> Option<Self> {
        let (names, changes) = match text.split_once(',') {
            Some((names, changes)) => (names, Some(changes.split_once(',')?)),
            None => (text, None),
        };
        let (standard, rest) = Self::clock(names)?;
        let Some((begin, end)) = changes else {
            let one = Self {
                standard,
                summer: None,
            };
            return rest.is_empty().then_some(one);
        };
        let (summer, rest) = Self::clock(rest).or_else(|| {
            // Without an offset, summer time is one hour ahead.
            let named = !rest.is_empty() && Self::name(rest)?.is_empty();
            named.then_some((standard + 3600, ""))
        })?;
        rest.is_empty().then_some(())?;
        Some(Self {
            standard,
            summer: Some((summer, Change::read(begin)?, Change::read(end)?)),
        })
    }
    /// What follows the name of a clock, which may stand in angle brackets.
    fn name(text: &str) -> Option<&str> {
        match text.strip_prefix('<') {
            Some(rest) => Some(rest.split_once('>')?.1),
            None => Some(text.trim_start_matches(|c: char| c.is_ascii_alphabetic())),
        }
    }
    fn clock(text: &str) -> Option<(i64, &str)> {
        let rest = Self::name(text)?;
        let (west, length) = span(rest)?;
        Some((-west, &rest[length..]))
    }
    fn next_transition(&self, at: i64) -> Option<i64> {
        let (summer, begin, end) = self.summer.as_ref()?;
        let year = date(at.div_euclid(DAY)).0;
        (year - 1..=year + 1)
            .flat_map(|year| {
                [
                    begin.in_year(year, self.standard),
                    end.in_year(year, *summer),
                ]
            })
            .filter(|&transition| transition > at)
            .min()
    }

    fn offset(&self, at: i64) -> i64 {
        let Some((summer, begin, end)) = &self.summer else {
            return self.standard;
        };
        let year = date(at.div_euclid(DAY)).0;
        let begin = begin.in_year(year, self.standard);
        let end = end.in_year(year, *summer);
        let is_summer = if begin < end {
            (begin..end).contains(&at)
        } else {
            !(end..begin).contains(&at)
        };
        if is_summer { *summer } else { self.standard }
    }
}

#[derive(Debug, Clone)]
pub struct Zone {
    first: i64,
    /// The times at which the offset changes, with the new one.
    changes: Vec<(i64, i64)>,
    rule: Option<Rule>,
}

const HEADER: usize = 44;

fn number(data: &[u8]) -> Option<i64> {
    let mut value = if *data.first()? < 128 { 0 } else { -1 };
    for byte in data {
        value = value << 8 | i64::from(*byte);
    }
    Some(value)
}

/// The sizes in a header: marks of UTC, marks of standard time, leap seconds,
/// transitions, clocks and letters of names.
fn sizes(header: &[u8]) -> Option<[usize; 6]> {
    if !header.starts_with(b"TZif") {
        return None;
    }
    let mut out = [0; 6];
    for (size, raw) in out.iter_mut().zip(header.get(20..HEADER)?.chunks(4)) {
        *size = usize::try_from(number(raw)?).ok()?;
    }
    Some(out)
}

impl Zone {
    pub const UTC: Self = Self {
        first: 0,
        changes: Vec::new(),
        rule: None,
    };

    /// None for a file that does not have the 64-bit times of version 2.
    pub fn read(file: &[u8]) -> Option<Self> {
        let [utc, standard, leaps, times, clocks, letters] = sizes(file)?;
        let old = times * 5 + clocks * 6 + letters + leaps * 8 + standard + utc;
        let file = file.get(HEADER + old..)?;
        let [utc, standard, leaps, times, clocks, letters] = sizes(file)?;
        let (at, rest) = file[HEADER..].split_at_checked(times * 8)?;
        let (which, rest) = rest.split_at_checked(times)?;
        let (kinds, rest) = rest.split_at_checked(clocks * 6)?;
        let offset = |clock: usize| number(kinds.get(clock * 6..clock * 6 + 4)?);
        let rule = rest.get(letters + leaps * 12 + standard + utc..)?;
        let rule = core::str::from_utf8(rule).ok()?.trim_matches('\n');
        Some(Self {
            first: offset(0)?,
            changes: at
                .chunks(8)
                .zip(which)
                .map(|(at, clock)| Some((number(at)?, offset((*clock).into())?)))
                .collect::<Option<_>>()?,
            rule: match rule {
                "" => None,
                text => Some(Rule::read(text)?),
            },
        })
    }

    pub fn offset(&self, at: i64) -> i64 {
        let past = self.changes.partition_point(|(from, _)| *from <= at);
        match &self.rule {
            Some(rule) if past == self.changes.len() => rule.offset(at),
            _ if past == 0 => self.first,
            _ => self.changes[past - 1].1,
        }
    }

    /// The first offset transition strictly after an instant. The recorded
    /// TZif transitions take precedence over the recurring rule.
    pub(super) fn next_transition(&self, at: i64) -> Option<i64> {
        let next = self.changes.partition_point(|(from, _)| *from <= at);
        self.changes
            .get(next)
            .map(|(from, _)| *from)
            .or_else(|| self.rule.as_ref()?.next_transition(at))
    }

    /// The time at which the clocks of the zone show the given one. Where none
    /// or two are right, it is right for one of the two offsets.
    pub fn instant(&self, shown: i64) -> i64 {
        shown - self.offset(shown - self.offset(shown))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn recorded_transitions_take_precedence_over_the_recurring_rule() {
        let first = days(2026, 4, 4) * DAY + 14 * 3600;
        let second = days(2026, 9, 26) * DAY + 14 * 3600;
        let zone = Zone {
            first: 49_500,
            changes: alloc::vec![(first, 45_900), (second, 49_500)],
            rule: Rule::read("<+1245>-12:45<+1345>,M9.5.0/2:45,M4.1.0/3:45"),
        };
        assert_eq!(zone.next_transition(first - 1), Some(first));
        assert_eq!(zone.next_transition(first), Some(second));
        assert!(
            zone.next_transition(second)
                .is_some_and(|next| next > second)
        );
        assert_eq!(Zone::UTC.next_transition(first), None);
    }
}
