//! Client tokens that Incident Manager and its contacts keep in the document
//! of what a request created.
use tenka_sim_aws_catalog::{
    attach::{Input, text},
    dispatch::Fields,
    raw::{Fault, Raw},
    references::Result,
    store::{Row, fingerprint},
    value::{Canonical, Failure},
};

pub(crate) const TOKEN: &str = "simulatorToken";
const FINGERPRINT: &str = "simulatorFingerprint";

/// The token of a request and the fingerprint of everything else it says.
pub(crate) struct Seal(Option<(String, String)>);

impl Seal {
    pub fn of(input: &Input, member: &str) -> Result<Self> {
        Ok(Self(match input.get(member) {
            Some(Canonical::String(token)) if !token.is_empty() => Some((
                token.clone(),
                fingerprint(input, &[member]).map_err(Failure::from)?,
            )),
            _ => None,
        }))
    }

    pub fn token(&self) -> Option<&str> {
        self.0.as_ref().map(|(token, _)| token.as_str())
    }

    /// What an earlier request with the same token created. The same request
    /// gets it again, and another one is refused.
    pub fn replay(&self, rows: Vec<Row>) -> std::result::Result<Option<Row>, Failure> {
        let Some((token, details)) = &self.0 else {
            return Ok(None);
        };
        let Some(row) = rows
            .into_iter()
            .find(|row| text(&row.document, TOKEN) == token)
        else {
            return Ok(None);
        };
        if text(&row.document, FINGERPRINT) != details {
            return Err(Fault {
                kind: "mismatch".into(),
                message: "The client token was already used with different request details.".into(),
            }
            .into());
        }
        Ok(Some(row))
    }

    pub fn mark(&self, document: &mut Fields) {
        if let Some((token, details)) = &self.0 {
            document.insert(TOKEN.into(), Raw::String(token.clone()));
            document.insert(FINGERPRINT.into(), Raw::String(details.clone()));
        }
    }
}
