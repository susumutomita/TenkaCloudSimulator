//! The three layouts recognized by net/http.ParseTime. Go accepts dates
//! before 1970, ignores weekday disagreement and permits fractional seconds.
use time::{Date, Month};
fn number(s: &str, width: usize) -> Option<u8> {
    if s.len() != width || !s.as_bytes().iter().all(u8::is_ascii_digit) {
        return None;
    }
    s.parse().ok()
}
fn weekday(s: &str, full: bool) -> bool {
    [
        "Monday",
        "Tuesday",
        "Wednesday",
        "Thursday",
        "Friday",
        "Saturday",
        "Sunday",
    ]
    .iter()
    .any(|name| s.eq_ignore_ascii_case(if full { name } else { &name[..3] }))
}
pub(crate) fn zone(s: &str) -> bool {
    if s.len() < 3 {
        return false;
    }
    if matches!(s, "ChST" | "MeST" | "WITA" | "GMT") {
        return true;
    }
    if let Some(hours) = s.strip_prefix("GMT").unwrap_or(s).strip_prefix(['+', '-']) {
        return hours.as_bytes().iter().all(u8::is_ascii_digit)
            && hours.parse::<u32>().is_ok_and(|h| h < 24);
    }
    !s.starts_with("GMT")
        && !s.starts_with("UTC")
        && s.as_bytes().iter().all(u8::is_ascii_uppercase)
        && (s.len() == 3 || (matches!(s.len(), 4 | 5) && s.ends_with('T')))
        || s == "UTC"
}
pub(crate) fn timestamp(text: &str) -> Option<String> {
    if !text.is_ascii() || text.trim() != text {
        return None;
    }
    let mut words = text.split(' ').filter(|s| !s.is_empty());
    let first = words.next()?;
    let (day, month, year, clock) = if let Some(name) = first.strip_suffix(',') {
        let date = words.next()?;
        if let Some((day, rest)) = date.split_once('-') {
            let (month, year) = rest.split_once('-')?;
            let clock = words.next()?;
            if !weekday(name, true) || !zone(words.next()?) {
                return None;
            }
            let year = i32::from(number(year, 2)?);
            (
                number(day, 2)?,
                month,
                year + if year < 69 { 2000 } else { 1900 },
                clock,
            )
        } else {
            let month = words.next()?;
            let year = words.next()?;
            let clock = words.next()?;
            if !weekday(name, false)
                || words.next()? != "GMT"
                || year.len() != 4
                || !year.as_bytes().iter().all(u8::is_ascii_digit)
            {
                return None;
            }
            (number(date, 2)?, month, year.parse().ok()?, clock)
        }
    } else {
        let month = words.next()?;
        let day = words.next()?;
        let clock = words.next()?;
        let year = words.next()?;
        if !weekday(first, false)
            || day.len() > 2
            || year.len() != 4
            || !year.as_bytes().iter().all(u8::is_ascii_digit)
        {
            return None;
        }
        (number(day, day.len())?, month, year.parse().ok()?, clock)
    };
    if words.next().is_some() {
        return None;
    }
    let month = [
        "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
    ]
    .iter()
    .position(|m| month.eq_ignore_ascii_case(m))?
        + 1;
    let date = Date::from_calendar_date(year, Month::try_from(month as u8).ok()?, day).ok()?;
    let (h, rest) = clock.split_once(':')?;
    let (m, sec) = rest.split_once(':')?;
    let (s, tail) = if let Some((s, frac)) = sec.split_once(['.', ',']) {
        if frac.is_empty() || !frac.as_bytes().iter().all(u8::is_ascii_digit) {
            return None;
        }
        (s, frac[..frac.len().min(9)].trim_end_matches('0'))
    } else {
        (sec, "")
    };
    let time = date
        .with_hms(
            number(h, h.len().clamp(1, 2))?,
            number(m, 2)?,
            number(s, 2)?,
        )
        .ok()?;
    let dot = if tail.is_empty() { "" } else { "." };
    Some(format!(
        "{:04}-{month:02}-{day:02}T{:02}:{m}:{s}{dot}{tail}Z",
        time.year(),
        time.hour()
    ))
}
