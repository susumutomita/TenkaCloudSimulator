//! The client credentials grant.
use super::{
    Session, State,
    answer::{Fields, Item, Outcome, Refusal, ok},
    credential, digest,
    wire::parameters,
};
use http::StatusCode;
use openssl::memcmp;
use std::time::Duration;
use tenka_sim_rules::entra::{directory, permissions::Kind};

const SCOPE: &[u8] = b"https://graph.microsoft.com/.default";

/// The client ID and the secret of a complete request.
fn credentials(form: &str) -> Option<(Vec<u8>, Vec<u8>)> {
    let mut fields = parameters(form)?;
    let mut take = |name| fields.remove(name).filter(|value| !value.is_empty());
    let (grant, scope) = (take("grant_type")?, take("scope")?);
    let client = (take("client_id")?, take("client_secret")?);
    (fields.is_empty() && grant == b"client_credentials" && scope == SCOPE).then_some(client)
}

impl State {
    /// An application needs a permission of Graph before it can get a token. It
    /// never acquires the rights of the operator.
    pub(super) fn issue_token(&mut self, form: &str) -> Outcome {
        let (client, secret) =
            credentials(form).ok_or(Refusal::Token(StatusCode::BAD_REQUEST, "invalid_request"))?;
        let hash = digest(&secret);
        let app = self
            .apps
            .values()
            .find(|app| app.client.as_bytes() == client)
            .filter(|app| {
                let kept = app.password.as_ref().map(|password| password.hash);
                app.principal.is_some()
                    && app.permits.contains_key(&Kind::Applications)
                    && memcmp::eq(&hash, &kept.unwrap_or_default())
            })
            .ok_or(Refusal::Token(StatusCode::UNAUTHORIZED, "invalid_client"))?;
        let now = self.host.elapsed();
        self.sessions.retain(|_, session| now < session.expires);
        if self.sessions.len() >= directory::MAX_TOKENS {
            return Err(Refusal::Token(
                StatusCode::TOO_MANY_REQUESTS,
                "temporarily_unavailable",
            ));
        }
        let (token, hash) = credential(&self.host)?;
        let session = Session {
            application: app.id.clone(),
            scope: app.permits.values().map(|held| held.permission).collect(),
            expires: now + Duration::from_secs(directory::TOKEN_SECONDS),
        };
        self.sessions.insert(hash, session);
        ok(Fields::from([
            ("token_type", "Bearer".into()),
            ("expires_in", Item::Number(directory::TOKEN_SECONDS)),
            ("access_token", token.into()),
        ]))
    }
}
