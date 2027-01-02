use super::{Fault, Raw, number};
use crate::rest::date;
use time::{Date, Duration, Month, OffsetDateTime};

pub(super) fn timestamp(raw: &Raw, at: &str) -> Result<OffsetDateTime, Fault> {
    let epoch = || Fault::invalid(format!("Expected epoch seconds for {at}."));
    let expected = || Fault::invalid(format!("Expected a timestamp for {at}."));
    let seconds = match raw {
        Raw::Number(n) => number::parse(n).ok_or_else(epoch)?,
        Raw::String(s) => {
            if let Some(t) = iso(s).or_else(|| rfc1123(s)) {
                return Ok(t);
            }
            number::parse(s).ok_or_else(expected)?
        }
        _ => return Err(expected()),
    };
    if !(0.0..=253_402_300_799.0).contains(&seconds) {
        return Err(epoch());
    }
    let millis = seconds.trunc() as i128 * 1000 + (seconds.fract() * 1000.).round() as i128;
    OffsetDateTime::from_unix_timestamp_nanos(millis * 1_000_000).map_err(|_| epoch())
}

// Only RFC1123, not the older RFC850 and asctime HTTP header formats.
// Unrecognized but syntactically valid zone abbreviations use UTC.
fn rfc1123(text: &str) -> Option<OffsetDateTime> {
    let (prefix, zone) = text.rsplit_once(' ')?;
    if text.as_bytes().get(3) != Some(&b',') || zone.len() < 3 || !date::zone(zone) {
        return None;
    }
    let stamp = date::timestamp(&format!("{prefix} GMT"))?;
    iso(&stamp)
}

fn pair(s: &str) -> Option<u8> {
    (s.len() == 2 && s.bytes().all(|b| b.is_ascii_digit())).then(|| s.parse().ok())?
}

pub(crate) fn iso(s: &str) -> Option<OffsetDateTime> {
    if !s.is_ascii() {
        return None;
    }
    let (date, clock) = s.split_once('T')?;
    let (year, month_day) = date.split_once('-')?;
    let (month, day) = month_day.split_once('-')?;
    if year.len() != 4 || !year.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    let date = Date::from_calendar_date(
        year.parse().ok()?,
        Month::try_from(pair(month)?).ok()?,
        pair(day)?,
    )
    .ok()?;
    let (clock, offset) = if let Some(c) = clock.strip_suffix('Z') {
        (c, 0)
    } else {
        let (c, zone) = clock.split_at(clock.find(['+', '-'])?);
        let (h, m) = zone[1..].split_at_checked(2)?;
        let h = pair(h)?;
        let m = pair(m.strip_prefix(':').unwrap_or(m))?;
        // Go time.Parse accepts the boundary values 24 and 60.
        if h > 24 || m > 60 {
            return None;
        }
        let minutes = 60 * i64::from(h) + i64::from(m);
        (
            c,
            if zone.starts_with('-') {
                -minutes
            } else {
                minutes
            },
        )
    };
    let (hh, rest) = clock.split_once(':')?;
    let (mm, ss) = rest.split_once(':')?;
    if !(1..=2).contains(&hh.len()) || !hh.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    let (sec, nanos) = if let Some((sec, f)) = ss.split_once(['.', ',']) {
        if f.is_empty() || !f.bytes().all(|b| b.is_ascii_digit()) {
            return None;
        }
        let n = f.len().min(9);
        (sec, f[..n].parse::<u32>().ok()? * 10u32.pow((9 - n) as u32))
    } else {
        (ss, 0)
    };
    date.with_hms_nano(hh.parse().ok()?, pair(mm)?, pair(sec)?, nanos)
        .ok()?
        .assume_utc()
        .checked_sub(Duration::minutes(offset))
}
