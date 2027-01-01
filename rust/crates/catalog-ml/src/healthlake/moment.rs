//! The time that a FHIR date, dateTime or instant covers.
use time::{Date, Month, util::days_in_year};

#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub enum Precision {
    Year,
    Month,
    Day,
    Minute,
    Second,
}

/// From the first instant up to, but not including, `until`, in nanoseconds
/// since 1970. The end of the year 9999 is in the year 10000.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Moment {
    pub from: i128,
    pub until: i128,
    pub precision: Precision,
    pub zoned: bool,
}

const SECOND: i128 = 1_000_000_000;
const DAY: i128 = 86_400 * SECOND;
const EPOCH: i32 = time::OffsetDateTime::UNIX_EPOCH.to_julian_day();

/// The unread rest of a value.
struct Rest<'a>(&'a [u8]);
impl Rest<'_> {
    fn take(&mut self, literal: u8) -> Option<()> {
        self.0 = self.0.strip_prefix(&[literal])?;
        Some(())
    }
    fn digits(&mut self, count: usize) -> Option<i64> {
        let (digits, rest) = self.0.split_at_checked(count)?;
        self.0 = rest;
        digits.iter().try_fold(0, |sum, digit| {
            digit
                .is_ascii_digit()
                .then(|| sum * 10 + i64::from(digit - b'0'))
        })
    }
    fn within(&mut self, count: usize, low: i64, high: i64) -> Option<i64> {
        self.digits(count)
            .filter(|number| (low..=high).contains(number))
    }
    /// The seconds of an offset. Its bounds are those of the reference, which
    /// takes 24:00 and 00:60 as well.
    fn zone(&mut self) -> Option<i64> {
        if self.take(b'Z').is_some() {
            return Some(0);
        }
        let sign = if self.take(b'+').is_some() {
            1
        } else {
            self.take(b'-')?;
            -1
        };
        let hours = self.within(2, 0, 24)?;
        self.take(b':')?;
        Some(sign * (hours * 60 + self.within(2, 0, 60)?) * 60)
    }
    /// The nanoseconds of a fraction, and the width of its last digit.
    fn fraction(&mut self) -> (i128, i128) {
        let count = match self.0 {
            [b'.', digits @ ..] => digits.iter().take_while(|d| d.is_ascii_digit()).count(),
            _ => 0,
        };
        if count == 0 {
            return (0, SECOND);
        }
        let mut width = SECOND;
        let mut nanos = 0;
        for digit in &self.0[1..=count.min(9)] {
            width /= 10;
            nanos += i128::from(digit - b'0') * width;
        }
        self.0 = &self.0[1 + count..];
        (nanos, width)
    }
}

/// A value without a time zone is taken as UTC.
pub fn moment(text: &str) -> Option<Moment> {
    let mut rest = Rest(text.as_bytes());
    let year = rest.within(4, 1, 9999)? as i32;
    let whole = |first: Date, days: u16, precision| {
        let day = i128::from(first.to_julian_day()) - i128::from(EPOCH);
        Some(Moment {
            from: day * DAY,
            until: (day + i128::from(days)) * DAY,
            precision,
            zoned: false,
        })
    };
    let date = |month, day| Date::from_calendar_date(year, month, day).ok();
    if rest.0.is_empty() {
        return whole(
            date(Month::January, 1)?,
            days_in_year(year),
            Precision::Year,
        );
    }
    rest.take(b'-')?;
    let month = Month::try_from(rest.within(2, 1, 12)? as u8).ok()?;
    if rest.0.is_empty() {
        let days = month.length(year).into();
        return whole(date(month, 1)?, days, Precision::Month);
    }
    rest.take(b'-')?;
    let day = whole(
        date(month, rest.within(2, 1, 31)? as u8)?,
        1,
        Precision::Day,
    )?;
    if rest.0.is_empty() {
        return Some(day);
    }
    rest.take(b'T')?;
    // The reference reads an hour of one digit as well.
    let digits = if rest.0.get(1).is_some_and(u8::is_ascii_digit) {
        2
    } else {
        1
    };
    let hour = rest.within(digits, 0, 23)?;
    rest.take(b':')?;
    let minute = rest.within(2, 0, 59)?;
    let (mut seconds, mut nanos, mut width) = (0, 0, 60 * SECOND);
    let mut precision = Precision::Minute;
    if rest.take(b':').is_some() {
        seconds = rest.within(2, 0, 59)?;
        (nanos, width) = rest.fraction();
        precision = Precision::Second;
    }
    let zoned = !rest.0.is_empty();
    let offset = if zoned { rest.zone()? } else { 0 };
    let clock = (hour * 60 + minute) * 60 + seconds - offset;
    let from = day.from + i128::from(clock) * SECOND + nanos;
    rest.0.is_empty().then_some(Moment {
        from,
        until: from + width,
        precision,
        zoned,
    })
}

impl Moment {
    /// Whether it may stand in a dateTime element, whose time needs seconds
    /// and a time zone. Search values may leave them out.
    pub fn stored(&self) -> bool {
        self.precision <= Precision::Day || self.precision == Precision::Second && self.zoned
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_value_covers_its_precision() {
        let covers = |text| moment(text).map(|m| (m.from, m.until - m.from));
        let start = |text| moment(text).unwrap().from;
        assert_eq!(covers("1970"), Some((0, 365 * DAY)));
        assert_eq!(covers("1972-02"), Some((start("1972-02-01"), 29 * DAY)));
        assert_eq!(covers("9999").unwrap().1, 365 * DAY);
        assert_eq!(
            covers("1970-01-01T01:00"),
            Some((3600 * SECOND, 60 * SECOND))
        );
        for (text, from, width) in [
            ("1970-01-01T00:00:01Z", SECOND, SECOND),
            (
                "1970-01-01T0:00:01.5-00:00",
                SECOND + SECOND / 2,
                SECOND / 10,
            ),
            ("1970-01-01T09:00:00.0000000019+09:00", 1, 1),
        ] {
            assert_eq!(covers(text), Some((from, width)), "{text}");
        }
        for refused in [
            "",
            "0000",
            "70",
            "1970-1",
            "1970-13",
            "1970-02-29",
            "1970-01-01T",
            "1970-01-01T24:00",
            "1970-01-01T00:00:00.Z",
            "1970-01-01T00:00:00,5Z",
            "1970-01-01T00:00:00+25:00",
            "1970-01-01T00:00:60Z",
            "1970-01-01 ",
            "1970-01-01T00:00:00Zx",
        ] {
            assert_eq!(moment(refused), None, "{refused}");
        }
    }
}
