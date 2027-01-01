//! Times in the headers and bodies of the protocol, in Unix milliseconds.
const DAY: i64 = 86_400_000;
const WEEKDAYS: [&str; 7] = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
const MONTHS: [&str; 12] = [
    "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
];

/// The days from 1970-01-01 to a date of the Gregorian calendar.
fn days(year: i64, month: i64, day: i64) -> i64 {
    // A year that starts in March has its leap day at the end.
    let (year, month) = if month > 2 {
        (year, month - 3)
    } else {
        (year - 1, month + 9)
    };
    let leaps = year.div_euclid(4) - year.div_euclid(100) + year.div_euclid(400);
    365 * year + leaps + (153 * month + 2) / 5 + day - 719_469
}

fn date(number: i64) -> (i64, i64, i64) {
    // Start at or before the year, whatever leap days lie between.
    let mut year = 1970 + number.div_euclid(if number < 0 { 365 } else { 366 });
    while days(year + 1, 1, 1) <= number {
        year += 1;
    }
    let mut month = 1;
    while month < 12 && days(year, month + 1, 1) <= number {
        month += 1;
    }
    (year, month, number - days(year, month, 1) + 1)
}

fn clock(at: i64) -> String {
    let second = at.rem_euclid(DAY) / 1000;
    format!(
        "{:02}:{:02}:{:02}",
        second / 3600,
        second / 60 % 60,
        second % 60
    )
}

/// The form of the headers.
pub fn http_date(at: i64) -> String {
    let number = at.div_euclid(DAY);
    let (year, month, day) = date(number);
    format!(
        "{}, {day:02} {} {year:04} {} GMT",
        WEEKDAYS[(number + 4).rem_euclid(7) as usize],
        MONTHS[month as usize - 1],
        clock(at)
    )
}

/// The form of the bodies.
pub fn stamp(at: i64) -> String {
    let (year, month, day) = date(at.div_euclid(DAY));
    format!("{year:04}-{month:02}-{day:02}T{}+00:00", clock(at))
}

/// A cursor that takes the parts of a time from the start of a text.
struct Parts<'a>(&'a str);

impl<'a> Parts<'a> {
    fn take(&mut self, count: usize) -> Option<&'a str> {
        let (part, rest) = self.0.split_at_checked(count)?;
        self.0 = rest;
        Some(part)
    }

    /// A space stands for any number of spaces, but not for none.
    fn literal(&mut self, text: &str) -> Option<()> {
        if text == " " {
            let rest = self.0.trim_start_matches(' ');
            let found = rest.len() < self.0.len();
            self.0 = rest;
            return found.then_some(());
        }
        self.0 = self.0.strip_prefix(text)?;
        Some(())
    }

    fn number(&mut self, digits: usize) -> Option<i64> {
        let part = self.take(digits)?;
        part.bytes()
            .all(|b| b.is_ascii_digit())
            .then(|| part.parse().ok())?
    }

    fn name(&mut self, names: &[&str]) -> Option<i64> {
        let part = self.take(3)?;
        let at = names.iter().position(|n| n.eq_ignore_ascii_case(part))?;
        Some(at as i64 + 1)
    }

    /// The time of the day, and whether it names a part of a second.
    fn clock(&mut self) -> Option<(i64, bool)> {
        let short = self.0.as_bytes().get(1) == Some(&b':');
        let hour = self.number(if short { 1 } else { 2 })?;
        self.literal(":")?;
        let minute = self.number(2)?;
        self.literal(":")?;
        let second = self.number(2)?;
        if hour > 23 || minute > 59 || second > 59 {
            return None;
        }
        let whole = ((hour * 60 + minute) * 60 + second) * 1000;
        let Some(rest) = self.0.strip_prefix(['.', ',']) else {
            return Some((whole, false));
        };
        let end = rest
            .find(|c: char| !c.is_ascii_digit())
            .unwrap_or(rest.len());
        if end == 0 {
            return Some((whole, false));
        }
        self.0 = &rest[end..];
        // Nothing after the nanoseconds counts.
        let fraction = format!("{:0<9}", &rest[..end.min(9)]);
        let nanoseconds: i64 = fraction.parse().ok()?;
        Some((whole + nanoseconds / 1_000_000, nanoseconds != 0))
    }

    /// The offset from UTC. Without one the time is in UTC.
    fn zone(&mut self) -> Option<i64> {
        if matches!(self.0, "" | "Z") {
            self.0 = "";
            return Some(0);
        }
        let sign = match self.take(1)? {
            "+" => 1,
            "-" => -1,
            _ => return None,
        };
        let hour = self.number(2)?;
        self.literal(":")?;
        let minute = self.number(2)?;
        (hour <= 24 && minute <= 60).then_some(sign * (hour * 60 + minute) * 60_000)
    }
}

fn at(year: i64, month: i64, day: i64) -> Option<i64> {
    let number = days(year, month, day);
    ((1..=12).contains(&month) && date(number) == (year, month, day)).then_some(number * DAY)
}

fn header(text: &str) -> Option<(i64, bool)> {
    let mut parts = Parts(text);
    parts.name(&WEEKDAYS)?;
    parts.literal(",")?;
    parts.literal(" ")?;
    let day = parts.number(2)?;
    parts.literal(" ")?;
    let month = parts.name(&MONTHS)?;
    parts.literal(" ")?;
    let year = parts.number(4)?;
    parts.literal(" ")?;
    let (clock, fraction) = parts.clock()?;
    parts.literal(" ")?;
    (parts.0 == "GMT").then_some((at(year, month, day)? + clock, fraction))
}

fn iso(text: &str) -> Option<(i64, bool)> {
    let mut parts = Parts(text);
    let year = parts.number(4)?;
    parts.literal("-")?;
    let month = parts.number(2)?;
    parts.literal("-")?;
    let day = parts.number(2)?;
    parts.literal("T").or_else(|| parts.literal(" "))?;
    let (clock, fraction) = parts.clock()?;
    let zone = parts.zone()?;
    parts
        .0
        .is_empty()
        .then_some((at(year, month, day)? + clock - zone, fraction))
}

/// Read Accept-Datetime. The protocol names the form of an HTTP date; the
/// official clients send ISO 8601. A time without a fraction means the end of
/// its second, because the times in responses have no fraction.
pub fn past(text: &str) -> Option<i64> {
    let (at, fraction) = header(text).or_else(|| iso(text))?;
    (at > 0).then_some(if fraction { at } else { at + 999 })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn times_are_read_in_every_form_and_written_in_two() {
        const AT: i64 = 1_800_000_000_999;
        for text in [
            "Fri, 15 Jan 2027 08:00:00 GMT",
            "2027-01-15T08:00:00Z",
            "2027-01-15 17:00:00+09:00",
            "2027-01-15T08:00:00",
            "2027-01-15 8:00:00.999",
        ] {
            assert_eq!(past(text), Some(AT), "{text}");
        }
        for text in [
            "",
            "now",
            "1970-01-01T00:00:00Z",
            "2027-02-29T08:00:00Z",
            "2027-01-15T24:00:00Z",
            "2027-01-15T08:00:00Zx",
            "2027-01-15T08:00:00+09",
            "Fri, 15 Jan 2027 08:00:00 UTC",
        ] {
            assert_eq!(past(text), None, "{text}");
        }
        assert_eq!(http_date(AT), "Fri, 15 Jan 2027 08:00:00 GMT");
        assert_eq!(stamp(AT), "2027-01-15T08:00:00+00:00");
        assert_eq!(stamp(951_782_400_000), "2000-02-29T00:00:00+00:00");
        assert_eq!(
            http_date(253_402_300_800_000),
            "Sat, 01 Jan 10000 00:00:00 GMT"
        );
        assert_eq!(stamp(951_868_799_000), "2000-02-29T23:59:59+00:00");
    }
}
