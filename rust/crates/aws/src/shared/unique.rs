//! Bounded, duplicate-free JSON preflight for local service policies.
use serde::de::{self, DeserializeSeed, MapAccess, SeqAccess, Visitor};
use std::{collections::BTreeSet, fmt};
/// `LIMIT` is the deepest nesting that the service accepts.
pub(crate) struct Unique<const LIMIT: u8>(pub(crate) u8);
type Parsed<T, E> = std::result::Result<T, E>;
impl<'de, const LIMIT: u8> DeserializeSeed<'de> for Unique<LIMIT> {
    type Value = ();
    fn deserialize<D: de::Deserializer<'de>>(self, decoder: D) -> Parsed<(), D::Error> {
        if self.0 > LIMIT {
            return Err(de::Error::custom("JSON nesting exceeds simulator limit"));
        }
        decoder.deserialize_any(self)
    }
}

impl<'de, const LIMIT: u8> Visitor<'de> for Unique<LIMIT> {
    type Value = ();
    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("a non-null JSON value")
    }
    fn visit_unit<E: de::Error>(self) -> Parsed<(), E> {
        Err(de::Error::custom("null values are unsupported"))
    }
    fn visit_str<E>(self, _: &str) -> Parsed<(), E> {
        Ok(())
    }
    fn visit_bool<E>(self, _: bool) -> Parsed<(), E> {
        Ok(())
    }
    fn visit_i64<E>(self, _: i64) -> Parsed<(), E> {
        Ok(())
    }
    fn visit_u64<E>(self, _: u64) -> Parsed<(), E> {
        Ok(())
    }
    fn visit_f64<E>(self, _: f64) -> Parsed<(), E> {
        Ok(())
    }
    fn visit_seq<S: SeqAccess<'de>>(self, mut seq: S) -> Parsed<(), S::Error> {
        while seq
            .next_element_seed(Unique::<LIMIT>(self.0 + 1))?
            .is_some()
        {}
        Ok(())
    }
    fn visit_map<M: MapAccess<'de>>(self, mut map: M) -> Parsed<(), M::Error> {
        let mut names = BTreeSet::new();
        while let Some(name) = map.next_key::<String>()? {
            if !names.insert(name.clone()) {
                return Err(de::Error::custom(format!("duplicate field {name}")));
            }
            map.next_value_seed(Unique::<LIMIT>(self.0 + 1))?;
        }
        Ok(())
    }
}
