//! Bounded, duplicate-free JSON preflight for local service policies.
use serde::de::{self, DeserializeSeed, MapAccess, SeqAccess, Visitor};
use std::{
    collections::{BTreeMap, BTreeSet},
    fmt,
};
/// Whether a text is a JSON object with these members alone. No object in it
/// repeats a member.
pub fn members(data: &[u8], allowed: &[&str]) -> bool {
    let mut decoder = serde_json::Deserializer::from_slice(data);
    let unique = Unique::<32, true>(0).deserialize(&mut decoder).is_ok() && decoder.end().is_ok();
    let fields = serde_json::from_slice::<BTreeMap<String, de::IgnoredAny>>(data);
    unique && fields.is_ok_and(|fields| fields.keys().all(|name| allowed.contains(&name.as_str())))
}

/// `LIMIT` is the deepest nesting that the service accepts, and `NULL` is
/// whether it accepts null.
pub(crate) struct Unique<const LIMIT: u8 = 32, const NULL: bool = false>(pub(crate) u8);
type Parsed<T, E> = std::result::Result<T, E>;
impl<'de, const LIMIT: u8, const NULL: bool> DeserializeSeed<'de> for Unique<LIMIT, NULL> {
    type Value = ();
    fn deserialize<D: de::Deserializer<'de>>(self, decoder: D) -> Parsed<(), D::Error> {
        if self.0 > LIMIT {
            return Err(de::Error::custom("JSON nesting exceeds simulator limit"));
        }
        decoder.deserialize_any(self)
    }
}

impl<'de, const LIMIT: u8, const NULL: bool> Visitor<'de> for Unique<LIMIT, NULL> {
    type Value = ();
    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("a non-null JSON value")
    }
    fn visit_unit<E: de::Error>(self) -> Parsed<(), E> {
        if NULL {
            return Ok(());
        }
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
        while seq.next_element_seed(Self(self.0 + 1))?.is_some() {}
        Ok(())
    }
    fn visit_map<M: MapAccess<'de>>(self, mut map: M) -> Parsed<(), M::Error> {
        let mut names = BTreeSet::new();
        while let Some(name) = map.next_key::<String>()? {
            if !names.insert(name.clone()) {
                return Err(de::Error::custom(format!("duplicate field {name}")));
            }
            map.next_value_seed(Self(self.0 + 1))?;
        }
        Ok(())
    }
}
