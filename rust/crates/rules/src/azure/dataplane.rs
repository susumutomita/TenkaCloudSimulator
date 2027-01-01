//! Key Vault and App Configuration. Host identity is checked before resource lookup.
#[derive(Debug, PartialEq, Eq)]
pub enum Refusal {
    Unauthorized,
    Forbidden,
    TooLarge,
}

#[derive(Debug)]
pub struct Authorized(());

/// The host supplies both arguments. Never accept an owner from a request.
pub fn authorize(owner: &str, subject: Option<&str>) -> Result<Authorized, Refusal> {
    match subject {
        None | Some("") => Err(Refusal::Unauthorized),
        Some(actor) if actor != owner => Err(Refusal::Forbidden),
        Some(_) => Ok(Authorized(())),
    }
}

#[derive(Debug, PartialEq, Eq)]
pub struct Network {
    pub private: bool,
    pub firewall: bool,
}

impl Authorized {
    /// Take both settings from the document in the operation's transaction.
    /// Services with networkRuleSet must check that separately.
    pub fn network(&self, public_access: &str, default_action: &str) -> Network {
        Network {
            private: !public_access.is_empty() && !public_access.eq_ignore_ascii_case("Enabled"),
            firewall: default_action.eq_ignore_ascii_case("Deny"),
        }
    }

    pub fn body<'a>(
        &self,
        declared: Option<u64>,
        bytes: &'a [u8],
        limit: usize,
    ) -> Result<&'a [u8], Refusal> {
        if declared.is_some_and(|n| n > limit as u64) || bytes.len() > limit {
            return Err(Refusal::TooLarge);
        }
        Ok(bytes)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn only_owner_can_check_resource_and_body() {
        for subject in [None, Some("")] {
            assert_eq!(
                authorize("owner", subject).unwrap_err(),
                Refusal::Unauthorized
            );
        }
        assert_eq!(
            authorize("owner", Some("Owner")).unwrap_err(),
            Refusal::Forbidden
        );
        let access = authorize("owner", Some("owner")).unwrap();
        assert_eq!(
            access.network("eNabled", ""),
            Network {
                private: false,
                firewall: false
            }
        );
        assert_eq!(
            access.network("unknown", "DENY"),
            Network {
                private: true,
                firewall: true
            }
        );
        assert_eq!(access.body(None, b"ab", 2), Ok(&b"ab"[..]));
        assert_eq!(access.body(Some(3), b"", 2), Err(Refusal::TooLarge));
        assert_eq!(access.body(None, b"abc", 2), Err(Refusal::TooLarge));
    }
}
