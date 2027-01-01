//! Request bodies for the Azure Key Vault and App Configuration data planes.
use std::io::{self, Read};
use tenka_sim_rules::azure::dataplane::Authorized;

#[derive(Debug)]
pub enum BodyError {
    TooLarge,
    Read(io::Error),
}

/// Check the declared length before the first read and stop at the first
/// excess byte even when Content-Length was absent or inaccurate.
pub fn read_body(
    access: &Authorized,
    declared: Option<u64>,
    input: impl Read,
    limit: usize,
) -> Result<Vec<u8>, BodyError> {
    access
        .body(declared, &[], limit)
        .map_err(|_| BodyError::TooLarge)?;
    let mut data = Vec::new();
    input
        .take((limit as u64).saturating_add(1))
        .read_to_end(&mut data)
        .map_err(BodyError::Read)?;
    access
        .body(declared, &data, limit)
        .map_err(|_| BodyError::TooLarge)?;
    Ok(data)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn stops_reading_at_bound() {
        let auth = tenka_sim_rules::azure::dataplane::authorize("owner", Some("owner")).unwrap();
        let mut input = &b"abcdef"[..];
        assert!(matches!(
            read_body(&auth, Some(6), &mut input, 2),
            Err(BodyError::TooLarge)
        ));
        assert_eq!(input, b"abcdef");
        assert!(matches!(
            read_body(&auth, None, &mut input, 2),
            Err(BodyError::TooLarge)
        ));
        assert_eq!(input, b"def");
        assert_eq!(read_body(&auth, None, input, 3).unwrap(), b"def");
    }
}
