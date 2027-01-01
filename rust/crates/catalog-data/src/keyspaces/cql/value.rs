//! The values that the terms of a statement stand for.
use super::{
    clock,
    encoding::{MAX_DIGITS, Part},
    number::Whole,
    statement::{Kind, Term},
    store::too_large,
    table::MAX_ROW,
    types::{Scalar, Shape, Type},
    wire::{Bound, Refusal, Shown, quoted},
};
use std::{net::IpAddr, sync::Arc};

/// Hundreds of nanoseconds from 1582-10-15 to 1970-01-01.
const GREGORIAN: u64 = 0x01b2_1dd2_1381_4000;

/// What the terms of a statement are evaluated with.
pub struct Env<'m> {
    pub values: Vec<Bound<'m>>,
    /// Nanoseconds since 1970 began.
    pub now: i128,
    pub random: &'m dyn Fn(&mut [u8]) -> Result<(), Refusal>,
}
impl Env<'_> {
    pub fn seconds(&self) -> i64 {
        self.now.div_euclid(1_000_000_000) as i64
    }
}

/// The terms of a literal with their places in the value, and the number of its
/// places.
type Elements<'t> = (Vec<(usize, &'t Term)>, usize);

/// What is known about the terms of a statement before any value is.
pub struct Notes<'n> {
    /// The columns that the bind markers stand for.
    pub marks: &'n mut [Option<Shown>],
    /// Fields that literals of user-defined types leave out.
    pub omitted: usize,
}

impl Type {
    /// Check a term, and note the type of every bind marker in it.
    pub fn assign(
        self: &Arc<Self>,
        term: &Term,
        name: &str,
        notes: &mut Notes<'_>,
    ) -> Result<(), Refusal> {
        if term.kind == Kind::Marker {
            let name = if term.text.is_empty() {
                name
            } else {
                &term.text
            };
            if let Some(mark) = notes.marks.get_mut(term.marker) {
                *mark = Some(Shown::new(name, self));
            }
            return Ok(());
        }
        if term.items.is_empty() || self.is_scalar() || term.kind == Kind::Call {
            let env = Env {
                values: Vec::new(),
                now: 0,
                random: &|_| Ok(()),
            };
            return self.value(term, &env).map(|_| ());
        }
        let (elements, places) = self.elements(term)?;
        // A field that a literal leaves out is null in the value. These are the
        // only bytes of a row that the text of a statement does not have.
        notes.omitted += places - elements.len();
        if 4 * notes.omitted > MAX_ROW {
            return Err(too_large());
        }
        for (place, term) in elements {
            self.item(place).assign(term, name, notes)?;
        }
        Ok(())
    }

    fn elements<'t>(&self, term: &'t Term) -> Result<Elements<'t>, Refusal> {
        let own = match (&self.shape, term.kind) {
            (Shape::List, Kind::List) | (Shape::Set, Kind::Set) | (Shape::Map, Kind::Pairs) => true,
            (Shape::Map, Kind::Set) => term.items.is_empty(),
            (Shape::Tuple, Kind::Tuple) => term.items.len() <= self.items.len(),
            _ => false,
        };
        if own {
            return Ok((term.items.iter().enumerate().collect(), term.items.len()));
        }
        let (Shape::Defined(defined), Kind::Pairs) = (&self.shape, term.kind) else {
            return Err(Refusal::invalid(format!(
                "Invalid literal for the type {self}."
            )));
        };
        let mut given = vec![false; self.items.len()];
        let (mut elements, mut places) = (Vec::new(), 0);
        for [name, value] in term.items.as_chunks().0 {
            let place = name
                .field()
                .and_then(|name| defined.places.get(&name).copied())
                .filter(|place| !given[*place])
                .ok_or_else(|| {
                    Refusal::invalid(format!(
                        "Invalid field {} of the type {self}.",
                        quoted(&name.text)
                    ))
                })?;
            given[place] = true;
            places = places.max(place + 1);
            elements.push((place, value));
        }
        Ok((elements, places))
    }

    /// Evaluate a term.
    pub fn value(&self, term: &Term, env: &Env<'_>) -> Result<Part, Refusal> {
        if term.kind == Kind::Marker {
            let bound = env.values.get(term.marker).copied().unwrap_or_default();
            if bound.unset {
                return Err(Refusal::unset());
            }
            return self.check(bound.data);
        }
        if term.is_null() {
            return Ok(None);
        }
        if term.kind == Kind::Call {
            return self.call(term, env).map(Some);
        }
        if let Shape::Scalar(scalar) = self.shape {
            let value = constant(scalar, term).ok_or_else(|| {
                Refusal::invalid(format!(
                    "Invalid {} constant {} for the type {self}.",
                    term.class(),
                    quoted(&term.text)
                ))
            })?;
            return self.check(Some(&value));
        }
        let (elements, places) = self.elements(term)?;
        let mut parts = vec![None; places];
        for (place, term) in elements {
            parts[place] = self.item(place).value(term, env)?;
        }
        self.compose(parts).map(Some)
    }

    /// Evaluate the functions that the simulator has.
    fn call(&self, term: &Term, env: &Env<'_>) -> Result<Vec<u8>, Refusal> {
        let named = |term: &Term, name| term.text.eq_ignore_ascii_case(name);
        let plain = term.items.is_empty();
        let timed = matches!(term.items.as_slice(), [inner]
            if named(term, "totimestamp") && inner.kind == Kind::Call && named(inner, "now") && inner.items.is_empty());
        if self.is(Scalar::Timestamp) && (timed || plain && named(term, "currenttimestamp")) {
            let millis = env.now.div_euclid(1_000_000) as i64;
            return Ok(millis.to_be_bytes().to_vec());
        }
        if self.is(Scalar::Uuid) && plain && named(term, "uuid") {
            let mut id = [0; 16];
            (env.random)(&mut id)?;
            return Ok(random_uuid(id));
        }
        if (self.is(Scalar::Timeuuid) || self.is(Scalar::Uuid)) && plain && named(term, "now") {
            let ticks = (env.now.div_euclid(100) as u64).wrapping_add(GREGORIAN);
            let mut node = [0; 8];
            (env.random)(&mut node)?;
            node[0] = node[0] & 0x3f | 0x80;
            node[2] |= 1;
            let mut id = (ticks as u32).to_be_bytes().to_vec();
            id.extend_from_slice(&((ticks >> 32) as u16).to_be_bytes());
            id.extend_from_slice(&((ticks >> 48) as u16 & 0x0fff | 0x1000).to_be_bytes());
            id.extend_from_slice(&node);
            return Ok(id);
        }
        Err(Refusal::invalid(format!(
            "The simulator has no function {} for the type {self}; it has uuid(), now(), currentTimestamp() and toTimestamp(now()).",
            quoted(&term.text)
        )))
    }
}

/// Mark the bytes as a UUID of version 4.
pub fn random_uuid(mut id: [u8; 16]) -> Vec<u8> {
    id[6] = id[6] & 0x0f | 0x40;
    id[8] = id[8] & 0x3f | 0x80;
    id.to_vec()
}

fn hex(text: &str) -> Option<Vec<u8>> {
    let digits = text
        .chars()
        .map(|digit| digit.to_digit(16).map(|digit| digit as u8))
        .collect::<Option<Vec<_>>>()?;
    let (pairs, rest) = digits.as_chunks();
    rest.is_empty()
        .then(|| pairs.iter().map(|[high, low]| high << 4 | low).collect())
}

/// Convert a constant to a scalar type.
fn constant(scalar: Scalar, term: &Term) -> Option<Vec<u8>> {
    let text = term.text.as_str();
    let low = |number: i64| number.to_be_bytes()[8 - scalar.width()..].to_vec();
    match term.kind {
        Kind::Text => match scalar {
            Scalar::Text | Scalar::Varchar | Scalar::Ascii => Some(text.as_bytes().to_vec()),
            Scalar::Inet => Some(match text.parse().ok()? {
                IpAddr::V4(address) => address.octets().to_vec(),
                IpAddr::V6(address) => address.octets().to_vec(),
            }),
            Scalar::Date => clock::date(text).map(|days| low(days + (1 << 31))),
            Scalar::Time => clock::time(text).map(|nanos| low(nanos as i64)),
            Scalar::Timestamp => clock::timestamp(text).map(low),
            _ => None,
        },
        Kind::Blob if scalar == Scalar::Blob => hex(text),
        Kind::Uuid if matches!(scalar, Scalar::Uuid | Scalar::Timeuuid) => {
            hex(&text.replace('-', ""))
        }
        Kind::Word | Kind::Integer | Kind::Number => match scalar {
            Scalar::Boolean if term.kind == Kind::Word => ["false", "true"]
                .iter()
                .position(|word| text.eq_ignore_ascii_case(word))
                .map(|place| vec![place as u8]),
            Scalar::Float | Scalar::Double => {
                let named = ["nan", "infinity", "-infinity"]
                    .iter()
                    .any(|word| text.eq_ignore_ascii_case(word));
                if term.kind == Kind::Word && !named {
                    return None;
                }
                if scalar == Scalar::Float {
                    Some(text.parse::<f32>().ok()?.to_be_bytes().to_vec())
                } else {
                    Some(text.parse::<f64>().ok()?.to_be_bytes().to_vec())
                }
            }
            Scalar::Decimal if term.kind != Kind::Word => decimal(text),
            _ if term.kind == Kind::Integer => integer(scalar, text).map(|number| match number {
                Integer::Any(number) => number.write(),
                Integer::Fixed(number) => low(number),
            }),
            _ => None,
        },
        _ => None,
    }
}

enum Integer {
    Any(Whole),
    Fixed(i64),
}
fn integer(scalar: Scalar, text: &str) -> Option<Integer> {
    Some(match scalar {
        Scalar::Varint if text.len() <= 2 * MAX_DIGITS => Integer::Any(Whole::parse(text)?),
        Scalar::Bigint | Scalar::Timestamp | Scalar::Time => Integer::Fixed(text.parse().ok()?),
        Scalar::Int => Integer::Fixed(text.parse::<i32>().ok()?.into()),
        Scalar::Smallint => Integer::Fixed(text.parse::<i16>().ok()?.into()),
        Scalar::Tinyint => Integer::Fixed(text.parse::<i8>().ok()?.into()),
        // Days, with 2^31 for 1970-01-01.
        Scalar::Date if !text.starts_with('-') => Integer::Fixed(text.parse::<u32>().ok()?.into()),
        _ => return None,
    })
}

/// The scale and the unscaled value of a number. None when it is too long.
fn decimal(text: &str) -> Option<Vec<u8>> {
    let (mantissa, exponent) = text.split_once(['e', 'E']).unwrap_or((text, "0"));
    let (whole, fraction) = mantissa.split_once('.').unwrap_or((mantissa, ""));
    if mantissa.len() > 2 * MAX_DIGITS {
        return None;
    }
    let shift = i64::from(exponent.parse::<i32>().ok()?);
    let scale = i32::try_from(fraction.len() as i64 - shift).ok()?;
    let unscaled = Whole::parse(&format!("{whole}{fraction}"))?;
    Some([&scale.to_be_bytes()[..], &unscaled.write()].concat())
}
