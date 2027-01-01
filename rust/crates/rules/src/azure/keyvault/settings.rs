//! What a request can set at a version, besides its value or key.
use super::{Kind, Result, Use, bad, forbidden};
use alloc::{collections::BTreeMap, format, string::String, vec::Vec};

const MAX_VALUE: usize = 25 << 10;
const MAX_CONTENT_TYPE: usize = 255;
const MAX_TAGS: usize = 15;
/// The end of the year 9999.
const MAX_TIME: i64 = 253_402_300_799;

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Settings {
    pub enabled: bool,
    pub nbf: Option<i64>,
    pub exp: Option<i64>,
    pub content_type: Option<String>,
    pub tags: BTreeMap<String, String>,
    /// What a key may do. A secret has none.
    pub operations: Vec<String>,
}

impl Default for Settings {
    fn default() -> Self {
        Self {
            enabled: true,
            nbf: None,
            exp: None,
            content_type: None,
            tags: BTreeMap::new(),
            operations: Vec::new(),
        }
    }
}

/// The attributes of a request. Those that are only shown are accepted and
/// ignored, so that a client can send back what it read.
#[derive(Clone, Debug, Default)]
pub struct Attributes {
    pub enabled: Option<bool>,
    pub nbf: Option<i64>,
    pub exp: Option<i64>,
    pub exportable: Option<bool>,
}

/// A tag without a value is None.
pub type Tags = BTreeMap<String, Option<String>>;

pub fn check_value(value: &str) -> Result<()> {
    if value.len() > MAX_VALUE {
        return Err(bad("The value of a secret has at most 25 KB."));
    }
    Ok(())
}

pub fn check_content_type(value: Option<&str>) -> Result<()> {
    if value.is_some_and(|text| text.chars().count() > MAX_CONTENT_TYPE) {
        return Err(bad(format!(
            "A content type has at most {MAX_CONTENT_TYPE} characters."
        )));
    }
    Ok(())
}

impl Settings {
    /// Change what the request names, and nothing else. Tags are replaced as a
    /// whole.
    pub fn apply(mut self, kind: Kind, a: &Attributes, tags: Option<Tags>) -> Result<Self> {
        if a.exportable.is_some_and(|yes| yes || kind != Kind::Keys) {
            return Err(bad("The simulator has no exportable keys."));
        }
        if [a.nbf, a.exp]
            .iter()
            .flatten()
            .any(|at| !(0..=MAX_TIME).contains(at))
        {
            return Err(bad("The times nbf and exp are seconds since 1970."));
        }
        self.enabled = a.enabled.unwrap_or(self.enabled);
        self.nbf = a.nbf.or(self.nbf);
        self.exp = a.exp.or(self.exp);
        let Some(tags) = tags else {
            return Ok(self);
        };
        if tags.len() > MAX_TAGS {
            return Err(bad(format!("There are at most {MAX_TAGS} tags.")));
        }
        let limit = match kind {
            Kind::Secrets => 512,
            Kind::Keys => 256,
        };
        self.tags = tags
            .into_iter()
            .map(|(name, value)| {
                value
                    .filter(|value| {
                        !name.is_empty()
                            && name.chars().count() <= limit
                            && value.chars().count() <= limit
                    })
                    .map(|value| (name, value))
            })
            .collect::<Option<_>>()
            .ok_or_else(|| {
                bad(format!(
                    "The name and the value of a tag are texts of at most {limit} characters."
                ))
            })?;
        Ok(self)
    }

    /// A secret can be read before nbf and after exp, which only inform.
    pub fn readable(&self) -> Result<()> {
        if !self.enabled {
            return Err(forbidden(
                "SecretDisabled",
                "Operation get is not allowed on a disabled secret.",
            ));
        }
        Ok(())
    }

    /// Whether a key may do the operation now. What an expired key protected
    /// can still be read and checked with it.
    pub fn usable(&self, operation: Use, now: i64) -> Result<()> {
        let name = operation.name();
        let refuse =
            |inner, why: &str| Err(forbidden(inner, format!("Operation {name} is {why}.")));
        if !self.enabled {
            return refuse("KeyDisabled", "not allowed on a disabled key");
        }
        if !self.operations.iter().any(|able| able == name) {
            return refuse("KeyOperationForbidden", "not permitted on this key");
        }
        if matches!(operation, Use::Decrypt | Use::Unwrap | Use::Verify) {
            return Ok(());
        }
        if self.nbf.is_some_and(|nbf| now < nbf) {
            return refuse(
                "KeyNotYetValid",
                "not allowed on a key that is not yet valid",
            );
        }
        if self.exp.is_some_and(|exp| now >= exp) {
            return refuse("KeyExpired", "not allowed on an expired key");
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::borrow::ToOwned;

    fn tags(name: &str, value: Option<&str>) -> Option<Tags> {
        Some([(name.to_owned(), value.map(str::to_owned))].into())
    }

    #[test]
    fn a_request_changes_only_what_it_names() {
        let first = Settings::default()
            .apply(
                Kind::Keys,
                &Attributes {
                    nbf: Some(1),
                    exp: Some(MAX_TIME),
                    exportable: Some(false),
                    ..Default::default()
                },
                tags("a", Some("b")),
            )
            .unwrap();
        let off = Attributes {
            enabled: Some(false),
            ..Default::default()
        };
        let second = first.clone().apply(Kind::Keys, &off, None).unwrap();
        assert_eq!(
            second,
            Settings {
                enabled: false,
                ..first.clone()
            }
        );
        let none = Attributes::default();
        let cleared = first.apply(Kind::Keys, &none, Some(Tags::new())).unwrap();
        assert!(cleared.tags.is_empty() && cleared.nbf == Some(1));
        let long = "é".repeat(257);
        for (kind, given, fits) in [
            (Kind::Secrets, tags(&long, Some(&long)), true),
            (Kind::Keys, tags(&long, Some("")), false),
            (Kind::Keys, tags("a", Some(&long)), false),
            (Kind::Keys, tags("a", None), false),
            (Kind::Keys, tags("", Some("")), false),
        ] {
            let result = Settings::default().apply(kind, &none, given);
            assert_eq!(result.is_ok(), fits);
        }
        for (enabled, nbf, exportable) in [(None, Some(-1), None), (None, None, Some(false))] {
            let a = Attributes {
                enabled,
                nbf,
                exp: None,
                exportable,
            };
            assert!(Settings::default().apply(Kind::Secrets, &a, None).is_err());
        }
    }

    #[test]
    fn an_expired_key_still_reads_and_checks() {
        let key = Settings {
            nbf: Some(10),
            exp: Some(20),
            operations: ["sign", "verify", "decrypt"].map(str::to_owned).into(),
            ..Default::default()
        };
        let inner = |key: &Settings, operation, now| {
            key.usable(operation, now).map_err(|refusal| refusal.inner)
        };
        assert_eq!(inner(&key, Use::Sign, 9), Err("KeyNotYetValid"));
        assert_eq!(inner(&key, Use::Sign, 10), Ok(()));
        assert_eq!(inner(&key, Use::Sign, 20), Err("KeyExpired"));
        assert_eq!(inner(&key, Use::Verify, 20), Ok(()));
        assert_eq!(inner(&key, Use::Decrypt, 9), Ok(()));
        assert_eq!(inner(&key, Use::Wrap, 15), Err("KeyOperationForbidden"));
        let off = Settings {
            enabled: false,
            ..key
        };
        assert_eq!(inner(&off, Use::Verify, 15), Err("KeyDisabled"));
    }
}
