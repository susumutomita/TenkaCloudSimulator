//! The registration of a service provider.
use super::secret::{folded, from_base64};
use serde::de::{Deserialize, Deserializer, Error, MapAccess, Visitor};
use serde_json::Value;
use std::fmt;

/// The one service provider that a fixture trusts. Only its public signing
/// certificate crosses this border.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ServiceProvider {
    pub entity_id: String,
    pub acs: String,
    pub signing_certificate_der: Vec<u8>,
    /// Turns on sign-out: a request by redirect, an answer by form. Another
    /// path of the origin that `acs` has, or empty.
    pub logout_acs: String,
}

impl ServiceProvider {
    /// Reads `EntityID`, `ACS`, `SigningCertificateDER` in base64 and
    /// `LogoutACS`. The case of a name does not matter, and another name makes
    /// the registration wrong. `enroll` checks the values.
    pub fn from_json(text: &[u8]) -> Option<Self> {
        let mut readable = String::with_capacity(text.len());
        for part in text.utf8_chunks() {
            readable += part.valid();
            readable.extend(part.invalid().iter().map(|_| char::REPLACEMENT_CHARACTER));
        }
        let Registration(provider) = serde_json::from_str(&readable).ok()?;
        Some(provider)
    }

    fn set(&mut self, name: &str, value: Value) -> Option<()> {
        let field = match folded(name).as_str() {
            "ENTITYID" => &mut self.entity_id,
            "ACS" => &mut self.acs,
            "LOGOUTACS" => &mut self.logout_acs,
            "SIGNINGCERTIFICATEDER" => {
                self.signing_certificate_der = bytes(value)?;
                return Some(());
            }
            _ => return None,
        };
        match value {
            Value::String(text) => *field = text,
            Value::Null => {}
            _ => return None,
        }
        Some(())
    }
}

fn bytes(value: Value) -> Option<Vec<u8>> {
    match value {
        Value::Null => Some(Vec::new()),
        Value::String(text) => from_base64(text.as_bytes()),
        Value::Array(numbers) => numbers
            .iter()
            .map(|n| {
                if n.is_null() {
                    Some(0)
                } else {
                    u8::try_from(n.as_u64()?).ok()
                }
            })
            .collect(),
        _ => None,
    }
}

struct Registration(ServiceProvider);

impl<'de> Deserialize<'de> for Registration {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        struct Members;
        impl<'de> Visitor<'de> for Members {
            type Value = ServiceProvider;
            fn expecting(&self, f: &mut fmt::Formatter) -> fmt::Result {
                f.write_str("a service provider")
            }
            fn visit_unit<E: Error>(self) -> Result<Self::Value, E> {
                Ok(ServiceProvider::default())
            }
            fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<Self::Value, A::Error> {
                let mut provider = ServiceProvider::default();
                while let Some((name, value)) = map.next_entry::<String, Value>()? {
                    provider
                        .set(&name, value)
                        .ok_or_else(|| A::Error::custom("an unknown name or a wrong value"))?;
                }
                Ok(provider)
            }
        }
        deserializer.deserialize_any(Members).map(Self)
    }
}
