//! A strict reader of DER: the shortest lengths and integers, no high tags.
//! Nothing that is not DER may become a registered certificate.
use time::{Date, Month, OffsetDateTime, Time, UtcOffset};

pub const BOOLEAN: u8 = 1;
pub const INTEGER: u8 = 2;
const BITS: u8 = 3;
pub const OCTETS: u8 = 4;
pub const OID: u8 = 6;
const UTC_TIME: u8 = 23;
const TIME: u8 = 24;
pub const SEQUENCE: u8 = 0x30;
pub const SET: u8 = 0x31;
pub const NULL: &[u8] = &[5, 0];

#[derive(Clone, Copy)]
pub struct Der<'a>(pub &'a [u8]);

pub struct Element<'a> {
    pub tag: u8,
    pub whole: &'a [u8],
    pub contents: &'a [u8],
}

impl<'a> Der<'a> {
    pub fn is_empty(&self) -> bool {
        self.0.is_empty()
    }

    pub fn starts(&self, tag: u8) -> bool {
        self.0.first() == Some(&tag)
    }

    pub fn any(&mut self) -> Option<Element<'a>> {
        let &[tag, short, ref rest @ ..] = self.0 else {
            return None;
        };
        if tag & 0x1f == 0x1f {
            return None;
        }
        let (header, length) = if short < 0x80 {
            (2, usize::from(short))
        } else {
            let size = usize::from(short & 0x7f);
            let digits = rest.get(..size).filter(|_| (1..=4).contains(&size))?;
            let length = digits.iter().fold(0, |n, &b| n << 8 | usize::from(b));
            if length < 128 || digits[0] == 0 {
                return None;
            }
            (2 + size, length)
        };
        let (whole, rest) = self.0.split_at_checked(header.checked_add(length)?)?;
        self.0 = rest;
        let contents = &whole[header..];
        Some(Element {
            tag,
            whole,
            contents,
        })
    }

    pub fn read(&mut self, tag: u8) -> Option<Der<'a>> {
        self.any()
            .filter(|element| element.tag == tag)
            .map(|element| Der(element.contents))
    }

    /// Nothing when the element is there but malformed.
    pub fn optional(&mut self, tag: u8) -> Option<Option<Der<'a>>> {
        if self.starts(tag) {
            self.read(tag).map(Some)
        } else {
            Some(None)
        }
    }

    /// The bytes of a whole number in two's complement.
    pub fn integer(&mut self) -> Option<&'a [u8]> {
        self.digits(INTEGER)
    }

    fn digits(&mut self, tag: u8) -> Option<&'a [u8]> {
        let bytes = self.read(tag)?.0;
        match bytes {
            [] | [0, 0..=0x7f, ..] | [0xff, 0x80..=0xff, ..] => None,
            _ => Some(bytes),
        }
    }

    pub fn small(&mut self) -> Option<i64> {
        self.small_as(INTEGER)
    }

    /// A whole number of 64 bits with a tag of its own.
    pub fn small_as(&mut self, tag: u8) -> Option<i64> {
        let bytes = self.digits(tag).filter(|bytes| bytes.len() <= 8)?;
        let sign = if bytes[0] < 0x80 { 0 } else { -1 };
        Some(bytes.iter().fold(sign, |n, &b| n << 8 | i64::from(b)))
    }

    /// The bytes of a whole number above zero, without the sign byte.
    pub fn positive(&mut self) -> Option<&'a [u8]> {
        match self.integer()? {
            [0x80..=0xff, ..] | [0] => None,
            [0, magnitude @ ..] => Some(magnitude),
            magnitude => Some(magnitude),
        }
    }

    pub fn boolean(&mut self) -> Option<bool> {
        match self.read(BOOLEAN)?.0 {
            [0] => Some(false),
            [0xff] => Some(true),
            _ => None,
        }
    }

    /// An object identifier whose numbers have at most 31 bits.
    pub fn oid(&mut self) -> Option<&'a [u8]> {
        let bytes = self.long_oid()?;
        let mut arcs = bytes.split_inclusive(|b| *b < 0x80);
        let small = arcs.all(|arc| {
            let value = arc.iter().fold(0u64, |n, b| n << 7 | u64::from(b & 0x7f));
            arc.len() <= 5 && value < 1 << 31
        });
        small.then_some(bytes)
    }

    /// An object identifier whose numbers have any size.
    pub fn long_oid(&mut self) -> Option<&'a [u8]> {
        let bytes = self.read(OID)?.0;
        let ended = bytes.last().is_some_and(|last| *last < 0x80);
        let mut arcs = bytes.split_inclusive(|b| *b < 0x80);
        (ended && arcs.all(|arc| arc[0] != 0x80)).then_some(bytes)
    }

    /// A string of bits as bytes, filled with zeros from the left.
    pub fn bits(&mut self) -> Option<Vec<u8>> {
        let (&unused, bits) = self.read(BITS)?.0.split_first()?;
        let last = bits.last().copied().unwrap_or(0);
        let unused = u32::from(unused);
        if unused >= 8 || bits.is_empty() && unused != 0 || last & ((1u8 << unused) - 1) != 0 {
            return None;
        }
        let mut carried = 0;
        let shifted = bits.iter().map(|&b| {
            let pair = u16::from_be_bytes([std::mem::replace(&mut carried, b), b]);
            (pair >> unused) as u8
        });
        Some(shifted.collect())
    }

    pub fn time(&mut self) -> Option<OffsetDateTime> {
        let element = self.any()?;
        let digits = match element.tag {
            UTC_TIME => 2,
            TIME => 4,
            _ => return None,
        };
        time(element.contents, digits)
    }
}

fn time(text: &[u8], years: usize) -> Option<OffsetDateTime> {
    let end = text.iter().position(|b| !b.is_ascii_digit())?;
    let (digits, zone) = text.split_at(end);
    // The reference also takes a short time without seconds.
    if digits.len() != years + 10 && (years != 2 || digits.len() != 10) {
        return None;
    }
    let number = |digits: &[u8]| digits.iter().fold(0, |n, b| n * 10 + i32::from(b - b'0'));
    let year = match number(&digits[..years]) {
        year if years == 4 => year,
        year @ 50.. => 1900 + year,
        year => 2000 + year,
    };
    let parts = digits[years..].chunks(2).map(|pair| number(pair) as u8);
    let mut parts = parts.chain([0]);
    let mut next = || parts.next();
    let (month, day) = (Month::try_from(next()?).ok()?, next()?);
    let date = Date::from_calendar_date(year, month, day).ok()?;
    let time = Time::from_hms(next()?, next()?, next()?).ok()?;
    let offset = match zone {
        b"Z" => UtcOffset::UTC,
        [sign @ (b'+' | b'-'), zone @ ..] if zone.len() == 4 => {
            if !zone.iter().all(u8::is_ascii_digit) || zone == b"0000" {
                return None;
            }
            let (hours, minutes) = (number(&zone[..2]), number(&zone[2..]));
            let minutes = (hours <= 24 && minutes < 60).then_some(hours * 60 + minutes)?;
            let sign = if *sign == b'-' { -60 } else { 60 };
            UtcOffset::from_whole_seconds(sign * minutes).ok()?
        }
        _ => return None,
    };
    Some(date.with_time(time).assume_offset(offset))
}
