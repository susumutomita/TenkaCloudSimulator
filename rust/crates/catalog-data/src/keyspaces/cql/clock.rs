//! Dates and times in the constants of a statement. An hour may have one
//! digit, and a second may have a fraction that is cut after nanoseconds.
use time::{Date, Month};

const SECOND: i128 = 1_000_000_000;

/// The start of a text that has the next part of a layout.
struct Rest<'t>(&'t str);
impl<'t> Rest<'t> {
    fn sign(&mut self, sign: char) -> Option<()> {
        self.0 = self.0.strip_prefix(sign)?;
        Some(())
    }
    /// A space of the layout stands for any number of them.
    fn space(&mut self) -> Option<()> {
        if !self.0.is_empty() {
            self.sign(' ')?;
        }
        self.0 = self.0.trim_start_matches(' ');
        Some(())
    }
    fn digits(&mut self, count: usize) -> Option<u32> {
        let (digits, rest) = self.0.split_at_checked(count)?;
        if !digits.bytes().all(|digit| digit.is_ascii_digit()) {
            return None;
        }
        self.0 = rest;
        digits.parse().ok()
    }
    fn date(&mut self) -> Option<Date> {
        let year = self.digits(4)?;
        self.sign('-')?;
        let month = self.digits(2)?;
        self.sign('-')?;
        let day = self.digits(2)?;
        let month = Month::try_from(u8::try_from(month).ok()?).ok()?;
        Date::from_calendar_date(year as i32, month, u8::try_from(day).ok()?).ok()
    }
    /// Nanoseconds since midnight, without a fraction of a second.
    fn clock(&mut self, seconds: bool) -> Option<i128> {
        let hour = self.digits(2).or_else(|| self.digits(1))?;
        self.sign(':')?;
        let minute = self.digits(2)?;
        let mut second = 0;
        if seconds {
            self.sign(':')?;
            second = self.digits(2)?;
        }
        if hour > 23 || minute > 59 || second > 59 {
            return None;
        }
        Some(i128::from((hour * 60 + minute) * 60 + second) * SECOND)
    }
    fn time(&mut self, seconds: bool) -> Option<i128> {
        let clock = self.clock(seconds)?;
        Some(clock + if seconds { self.fraction() } else { 0 })
    }
    fn fraction(&mut self) -> i128 {
        let Some(rest) = self.0.strip_prefix(['.', ',']) else {
            return 0;
        };
        let size = rest.bytes().take_while(u8::is_ascii_digit).count();
        if size == 0 {
            return 0; // the sign stays, so the text does not fit
        }
        let (digits, rest) = rest.split_at(size);
        self.0 = rest;
        digits
            .bytes()
            .chain(std::iter::repeat(b'0'))
            .take(9)
            .fold(0, |nanos, digit| nanos * 10 + i128::from(digit - b'0'))
    }
    /// The seconds that a zone is ahead: nothing, `Z`, `+hh:mm` or `+hhmm`,
    /// after spaces or none.
    fn zone(&mut self) -> Option<i128> {
        if self.0.is_empty() {
            return Some(0);
        }
        self.0 = self.0.trim_start_matches(' ');
        if self.sign('Z').is_some() {
            return Some(0);
        }
        let west = self.sign('-').is_some();
        if !west {
            self.sign('+')?;
        }
        let hours = self.digits(2)?;
        let _ = self.sign(':');
        let minutes = self.digits(2)?;
        if hours > 24 || minutes > 60 {
            return None;
        }
        let ahead = i128::from((hours * 60 + minutes) * 60);
        Some(if west { -ahead } else { ahead })
    }
    fn end<T>(self, value: T) -> Option<T> {
        self.0.is_empty().then_some(value)
    }
}

fn days_since_1970(date: Date) -> i64 {
    i64::from(date.to_julian_day()) - 2_440_588
}

/// Days since 1970-01-01.
pub fn date(text: &str) -> Option<i64> {
    let mut rest = Rest(text);
    let date = rest.date()?;
    rest.end(days_since_1970(date))
}

/// Nanoseconds since midnight.
pub fn time(text: &str) -> Option<u64> {
    let mut rest = Rest(text);
    rest.0 = rest.0.trim_start_matches(' ');
    let time = rest.time(true)?;
    rest.end(u64::try_from(time).ok()?)
}

/// Milliseconds since 1970 began.
pub fn timestamp(text: &str) -> Option<i64> {
    let layout = |between: Option<char>, seconds: bool| {
        let mut rest = Rest(text);
        let mut nanos = i128::from(days_since_1970(rest.date()?)) * 86_400 * SECOND;
        match between {
            Some(' ') => rest.space()?,
            Some(sign) => rest.sign(sign)?,
            None => {}
        }
        if between.is_some() {
            nanos += rest.time(seconds)?;
        }
        nanos -= rest.zone()? * SECOND;
        rest.end(i64::try_from(nanos.div_euclid(1_000_000)).ok()?)
    };
    layout(None, false)
        .or_else(|| layout(Some(' '), false))
        .or_else(|| layout(Some(' '), true))
        .or_else(|| layout(Some('T'), false))
        .or_else(|| layout(Some('T'), true))
}

/// The nanoseconds since 1970 began of a time such as
/// `2026-01-02T03:04:05.678Z`, and its date without signs.
pub fn signed(text: &str) -> Option<(i128, String)> {
    let mut rest = Rest(text);
    let date = rest.date()?;
    rest.sign('T')?;
    let clock = rest.clock(true)?;
    rest.0 = rest.0.strip_prefix(['.', ','])?;
    let millis = rest.digits(3)?;
    rest.sign('Z')?;
    let nanos = i128::from(days_since_1970(date)) * 86_400 * SECOND
        + clock
        + i128::from(millis) * 1_000_000;
    rest.end((nanos, text[..10].replace('-', "")))
}
