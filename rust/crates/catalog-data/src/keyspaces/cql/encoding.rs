//! Values in the encoding of the native protocol. Each value has one encoding
//! here, so equal values are equal bytes.
use super::{
    number::Whole,
    types::{Scalar, Shape, Type},
    wire::Refusal,
};

/// Bytes of a varint, or of the unscaled value of a decimal.
pub const MAX_DIGITS: usize = 128;
const DAY: u64 = 86_400_000_000_000;

/// A part of a value. None is null.
pub type Part = Option<Vec<u8>>;

fn count(bytes: &[u8]) -> Option<(i64, &[u8])> {
    let (head, rest) = bytes.split_first_chunk::<4>()?;
    Some((i64::from(i32::from_be_bytes(*head)), rest))
}

impl Type {
    /// The parts of a value. A collection starts with the number of its
    /// elements. A tuple or a user-defined type may end before its last part.
    fn split<'b>(&self, mut bytes: &'b [u8]) -> Option<Vec<Option<&'b [u8]>>> {
        let stride = self.stride();
        let mut most = self.items.len();
        if stride > 0 {
            let (elements, rest) = count(bytes)?;
            bytes = rest;
            most = usize::try_from(elements).ok()?.checked_mul(stride)?;
            if most > bytes.len() / 4 {
                return None; // a part has four bytes at least
            }
        }
        let mut parts = Vec::with_capacity(most.min(bytes.len() / 4));
        while parts.len() < most && !bytes.is_empty() {
            let (size, rest) = count(bytes)?;
            bytes = rest;
            parts.push(match usize::try_from(size) {
                Ok(size) => {
                    let (part, rest) = bytes.split_at_checked(size)?;
                    bytes = rest;
                    Some(part)
                }
                Err(_) => None,
            });
        }
        (bytes.is_empty() && (stride == 0 || parts.len() == most)).then_some(parts)
    }

    /// Write what `split` reads.
    pub fn join<P: AsRef<[u8]>>(&self, parts: &[Option<P>]) -> Vec<u8> {
        let size = |part: &Option<P>| 4 + part.as_ref().map_or(0, |part| part.as_ref().len());
        let mut out = Vec::with_capacity(4 + parts.iter().map(size).sum::<usize>());
        if let Some(elements) = parts.len().checked_div(self.stride()) {
            out.extend_from_slice(&(elements as u32).to_be_bytes());
        }
        for part in parts {
            match part {
                Some(part) => {
                    let part = part.as_ref();
                    out.extend_from_slice(&(part.len() as u32).to_be_bytes());
                    out.extend_from_slice(part);
                }
                None => out.extend_from_slice(&u32::MAX.to_be_bytes()),
            }
        }
        out
    }

    /// The one encoding of a value that a client sent.
    pub fn check(&self, value: Option<&[u8]>) -> Result<Part, Refusal> {
        let Some(bytes) = value else {
            return Ok(None);
        };
        match self.checked(bytes)? {
            Some(value) => Ok(Some(value)),
            None => Err(Refusal::invalid(format!(
                "Invalid value for the type {self}."
            ))),
        }
    }

    /// None when the bytes are no value of the type.
    fn checked(&self, bytes: &[u8]) -> Result<Part, Refusal> {
        let Shape::Scalar(scalar) = self.shape else {
            let Some(parts) = self.split(bytes) else {
                return Ok(None);
            };
            let parts = parts
                .into_iter()
                .enumerate()
                .map(|(place, part)| self.item(place).check(part))
                .collect::<Result<Vec<_>, _>>()?;
            return self.compose(parts).map(Some);
        };
        if scalar.width() > 0 && bytes.len() != scalar.width() {
            return Ok(None);
        }
        let fits = match scalar {
            Scalar::Text | Scalar::Varchar => std::str::from_utf8(bytes).is_ok(),
            Scalar::Ascii => bytes.is_ascii(),
            Scalar::Boolean => return Ok(Some(vec![u8::from(bytes[0] != 0)])),
            Scalar::Float => {
                if float(bytes).is_nan() {
                    return Ok(Some(vec![0x7f, 0xc0, 0, 0]));
                }
                true
            }
            Scalar::Double => {
                if double(bytes).is_nan() {
                    return Ok(Some(vec![0x7f, 0xf8, 0, 0, 0, 0, 0, 0]));
                }
                true
            }
            Scalar::Time => unsigned(bytes) < DAY,
            Scalar::Timeuuid => bytes[6] >> 4 == 1,
            Scalar::Inet => matches!(bytes.len(), 4 | 16),
            Scalar::Varint => {
                if bytes.is_empty() || bytes.len() > MAX_DIGITS {
                    return Ok(None);
                }
                let number = Whole::read(bytes);
                if number.exceeds(38) {
                    return Err(Refusal::invalid("A varint is between -10^38 and 10^38."));
                }
                return Ok(Some(number.write()));
            }
            Scalar::Decimal => {
                if bytes.len() < 5 || bytes.len() > MAX_DIGITS + 4 {
                    return Ok(None);
                }
                let (scale, unscaled) = bytes.split_at(4);
                return Ok(Some([scale, &Whole::read(unscaled).write()].concat()));
            }
            _ => true,
        };
        Ok(fits.then(|| bytes.to_vec()))
    }

    /// The one encoding of a value, from those of its parts.
    pub fn compose(&self, mut parts: Vec<Part>) -> Result<Vec<u8>, Refusal> {
        let stride = self.stride();
        if stride == 0 {
            // Readers take what is missing at the end for null.
            while parts.last().is_some_and(Option::is_none) {
                parts.pop();
            }
        } else if parts.iter().any(Option::is_none) {
            return Err(Refusal::invalid(
                "null is not supported inside collections.",
            ));
        }
        if matches!(self.shape, Shape::Set | Shape::Map) {
            parts = self.sorted(parts, stride);
        }
        Ok(self.join(&parts))
    }

    /// The elements of a set or the entries of a map in their order. Of two
    /// entries with the same key the last one stays.
    fn sorted(&self, mut parts: Vec<Part>, stride: usize) -> Vec<Part> {
        let mut keys = parts
            .iter()
            .step_by(stride)
            .enumerate()
            .map(|(place, part)| {
                let mut key = Vec::new();
                self.item(0)
                    .order(&mut key, part.as_deref().unwrap_or_default());
                (key, place)
            })
            .collect::<Vec<_>>();
        keys.sort_unstable();
        let mut out = Vec::with_capacity(parts.len());
        for (i, (key, place)) in keys.iter().enumerate() {
            if keys.get(i + 1).is_none_or(|(next, _)| next != key) {
                let entry = place * stride..(place + 1) * stride;
                out.extend(parts[entry].iter_mut().map(Option::take));
            }
        }
        out
    }

    /// Append bytes that compare as Cassandra compares the values of the type.
    /// No value's bytes are the start of another value's, so the bytes of
    /// several columns can follow each other.
    pub fn order(&self, out: &mut Vec<u8>, value: &[u8]) {
        let Shape::Scalar(scalar) = self.shape else {
            for (place, part) in self.split(value).unwrap_or_default().iter().enumerate() {
                match part {
                    Some(part) => {
                        out.push(2);
                        self.item(place).order(out, part);
                    }
                    None => out.push(1),
                }
            }
            out.push(0); // the shorter value comes first
            return;
        };
        let start = out.len();
        match scalar {
            Scalar::Bigint
            | Scalar::Counter
            | Scalar::Int
            | Scalar::Smallint
            | Scalar::Tinyint
            | Scalar::Time
            | Scalar::Timestamp => {
                out.extend_from_slice(value);
                flip_sign(&mut out[start..]);
            }
            Scalar::Date | Scalar::Boolean => out.extend_from_slice(value),
            Scalar::Float | Scalar::Double => {
                out.extend_from_slice(value);
                let number = &mut out[start..];
                if number.first().is_some_and(|byte| byte & 0x80 != 0) {
                    flip(number);
                } else {
                    flip_sign(number);
                }
            }
            Scalar::Uuid | Scalar::Timeuuid => order_uuid(out, value, scalar == Scalar::Uuid),
            Scalar::Varint => {
                let number = Whole::read(value);
                out.push(0x80 + number.magnitude.len() as u8);
                out.extend_from_slice(&number.magnitude);
                if number.negative {
                    flip(&mut out[start..]);
                }
            }
            Scalar::Decimal => {
                order_decimal(out, value);
                if value.get(4).is_some_and(|byte| byte & 0x80 != 0) {
                    flip(&mut out[start..]);
                }
            }
            Scalar::Text | Scalar::Varchar | Scalar::Ascii | Scalar::Blob | Scalar::Inet => {
                for byte in value {
                    out.push(*byte);
                    if *byte == 0 {
                        out.push(0xff);
                    }
                }
                out.extend_from_slice(&[0, 0]);
            }
        }
    }
}

fn flip(bytes: &mut [u8]) {
    for byte in bytes {
        *byte = !*byte;
    }
}
fn flip_sign(bytes: &mut [u8]) {
    if let Some(first) = bytes.first_mut() {
        *first ^= 0x80;
    }
}
fn float(bytes: &[u8]) -> f32 {
    f32::from_be_bytes(bytes.try_into().unwrap_or_default())
}
fn double(bytes: &[u8]) -> f64 {
    f64::from_be_bytes(bytes.try_into().unwrap_or_default())
}
pub fn unsigned(bytes: &[u8]) -> u64 {
    bytes
        .iter()
        .fold(0, |number, byte| number << 8 | u64::from(*byte))
}

/// The version first when versions can differ, then the time of a version 1
/// with its high bits first.
fn order_uuid(out: &mut Vec<u8>, value: &[u8], versions: bool) {
    let Some((time, rest)) = value.split_at_checked(8) else {
        return;
    };
    let version = time[6] >> 4;
    if versions {
        out.push(version);
    }
    if version == 1 {
        for part in [&time[6..], &time[4..6], &time[..4]] {
            out.extend_from_slice(part);
        }
    } else {
        out.extend_from_slice(time);
    }
    if versions {
        out.extend_from_slice(rest);
    } else {
        // Cassandra compares these bytes as signed.
        out.extend(rest.iter().map(|byte| byte ^ 0x80));
    }
}

/// The exponent of the first digit, then the digits. The caller turns the
/// bytes of a negative number around.
fn order_decimal(out: &mut Vec<u8>, value: &[u8]) {
    let Some((scale, unscaled)) = count(value) else {
        return;
    };
    let digits = Whole::read(unscaled).digits();
    if digits.is_empty() {
        out.push(0x80);
        return;
    }
    let exponent = digits.len() as i64 - scale;
    out.push(0x81);
    out.extend_from_slice(&((exponent as u64) ^ (1 << 63)).to_be_bytes());
    out.extend_from_slice(digits.trim_end_matches('0').as_bytes());
    out.push(0);
}
