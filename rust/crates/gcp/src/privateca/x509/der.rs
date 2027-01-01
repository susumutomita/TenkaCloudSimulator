//! The part of ASN.1 that certificates need, in DER. A reader takes what the
//! one of Go takes, so that both simulators refuse the same certificates.
use time::{Date, Month, OffsetDateTime, Time, UtcOffset};

pub const BOOLEAN: u8 = 1;
pub const INTEGER: u8 = 2;
pub const BITS: u8 = 3;
pub const OCTETS: u8 = 4;
pub const NULL: u8 = 5;
pub const OID: u8 = 6;
pub const ENUMERATED: u8 = 10;
pub const UTF8: u8 = 12;
pub const NUMERIC: u8 = 18;
pub const PRINTABLE: u8 = 19;
pub const T61: u8 = 20;
pub const IA5: u8 = 22;
pub const UTC_TIME: u8 = 23;
pub const TIME: u8 = 24;
pub const BMP: u8 = 30;
pub const SEQUENCE: u8 = 0x30;
pub const SET: u8 = 0x31;

/// The tag of a member that the context names by its number.
pub const fn context(number: u8) -> u8 {
    0x80 | number
}
/// The same for a member that holds others.
pub const fn within(number: u8) -> u8 {
    0xa0 | number
}

/// The numbers of an object identifier.
pub type Oid = Vec<i64>;

pub struct Element<'a> {
    pub tag: u8,
    /// With the tag and the length.
    pub full: &'a [u8],
    pub content: &'a [u8],
}

/// Reads elements from the front of some bytes. Nothing is read when a method
/// returns none.
#[derive(Clone, Copy)]
pub struct Reader<'a>(pub &'a [u8]);

impl<'a> Reader<'a> {
    pub fn is_empty(&self) -> bool {
        self.0.is_empty()
    }
    pub fn next_is(&self, tag: u8) -> bool {
        self.0.first() == Some(&tag)
    }
    pub fn any(&mut self) -> Option<Element<'a>> {
        let (&tag, rest) = self.0.split_first()?;
        let (&first, rest) = rest.split_first()?;
        if tag & 0x1f == 0x1f {
            return None; // a tag of more than one byte
        }
        let (length, head) = if first < 0x80 {
            (usize::from(first), 2)
        } else {
            let bytes = usize::from(first & 0x7f);
            if !(1..=4).contains(&bytes) {
                return None;
            }
            let digits = rest.get(..bytes)?;
            let length = digits.iter().fold(0, |n, b| n << 8 | usize::from(*b));
            if length < 0x80 || digits[0] == 0 {
                return None; // not the shortest form
            }
            (length, 2 + bytes)
        };
        let full = self.0.get(..head.checked_add(length)?)?;
        self.0 = &self.0[full.len()..];
        Some(Element {
            tag,
            full,
            content: &full[head..],
        })
    }
    fn element(&mut self, tag: u8) -> Option<Element<'a>> {
        let mut after = *self;
        let element = after.any().filter(|e| e.tag == tag)?;
        *self = after;
        Some(element)
    }
    pub fn bytes(&mut self, tag: u8) -> Option<&'a [u8]> {
        self.element(tag).map(|e| e.content)
    }
    pub fn full(&mut self, tag: u8) -> Option<&'a [u8]> {
        self.element(tag).map(|e| e.full)
    }
    pub fn inner(&mut self, tag: u8) -> Option<Reader<'a>> {
        self.bytes(tag).map(Reader)
    }
    /// A member that may be missing. The outer option is none when it is there
    /// but broken.
    pub fn optional(&mut self, tag: u8) -> Option<Option<Reader<'a>>> {
        if !self.next_is(tag) {
            return Some(None);
        }
        self.inner(tag).map(Some)
    }
    pub fn flag(&mut self) -> Option<bool> {
        match self.bytes(BOOLEAN)? {
            [0] => Some(false),
            [0xff] => Some(true),
            _ => None,
        }
    }
    /// The bytes of an integer in two's complement.
    pub fn integer(&mut self, tag: u8) -> Option<&'a [u8]> {
        let bytes = self.bytes(tag)?;
        match bytes {
            [] => None,
            [0, next, ..] if next & 0x80 == 0 => None,
            [0xff, next, ..] if next & 0x80 != 0 => None,
            _ => Some(bytes),
        }
    }
    pub fn number(&mut self, tag: u8) -> Option<i64> {
        let bytes = self.integer(tag)?;
        if bytes.len() > 8 {
            return None;
        }
        let sign = if bytes[0] & 0x80 == 0 { 0 } else { -1 };
        Some(bytes.iter().fold(sign, |n, b| n << 8 | i64::from(*b)))
    }
    /// A bit string, with the count of bits at its end that are none of it.
    pub fn bits(&mut self) -> Option<(&'a [u8], u8)> {
        let (&unused, bytes) = self.bytes(BITS)?.split_first()?;
        let end = bytes.last().copied().unwrap_or(0);
        let is_wrong = unused > 7
            || bytes.is_empty() && unused > 0
            || u32::from(end) & ((1 << unused) - 1) != 0;
        (!is_wrong).then_some((bytes, unused))
    }
    pub fn oid(&mut self) -> Option<Oid> {
        numbers(self.bytes(OID)?)
    }
    /// A time as seconds since 1970.
    pub fn time(&mut self) -> Option<i64> {
        if let Some(text) = self.bytes(UTC_TIME) {
            return moment(text, 2);
        }
        moment(self.bytes(TIME)?, 4)
    }
}

/// The numbers of an object identifier, each of at most 31 bits.
pub fn numbers(bytes: &[u8]) -> Option<Oid> {
    let mut found = Vec::new();
    let (mut number, mut length) = (0_i64, 0);
    for byte in bytes {
        if length == 0 && *byte == 0x80 || number >= 1 << 24 {
            return None;
        }
        number = number << 7 | i64::from(byte & 0x7f);
        length += 1;
        if byte & 0x80 == 0 {
            if found.is_empty() {
                let first = (number / 40).min(2);
                found.push(first);
                number -= first * 40;
            }
            found.push(number);
            (number, length) = (0, 0);
        }
    }
    (length == 0 && !found.is_empty()).then_some(found)
}

/// A time with a year of this many digits.
fn moment(text: &[u8], digits: usize) -> Option<i64> {
    let text = std::str::from_utf8(text).ok()?;
    let split = text.find(|c: char| !c.is_ascii_digit())?;
    let (date, zone) = text.split_at(split);
    // Go reads a short year without seconds too.
    let has_seconds = date.len() == digits + 10;
    if !has_seconds && (digits != 2 || date.len() != digits + 8) {
        return None;
    }
    let part = |from: usize| date.get(from..from + 2)?.parse::<u8>().ok();
    let mut year: i32 = date[..digits].parse().ok()?;
    if digits == 2 {
        year += if year >= 50 { 1900 } else { 2000 };
    }
    let month = Month::try_from(part(digits)?).ok()?;
    let day = Date::from_calendar_date(year, month, part(digits + 2)?).ok()?;
    let second = if has_seconds { part(digits + 8)? } else { 0 };
    let time = Time::from_hms(part(digits + 4)?, part(digits + 6)?, second).ok()?;
    let offset = match zone.as_bytes() {
        b"Z" => UtcOffset::UTC,
        [sign @ (b'+' | b'-'), digits @ ..] if digits.len() == 4 => {
            let number: i32 = zone[1..].parse().ok()?;
            let seconds = (number / 100 * 60 + number % 100) * 60;
            if seconds == 0 || !digits.iter().all(u8::is_ascii_digit) {
                return None;
            }
            UtcOffset::from_whole_seconds(if *sign == b'-' { -seconds } else { seconds }).ok()?
        }
        _ => return None,
    };
    Some(OffsetDateTime::new_in_offset(day, time, offset).unix_timestamp())
}

pub fn element(tag: u8, content: &[u8]) -> Vec<u8> {
    let mut made = vec![tag];
    let length = content.len();
    if length < 0x80 {
        made.push(length as u8);
    } else {
        let digits = length.to_be_bytes();
        let digits = &digits[digits.iter().take_while(|b| **b == 0).count()..];
        made.push(0x80 | digits.len() as u8);
        made.extend_from_slice(digits);
    }
    made.extend_from_slice(content);
    made
}
pub fn sequence(parts: &[Vec<u8>]) -> Vec<u8> {
    element(SEQUENCE, &parts.concat())
}
/// The elements of a set go by their bytes.
pub fn set(mut parts: Vec<Vec<u8>>) -> Vec<u8> {
    parts.sort();
    element(SET, &parts.concat())
}
/// A positive integer of these bytes.
pub fn unsigned(bytes: &[u8]) -> Vec<u8> {
    let bytes = magnitude(bytes);
    let sign: &[u8] = if bytes.first().is_none_or(|b| b & 0x80 != 0) {
        &[0]
    } else {
        &[]
    };
    element(INTEGER, &[sign, bytes].concat())
}
/// The bytes of a number without the zeros before it.
pub fn magnitude(bytes: &[u8]) -> &[u8] {
    &bytes[bytes.iter().take_while(|b| **b == 0).count()..]
}
pub fn count(number: i64) -> Vec<u8> {
    unsigned(&number.unsigned_abs().to_be_bytes())
}
pub fn bit_string(bytes: &[u8], unused: u8) -> Vec<u8> {
    element(BITS, &[&[unused], bytes].concat())
}
pub fn oid(numbers: &[i64]) -> Vec<u8> {
    let [first, second, rest @ ..] = numbers else {
        return element(OID, &[]);
    };
    let mut content = Vec::new();
    let all = std::iter::once(i128::from(*first) * 40 + i128::from(*second));
    for number in all.chain(rest.iter().map(|n| i128::from(*n))) {
        let digits = (1..10).take_while(|i| number >> (7 * i) > 0).count();
        content.extend((0..=digits).rev().map(|i| {
            let more = if i > 0 { 0x80 } else { 0 };
            more | (number >> (7 * i)) as u8 & 0x7f
        }));
    }
    element(OID, &content)
}
/// A text as the shortest type that has its characters.
pub fn text(value: &str) -> Vec<u8> {
    let is_plain = |b: u8| b.is_ascii_alphanumeric() || b" '()+,-./:=?".contains(&b);
    let tag = if value.bytes().all(is_plain) {
        PRINTABLE
    } else {
        UTF8
    };
    element(tag, value.as_bytes())
}
/// A time in seconds. Only a year from 1950 to 2049 has the short form.
pub fn time(seconds: i64) -> Option<Vec<u8>> {
    let t = OffsetDateTime::from_unix_timestamp(seconds).ok()?;
    let rest = format!(
        "{:02}{:02}{:02}{:02}{:02}Z",
        u8::from(t.month()),
        t.day(),
        t.hour(),
        t.minute(),
        t.second()
    );
    Some(match t.year() {
        year @ 1950..2050 => element(UTC_TIME, format!("{:02}{rest}", year % 100).as_bytes()),
        year @ 0..=9999 => element(TIME, format!("{year:04}{rest}").as_bytes()),
        _ => return None,
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::iter::repeat_n;

    #[test]
    fn what_is_written_is_read_and_other_forms_are_not() {
        for size in [0, 127, 128, 255, 256, 70_000] {
            let content: Vec<u8> = repeat_n(7, size).collect();
            let made = element(OCTETS, &content);
            assert_eq!(Reader(&made).bytes(OCTETS), Some(&content[..]));
        }
        for numbers in [
            vec![1, 2, 840, 113549],
            vec![2, 999, 1],
            vec![0, 39, i64::from(i32::MAX)],
        ] {
            assert_eq!(Reader(&oid(&numbers)).oid(), Some(numbers));
        }
        for seconds in [-631_152_000, 0, 1_798_761_600, 2_524_607_999, 2_524_608_000] {
            let made = time(seconds).expect("a time");
            assert_eq!(made[0] == TIME, seconds >= 2_524_608_000);
            assert_eq!(Reader(&made).time(), Some(seconds));
        }
        for number in [0, 1, 127, 128, 65_535] {
            assert_eq!(Reader(&count(number)).number(INTEGER), Some(number));
        }
        assert_eq!(Reader(&[2, 1, 0xff]).number(INTEGER), Some(-1));
        for wrong in [
            &[4, 0x81, 5][..],   // a long form for a short length
            &[4, 0x80],          // a length without an end
            &[4, 3, 1],          // too short
            &[0x1f, 0x81, 1, 0], // a long tag
            &[2, 2, 0, 1],       // an integer with a zero before it
            &[2, 2, 0xff, 0x80], // and one with its sign twice
            &[1, 1, 1],          // a flag that is neither
            &[3, 2, 9, 0],       // nine bits that are none
            &[3, 2, 1, 1],       // and one that is set
            &[6, 2, 0x80, 1],    // a number with a zero before it
            &[6, 1, 0x81],       // and one without an end
        ] {
            let r = Reader(wrong);
            let found = (
                r.clone().integer(INTEGER),
                r.clone().bytes(OCTETS),
                r.clone().oid(),
            );
            assert_eq!(found, (None, None, None), "{wrong:?}");
            assert_eq!(
                (r.clone().flag(), r.clone().bits()),
                (None, None),
                "{wrong:?}"
            );
        }
        for (text, seconds) in [
            ("700101000000Z", Some(0)),
            ("7001010000Z", Some(0)),
            ("700101010000+0100", Some(0)),
            ("700101000000+0000", None),
            ("700101000000", None),
            ("701301000000Z", None),
            ("19700101000000Z", None),
        ] {
            assert_eq!(
                Reader(&element(UTC_TIME, text.as_bytes())).time(),
                seconds,
                "{text}"
            );
        }
    }
}
