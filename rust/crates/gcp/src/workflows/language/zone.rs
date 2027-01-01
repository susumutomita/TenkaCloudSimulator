//! Time zones of the tz database, which scripts/build-rust-zones.py packs. They
//! are read as package time of Go does, Copyright 2011 The Go Authors,
//! BSD-3-Clause.
use std::{io::Read, rc::Rc, sync::OnceLock};

const DAY: i64 = 86_400;
const HOUR: i64 = 3600;

/// The times at which a zone changes its offset.
#[derive(Debug)]
pub struct Zone {
    /// The seconds east of UTC, and whether that is daylight saving time.
    offsets: Vec<(i64, bool)>,
    /// From when on which of the offsets is used.
    changes: Vec<(i64, usize)>,
    /// What follows the last change, like the variable TZ of a shell.
    rest: String,
}

fn records() -> &'static [u8] {
    static ALL: OnceLock<Vec<u8>> = OnceLock::new();
    ALL.get_or_init(|| {
        let packed: &[u8] = include_bytes!("zones.deflate");
        let mut all = Vec::new();
        let read = flate2::read::DeflateDecoder::new(packed).read_to_end(&mut all);
        read.map_or(Vec::new(), |_| all)
    })
}

/// Finds a zone by its name. None and UTC are UTC.
pub fn find(name: &str) -> Option<Rc<Zone>> {
    if matches!(name, "" | "UTC") {
        return Some(Rc::new(Zone {
            offsets: vec![(0, false)],
            changes: Vec::new(),
            rest: String::new(),
        }));
    }
    let mut all = records();
    loop {
        let end = all.iter().position(|b| *b == 0)?;
        let (names, rest) = all.split_at(end);
        let size = usize::from(u16::from_be_bytes([*rest.get(1)?, *rest.get(2)?]));
        let (data, rest) = rest[3..].split_at_checked(size)?;
        if names.split(|b| *b == b'\n').any(|n| n == name.as_bytes()) {
            return read(data).map(Rc::new);
        }
        all = rest;
    }
}

fn read(mut data: &[u8]) -> Option<Zone> {
    let mut take = |count: usize| {
        let (head, tail) = data.split_at_checked(count)?;
        data = tail;
        Some(head)
    };
    let counts: Vec<usize> = take(24)?
        .as_chunks()
        .0
        .iter()
        .map(|b| u32::from_be_bytes(*b) as usize)
        .collect();
    let [utc, standard, leap, times, zones, letters] = counts[..] else {
        return None;
    };
    let at = take(times * 8)?.as_chunks().0;
    let index = take(times)?;
    let kinds = take(zones * 6)?.as_chunks::<6>().0;
    take(letters + leap * 12 + standard + utc)?;
    let offsets = kinds.iter().map(|k| {
        let east = i32::from_be_bytes([k[0], k[1], k[2], k[3]]);
        (i64::from(east), k[4] != 0)
    });
    let changes = at
        .iter()
        .zip(index)
        .map(|(at, kind)| (i64::from_be_bytes(*at), usize::from(*kind)));
    let rest = std::str::from_utf8(data).ok()?;
    Some(Zone {
        offsets: offsets.collect(),
        changes: changes.collect(),
        rest: rest.trim_matches('\n').into(),
    })
}

impl Zone {
    /// The seconds east of UTC at a number of seconds since 1970.
    pub fn offset(&self, at: i64) -> i64 {
        let passed = self.changes.partition_point(|(when, _)| *when <= at);
        let kind = match passed.checked_sub(1) {
            Some(last) => self.changes[last].1,
            None => self.first(),
        };
        // A zone that never changed has one offset from the beginning of time.
        let over = passed == self.changes.len() && !self.rest.is_empty();
        over.then(|| after(&self.rest, at))
            .flatten()
            .or_else(|| self.offsets.get(kind).map(|(east, _)| *east))
            .unwrap_or(0)
    }

    /// The offset before the first change.
    fn first(&self) -> usize {
        let Some((_, kind)) = self.changes.first() else {
            return 0;
        };
        let standard = |(_, saving): &(i64, bool)| !saving;
        if self.changes.iter().all(|(_, kind)| *kind != 0) {
            return 0;
        }
        let before = self.offsets.get(..*kind).unwrap_or(&[]);
        let saves = self.offsets.get(*kind).is_some_and(|(_, saving)| *saving);
        saves
            .then(|| before.iter().rposition(standard))
            .flatten()
            .or_else(|| self.offsets.iter().position(standard))
            .unwrap_or(0)
    }
}

/// A day of a year and the seconds on it at which an offset changes.
enum Rule {
    /// The day without February 29, from 1 on.
    Julian(i64),
    /// The day, from 0 on.
    Day(i64),
    /// The month, the week in it, and the day of the week.
    Week(i64, i64, i64),
}

/// The offset that a text such as CET-1CEST,M3.5.0,M10.5.0/3 has at a time.
fn after(mut text: &str, at: i64) -> Option<i64> {
    let text = &mut text;
    name(text)?;
    let mut standard = -offset(text)?;
    if matches!(text.as_bytes().first(), None | Some(b',')) {
        return Some(standard);
    }
    name(text)?;
    let mut saving = match text.as_bytes().first() {
        None | Some(b',') => standard + HOUR,
        _ => -offset(text)?,
    };
    if text.is_empty() {
        *text = ",M3.2.0,M11.1.0";
    }
    *text = text.strip_prefix([',', ';'])?;
    let start = rule(text)?;
    *text = text.strip_prefix(',')?;
    let end = rule(text)?;
    if !text.is_empty() {
        return None;
    }
    let (year, month, day) = crate::moment::date(at.div_euclid(DAY));
    let leap = year % 4 == 0 && (year % 100 != 0 || year % 400 == 0);
    let second = (until(month, leap) + day - 1) * DAY + at.rem_euclid(DAY);
    let mut from = seconds(year, leap, &start) - standard;
    let mut to = seconds(year, leap, &end) - saving;
    if to < from {
        (from, to) = (to, from);
        (standard, saving) = (saving, standard);
    }
    Some(if (from..to).contains(&second) {
        saving
    } else {
        standard
    })
}

fn name(text: &mut &str) -> Option<()> {
    let end = if text.starts_with('<') {
        text.find('>')? + 1
    } else {
        let end = text.find(|c: char| c.is_ascii_digit() || ",-+".contains(c));
        end.or(Some(text.len())).filter(|end| *end >= 3)?
    };
    *text = &text[end..];
    Some(())
}
fn number(text: &mut &str, least: i64, most: i64) -> Option<i64> {
    let end = text
        .find(|c: char| !c.is_ascii_digit())
        .unwrap_or(text.len());
    let n = text[..end].parse().ok()?;
    *text = &text[end..];
    (least..=most).contains(&n).then_some(n)
}
fn offset(text: &mut &str) -> Option<i64> {
    let negative = text.starts_with('-');
    *text = text.strip_prefix(['+', '-']).unwrap_or(text);
    let mut all = number(text, 0, 24 * 7)? * HOUR;
    for unit in [60, 1] {
        let Some(rest) = text.strip_prefix(':') else {
            break;
        };
        *text = rest;
        all += number(text, 0, 59)? * unit;
    }
    Some(if negative { -all } else { all })
}
fn rule(text: &mut &str) -> Option<(Rule, i64)> {
    let day = if let Some(rest) = text.strip_prefix('J') {
        *text = rest;
        Rule::Julian(number(text, 1, 365)?)
    } else if let Some(rest) = text.strip_prefix('M') {
        *text = rest;
        let month = number(text, 1, 12)?;
        *text = text.strip_prefix('.')?;
        let week = number(text, 1, 5)?;
        *text = text.strip_prefix('.')?;
        Rule::Week(month, week, number(text, 0, 6)?)
    } else {
        Rule::Day(number(text, 0, 365)?)
    };
    let Some(rest) = text.strip_prefix('/') else {
        return Some((day, 2 * HOUR));
    };
    *text = rest;
    Some((day, offset(text)?))
}

/// The days of a year before a month.
fn until(month: i64, leap: bool) -> i64 {
    const BEFORE: [i64; 12] = [0, 31, 59, 90, 120, 151, 181, 212, 243, 273, 304, 334];
    BEFORE[(month - 1).clamp(0, 11) as usize] + i64::from(leap && month > 2)
}
/// The seconds from the start of a year to a rule, as its clocks show them.
fn seconds(year: i64, leap: bool, (rule, time): &(Rule, i64)) -> i64 {
    let day = match rule {
        Rule::Julian(day) => day - 1 + i64::from(leap && *day >= 60),
        Rule::Day(day) => *day,
        Rule::Week(month, week, day) => {
            // Zeller's congruence has the day of the week of the first.
            let shifted = (month + 9) % 12 + 1;
            let year = if *month <= 2 { year - 1 } else { year };
            let (century, year) = (year / 100, year % 100);
            let first = (26 * shifted - 2) / 10 + 1 + year + year / 4 + century / 4 - 2 * century;
            let mut date = (day - first.rem_euclid(7)).rem_euclid(7) + 7 * (week - 1);
            let size = if *month == 12 {
                31
            } else {
                until(month + 1, leap) - until(*month, leap)
            };
            while date >= size {
                date -= 7;
            }
            until(*month, leap) + date
        }
    };
    day * DAY + time
}
