//! Quota history is newest first. Authenticate the exclusive sequence
//! boundary together with the caller, operation, region and list filters.
use crate::{
    dispatch::Fields,
    lookup::Lookup,
    raw::{Fault, Raw, encode},
    references::Result,
    value::Failure,
};
use base64::{Engine, engine::general_purpose::STANDARD};
use hmac::{Hmac, KeyInit, Mac};
use sha2::{Digest, Sha256};

struct Scope<'a> {
    operation: &'a str,
    region: &'a str,
    principal: &'a str,
    input: &'a Fields,
}

fn scope<'a>(q: &'a Lookup<'_, '_, '_, '_>) -> Scope<'a> {
    Scope {
        operation: q.call.name,
        region: &q.call.region,
        principal: q.call.principal,
        input: q.input,
    }
}

pub(super) fn token(q: &Lookup<'_, '_, '_, '_>, key: &[u8; 32], before: i64) -> String {
    scope(q).token(key, before)
}

pub(super) fn boundary(q: &Lookup<'_, '_, '_, '_>, key: &[u8; 32]) -> Result<i64> {
    scope(q).boundary(key)
}

impl Scope<'_> {
    fn token(&self, key: &[u8; 32], before: i64) -> String {
        // Like store::fingerprint, but the lookup already has stored values.
        let mut filters = self.input.clone();
        filters.remove("NextToken");
        filters.remove("MaxResults");
        let data = encode(&Raw::Object(filters)).expect("validated stored quota filters");
        use std::fmt::Write;
        let mut fingerprint = String::with_capacity(64);
        for b in Sha256::digest(data) {
            write!(fingerprint, "{b:02x}").unwrap();
        }
        let mut mac = Hmac::<Sha256>::new_from_slice(key).expect("fixed HMAC key");
        for field in [self.operation, self.region, self.principal] {
            mac.update(field.as_bytes());
            mac.update(&[0]);
        }
        mac.update(fingerprint.as_bytes());
        let mut data = [0_u8; 40];
        data[..8].copy_from_slice(&before.to_be_bytes());
        mac.update(&data[..8]);
        data[8..].copy_from_slice(&mac.finalize().into_bytes());
        STANDARD.encode(data)
    }

    fn boundary(&self, key: &[u8; 32]) -> Result<i64> {
        let Some(Raw::String(token)) = self.input.get("NextToken") else {
            return Ok(i64::MAX);
        };
        // Go's strict decoder allows CR/LF, but the subsequent comparison
        // with the canonical padded representation rejects them.
        let mut data = [0_u8; 40];
        if token.len() == 56 && STANDARD.decode_slice(token, &mut data) == Ok(data.len()) {
            let before = i64::from_be_bytes(data[..8].try_into().expect("sequence prefix"));
            if before > 0
                && constant_time_eq::constant_time_eq(
                    token.as_bytes(),
                    self.token(key, before).as_bytes(),
                )
            {
                return Ok(before);
            }
        }
        Err(Failure {
            fault: Fault {
                kind: "token".into(),
                message: "The pagination token is invalid for this request.".into(),
            },
            code: Some("InvalidPaginationTokenException".into()),
            fields: Fields::new(),
        }
        .into())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::references::Error;

    const FILTERED: &str = "AAAAAAAAACql9lY6c441PVAPu/gBt8M553/VqwDrn/FCpju71YuJJA==";
    const EMPTY: &str = "AAAAAAAAAAGtQMUqxoVMu6z/1RLZcrySe8bxuY/Ah0HophJgoMT8fA==";
    fn key() -> [u8; 32] {
        std::array::from_fn(|i| i as u8)
    }
    fn request(input: &Fields) -> Scope<'_> {
        Scope {
            operation: "ListRequestedServiceQuotaChangeHistory",
            region: "us-east-1",
            principal: "test-user",
            input,
        }
    }
    fn invalid(scope: Scope<'_>) {
        let Err(Error::Modeled(err)) = scope.boundary(&key()) else {
            panic!("expected a modeled token failure")
        };
        assert_eq!(err.fault.kind, "token");
        assert_eq!(err.code.as_deref(), Some("InvalidPaginationTokenException"));
        assert_eq!(
            err.fault.message,
            "The pagination token is invalid for this request."
        );
    }

    #[test]
    fn known_answers_exclude_token_and_page_size() {
        let mut fields = Fields::new();
        assert_eq!(request(&fields).boundary(&key()).unwrap(), i64::MAX);
        assert_eq!(request(&fields).token(&key(), 1), EMPTY);
        fields.insert("Status".into(), Raw::String("PENDING".into()));
        fields.insert("ServiceCode".into(), Raw::String("b2bi".into()));
        assert_eq!(request(&fields).token(&key(), 42), FILTERED);
        fields.insert("MaxResults".into(), Raw::Number("5".into()));
        fields.insert("NextToken".into(), Raw::String(FILTERED.into()));
        assert_eq!(request(&fields).boundary(&key()).unwrap(), 42);
        fields.remove("Status");
        invalid(request(&fields));
    }

    #[test]
    fn boundary_binds_request_scope_and_key() {
        let input = Fields::from([("NextToken".into(), Raw::String(EMPTY.into()))]);
        assert_eq!(request(&input).boundary(&key()).unwrap(), 1);
        invalid(Scope {
            operation: "ListRequestedServiceQuotaChangeHistoryByQuota",
            ..request(&input)
        });
        invalid(Scope {
            principal: "another-user",
            ..request(&input)
        });
        invalid(Scope {
            region: "us-west-2",
            ..request(&input)
        });
        assert!(request(&input).boundary(&[1; 32]).is_err());
    }

    #[test]
    fn only_canonical_positive_sequences_are_accepted() {
        let input = Fields::new();
        for value in [
            String::new(),
            EMPTY.trim_end_matches('=').into(),
            format!("{EMPTY}\n"),
            EMPTY.replace("fA==", "fB=="),
            request(&input).token(&key(), 0),
            request(&input).token(&key(), -1),
        ] {
            invalid(request(&Fields::from([(
                "NextToken".into(),
                Raw::String(value),
            )])));
        }
    }
}
