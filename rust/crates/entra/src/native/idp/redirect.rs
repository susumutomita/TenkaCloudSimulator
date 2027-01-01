//! Messages that a browser brings in the query of an address.
use super::{
    document::RSA_SHA256,
    secret::from_base64,
    web::{Pairs, pairs, single, unescape},
};
use flate2::{Decompress, FlushDecompress, Status};

/// The longest document of a request.
pub const LONGEST: usize = 12 << 10;

/// A request with a detached signature over the query as it was sent.
/// <https://docs.oasis-open.org/security/saml/v2.0/saml-bindings-2.0-os.pdf>,
/// section 3.4.4.1.
pub struct Signed {
    pub document: Vec<u8>,
    pub relay: String,
    pub content: Vec<u8>,
    pub signature: Vec<u8>,
}

impl Signed {
    /// Reads a query that has the request, the algorithm and the signature
    /// exactly once, at most a short relay state, and nothing else.
    pub fn read(query: &str, relay_required: bool) -> Option<Self> {
        let parts = pairs(query.as_bytes())?;
        let known = |name: &[u8]| {
            matches!(
                name,
                b"SAMLRequest" | b"SigAlg" | b"Signature" | b"RelayState"
            )
        };
        if !parts
            .iter()
            .all(|(name, value)| known(name) && !value.is_empty())
        {
            return None;
        }
        let relay = match single(&parts, "RelayState") {
            Some(relay) if relay.len() > 80 || !relay.iter().all(u8::is_ascii_graphic) => {
                return None;
            }
            Some(relay) => String::from_utf8_lossy(relay).into_owned(),
            None if relay_required || has(&parts, "RelayState") => return None,
            None => String::new(),
        };
        if single(&parts, "SigAlg")? != RSA_SHA256.as_bytes() {
            return None;
        }
        let (document, _) = inflate(&from_base64(single(&parts, "SAMLRequest")?)?)?;
        Some(Self {
            document,
            relay,
            content: signed_content(query)?,
            signature: from_base64(single(&parts, "Signature")?)?,
        })
    }
}

pub fn has(parts: &Pairs, name: &str) -> bool {
    parts.iter().any(|(n, _)| n == name.as_bytes())
}

/// The signature covers the values as they were written, in this order.
fn signed_content(query: &str) -> Option<Vec<u8>> {
    let mut content = Vec::new();
    for wanted in ["SAMLRequest", "RelayState", "SigAlg"] {
        let raw = query.split('&').find_map(|pair| {
            let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
            (unescape(name.as_bytes())? == wanted.as_bytes()).then_some(value)
        });
        let Some(raw) = raw else { continue };
        if !content.is_empty() {
            content.push(b'&');
        }
        content.extend_from_slice(wanted.as_bytes());
        content.push(b'=');
        content.extend_from_slice(raw.as_bytes());
    }
    Some(content)
}

/// Gives the document, and how many bytes follow its compressed form.
pub fn inflate(packed: &[u8]) -> Option<(Vec<u8>, usize)> {
    let mut document = Vec::with_capacity(LONGEST + 1);
    let mut state = Decompress::new(false);
    let status = state
        .decompress_vec(packed, &mut document, FlushDecompress::Finish)
        .ok()?;
    let read = usize::try_from(state.total_in()).ok()?;
    (status == Status::StreamEnd && document.len() <= LONGEST)
        .then(|| (document, packed.len() - read))
}
