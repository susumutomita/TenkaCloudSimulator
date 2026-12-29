//! Six-field AWS cron schedules. The caller supplies the zone's offset
//! at a UTC instant, so evaluation never consults the host's local clock.
use std::collections::BTreeSet;
use time::{Date, Duration, OffsetDateTime, PrimitiveDateTime, UtcOffset, Weekday};
mod field;
pub use field::{DAYS, MONTHS, field};
#[cfg(test)]
mod tests;

pub const LAST_YEAR: i32 = 2199;
const FORM: &str = "the form is cron(minutes hours day-of-month month day-of-week year)";

#[derive(Clone, Debug, Eq, PartialEq)]
pub struct Schedule {
    minutes: BTreeSet<i32>,
    hours: BTreeSet<i32>,
    months: BTreeSet<i32>,
    years: BTreeSet<i32>,
    day: Day,
}

#[derive(Clone, Debug, Eq, PartialEq)]
enum Day {
    Month(BTreeSet<i32>),
    Week(BTreeSet<i32>),
    MonthEnd,
    NearestWeekday(u8),
    Saturday,
    LastWeekday(u8),
    NthWeekday(u8, u8),
}

fn month_day(s: &str) -> Result<Day, String> {
    if s == "L" {
        return Ok(Day::MonthEnd);
    }
    if let Some(n) = s.strip_suffix('W')
        && (1..=2).contains(&n.len())
        && n.bytes().all(|b| b.is_ascii_digit())
    {
        let n = n.parse::<u8>().unwrap();
        if !(1..=31).contains(&n) {
            return Err(format!("day {n} is outside 1-31"));
        }
        return Ok(Day::NearestWeekday(n));
    }
    field(s, 1, 31, &[]).map(Day::Month)
}

fn week_day(s: &str) -> Result<Day, String> {
    if s == "L" {
        return Ok(Day::Saturday);
    }
    let valid = |d: &str| {
        matches!(d.as_bytes(), [b'1'..=b'7'])
            || (d.len() == 3 && d.bytes().all(|b| b.is_ascii_alphabetic()))
    };
    let number = |d: &str| field(d, 1, 7, &DAYS).map(|v| *v.first().unwrap() as u8);
    if let Some(d) = s.strip_suffix('L')
        && valid(d)
    {
        return Ok(Day::LastWeekday(number(d)?));
    }
    if let Some((d, n)) = s.split_once('#')
        && valid(d)
        && matches!(n.as_bytes(), [b'1'..=b'5'])
    {
        return Ok(Day::NthWeekday(number(d)?, n.as_bytes()[0] - b'0'));
    }
    field(s, 1, 7, &DAYS).map(Day::Week)
}

pub fn parse(expression: &str) -> Result<Schedule, String> {
    let inner = expression
        .strip_prefix("cron(")
        .and_then(|s| s.strip_suffix(')'))
        .filter(|s| !s.contains('\n'))
        .ok_or(FORM)?;
    let mut fields = inner.split_whitespace();
    let [
        Some(minute),
        Some(hour),
        Some(dom),
        Some(month),
        Some(dow),
        Some(year),
        None,
    ] = std::array::from_fn::<_, 7, _>(|_| fields.next())
    else {
        return Err(FORM.into());
    };
    let minutes = field(minute, 0, 59, &[]).map_err(|e| format!("minutes: {e}"))?;
    let hours = field(hour, 0, 23, &[]).map_err(|e| format!("hours: {e}"))?;
    let months = field(month, 1, 12, &MONTHS).map_err(|e| format!("month: {e}"))?;
    let years = field(year, 1970, LAST_YEAR, &[]).map_err(|e| format!("year: {e}"))?;
    let day = match (dom == "?", dow == "?") {
        (false, true) => month_day(dom).map_err(|e| format!("day-of-month: {e}"))?,
        (true, false) => week_day(dow).map_err(|e| format!("day-of-week: {e}"))?,
        _ => return Err("exactly one of day-of-month and day-of-week must be ?".into()),
    };
    Ok(Schedule {
        minutes,
        hours,
        months,
        years,
        day,
    })
}

impl Schedule {
    pub fn minute_count(&self) -> usize {
        self.minutes.len()
    }
    pub fn special(&self) -> bool {
        !matches!(self.day, Day::Month(_) | Day::Week(_))
    }
    pub fn matches_day(&self, date: Date) -> bool {
        if !self.years.contains(&date.year()) || !self.months.contains(&(date.month() as i32)) {
            return false;
        }
        let day = date.day();
        let week = date.weekday().number_from_sunday();
        let last = date.month().length(date.year());
        match &self.day {
            Day::Month(set) => set.contains(&i32::from(day)),
            Day::Week(set) => set.contains(&i32::from(week)),
            Day::MonthEnd => day == last,
            Day::Saturday => date.weekday() == Weekday::Saturday,
            Day::LastWeekday(d) => week == *d && day + 7 > last,
            Day::NthWeekday(d, n) => week == *d && day.div_ceil(7) == *n,
            Day::NearestWeekday(n) => {
                let Ok(target) = date.replace_day(*n) else {
                    return false;
                };
                let target = match target.weekday() {
                    Weekday::Saturday if *n == 1 => 3,
                    Weekday::Saturday => n - 1,
                    Weekday::Sunday if *n == last => last - 2,
                    Weekday::Sunday => n + 1,
                    _ => *n,
                };
                day == target
            }
        }
    }
    /// Sorted minutes since local midnight.
    pub fn clock(&self) -> Vec<u16> {
        self.hours
            .iter()
            .flat_map(|h| self.minutes.iter().map(move |m| (h * 60 + m) as u16))
            .collect()
    }
    pub fn next(
        &self,
        after: OffsetDateTime,
        offset: impl Fn(OffsetDateTime) -> UtcOffset,
    ) -> Option<OffsetDateTime> {
        let after = after.checked_to_offset(UtcOffset::UTC)?;
        let mut date = after
            .checked_to_offset(offset(after))?
            .date()
            .max(Date::from_ordinal_date(1970, 1).ok()?);
        let clock = self.clock();
        while date.year() <= LAST_YEAR {
            if self.matches_day(date) {
                for minute in &clock {
                    let wall = date.midnight() + Duration::minutes(i64::from(*minute));
                    if let Some(at) = wall_time(wall, &offset)
                        && at > after
                    {
                        return Some(at);
                    }
                }
            }
            date = date.next_day()?;
        }
        None
    }
}

/// Try offsets on both sides of a possible transition. A spring gap has
/// no matching instant. The later UTC instant wins in an autumn fold.
pub fn wall_time(
    wall: PrimitiveDateTime,
    offset: impl Fn(OffsetDateTime) -> UtcOffset,
) -> Option<OffsetDateTime> {
    let wall = wall.assume_utc();
    [-1, 1]
        .into_iter()
        .filter_map(|days| {
            let expected = offset(wall.checked_add(Duration::days(days))?);
            let at = wall.checked_sub(Duration::seconds(i64::from(expected.whole_seconds())))?;
            // Go initializes the latest candidate with the zero time.
            (offset(at) == expected && at > time::macros::datetime!(0001-01-01 00:00 UTC))
                .then_some(at)
        })
        .max()
}
