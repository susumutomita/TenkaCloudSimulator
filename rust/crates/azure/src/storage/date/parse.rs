//! Servers accept three formats of a date, names in any letter case, any weekday
//! of the right form, and fractions of a second.
use super::{DAYS, MONTHS};
use time::{Date, Month};

/// Seconds since 1970, without a fraction.
pub(crate) fn parse(text: &str) -> Option<i64> {
    let text = text.as_bytes();
    usual(Scan(text))
        .or_else(|| dashed(Scan(text)))
        .or_else(|| plain(Scan(text)))
}

/// Mon, 02 Jan 2006 15:04:05 GMT
fn usual(mut s: Scan<'_>) -> Option<i64> {
    s.name(DAYS.map(|d| &d[..3]))?;
    s.skip(", ")?;
    let day = s.digits(2)?;
    s.skip(" ")?;
    let month = s.name(MONTHS)?;
    s.skip(" ")?;
    let year = s.digits(4)?;
    s.skip(" ")?;
    let clock = s.clock()?;
    s.skip(" GMT")?;
    s.end(year, month, day, clock)
}

/// Monday, 02-Jan-06 15:04:05 MST
fn dashed(mut s: Scan<'_>) -> Option<i64> {
    s.name(DAYS)?;
    s.skip(", ")?;
    let day = s.digits(2)?;
    s.skip("-")?;
    let month = s.name(MONTHS)?;
    s.skip("-")?;
    let year = s.digits(2)?;
    s.skip(" ")?;
    let clock = s.clock()?;
    s.skip(" ")?;
    s.zone()?;
    s.end(
        year + if year >= 69 { 1900 } else { 2000 },
        month,
        day,
        clock,
    )
}

/// Mon Jan _2 15:04:05 2006
fn plain(mut s: Scan<'_>) -> Option<i64> {
    s.name(DAYS.map(|d| &d[..3]))?;
    s.skip(" ")?;
    let month = s.name(MONTHS)?;
    s.skip(" ")?;
    let day = s.short()?;
    s.skip(" ")?;
    let clock = s.clock()?;
    s.skip(" ")?;
    let year = s.digits(4)?;
    s.end(year, month, day, clock)
}

#[derive(Clone, Copy)]
struct Scan<'a>(&'a [u8]);

impl Scan<'_> {
    /// One space stands for one or more.
    fn skip(&mut self, text: &str) -> Option<()> {
        for want in text.bytes() {
            self.0 = self.0.strip_prefix(&[want])?;
            if want == b' ' {
                let spaces = self.0.iter().take_while(|b| **b == b' ').count();
                self.0 = &self.0[spaces..];
            }
        }
        Some(())
    }
    /// The position of a name, from 1.
    fn name<const N: usize>(&mut self, names: [&str; N]) -> Option<u8> {
        let found = names.iter().position(|name| {
            self.0
                .get(..name.len())
                .is_some_and(|word| word.eq_ignore_ascii_case(name.as_bytes()))
        })?;
        self.0 = &self.0[names[found].len()..];
        Some(found as u8 + 1)
    }
    fn digits(&mut self, count: usize) -> Option<i32> {
        let (word, rest) = self.0.split_at_checked(count)?;
        if !word.iter().all(u8::is_ascii_digit) {
            return None;
        }
        self.0 = rest;
        Some(word.iter().fold(0, |n, d| n * 10 + i32::from(d - b'0')))
    }
    fn short(&mut self) -> Option<i32> {
        self.digits(2).or_else(|| self.digits(1))
    }
    fn clock(&mut self) -> Option<(u8, u8, u8)> {
        let hour = self.short()?;
        self.skip(":")?;
        let minute = self.digits(2)?;
        self.skip(":")?;
        let second = self.digits(2)?;
        if let [b'.' | b',', rest @ ..] = self.0
            && rest.first().is_some_and(u8::is_ascii_digit)
        {
            let end = rest.iter().take_while(|b| b.is_ascii_digit()).count();
            self.0 = &rest[end..];
        }
        Some((hour as u8, minute as u8, second as u8))
    }
    /// The name of a zone. Only its form counts: the time is taken as UTC.
    fn zone(&mut self) -> Option<()> {
        let text = self.0;
        let offset = |s: &[u8]| -> usize {
            let Some(rest) = s.strip_prefix(b"+").or(s.strip_prefix(b"-")) else {
                return 0;
            };
            let digits = rest.iter().take_while(|b| b.is_ascii_digit()).count();
            let hours = rest[..digits]
                .iter()
                .fold(0u32, |n, d| (n * 10 + u32::from(d - b'0')).min(99));
            if digits == 0 || hours > 23 {
                0
            } else {
                digits + 1
            }
        };
        let upper = text.iter().take_while(|b| b.is_ascii_uppercase()).count();
        let length = if text.starts_with(b"UTC") {
            3
        } else if text.starts_with(b"ChST") || text.starts_with(b"MeST") {
            4
        } else if let Some(rest) = text.strip_prefix(b"GMT") {
            3 + offset(rest)
        } else if text.len() >= 3 && offset(text) > 0 {
            offset(text)
        } else if upper == 3
            || upper == 4 && (text[3] == b'T' || text.starts_with(b"WITA"))
            || upper == 5 && text[4] == b'T'
        {
            upper
        } else {
            return None;
        };
        self.0 = &text[length..];
        Some(())
    }
    fn end(self, year: i32, month: u8, day: i32, clock: (u8, u8, u8)) -> Option<i64> {
        if !self.0.is_empty() {
            return None;
        }
        let date = Date::from_calendar_date(year, Month::try_from(month).ok()?, day as u8).ok()?;
        let (hour, minute, second) = clock;
        Some(
            date.with_hms(hour, minute, second)
                .ok()?
                .assume_utc()
                .unix_timestamp(),
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn the_three_formats_give_one_time() {
        let want = Some(784111777);
        for text in [
            "Sun, 06 Nov 1994 08:49:37 GMT",
            "mon, 06 NOV 1994 8:49:37.5 GMT",
            "Sunday, 06-Nov-94 08:49:37 GMT",
            "Sunday, 06-Nov-94 08:49:37 EST",
            "Sun Nov  6 08:49:37 1994",
        ] {
            assert_eq!(parse(text), want, "{text}");
        }
        assert_eq!(
            super::super::format(784111777).unwrap(),
            "Sun, 06 Nov 1994 08:49:37 GMT"
        );
        for text in [
            "",
            "Sun, 6 Nov 1994 08:49:37 GMT",
            "Sun, 31 Feb 1994 08:49:37 GMT",
            "Sun, 06 Nov 1994 08:49:37 UTC",
            "Sun, 06 Nov 1994 24:49:37 GMT",
            "Sunday, 06-Nov-94 08:49:37 gmt",
            "Sun, 06 Nov 1994 08:49:37 GMT ",
        ] {
            assert_eq!(parse(text), None, "{text}");
        }
    }
}
