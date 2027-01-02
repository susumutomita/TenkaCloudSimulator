//! The token service that the official client of VMware Cloud on AWS asks
//! first. It takes an access token of this simulator as the API token, never
//! one of VMware, and answers a token that opens only the paths of this
//! provider. That token ends with the one it came from.
use super::{
    Access, Host, Input, Key, MAX_BODY, Reply, Session, Sessions, digest, form_media_type, fresh,
    internal, rules, valid_form,
};
use http::{Method, header};
use std::collections::BTreeMap;
use tenka_sim_partners::vmware_cloud::{
    TOKEN_HEADER, TOKEN_PATH, issue_token, refuse_token, unauthenticated,
};

pub(crate) const PATH: &str = "/_simulator/providers/vmware-cloud";

const LIFETIME_MS: i64 = 30 * 60 * 1000;
const LIMIT: usize = 1000;
// For each token that they come from, so that one identity cannot use them up.
const LIMIT_OF_ONE: usize = 20;

struct Issued {
    session: Session,
    parent: Key,
    /// Which token is older: those of one participant end at the same time.
    number: u64,
}

#[derive(Default)]
pub(super) struct Tokens {
    issued: u64,
    sessions: BTreeMap<Key, Issued>,
}

impl Tokens {
    /// Make room for one more token from the same parent.
    fn prune(&mut self, parent: &Key, now: i64) {
        self.sessions
            .retain(|_, s| rules::active(now, s.session.expires));
        let siblings = || self.sessions.iter().filter(|(_, s)| s.parent == *parent);
        if siblings().count() >= LIMIT_OF_ONE {
            let oldest = siblings()
                .min_by_key(|(_, s)| s.number)
                .map(|(key, _)| *key);
            if let Some(key) = oldest {
                self.sessions.remove(&key);
            }
        }
    }
}

fn form_token(request: &Input) -> Option<String> {
    let mime = request
        .headers()
        .get(header::CONTENT_TYPE)
        .map(|v| v.as_bytes())
        .unwrap_or_default();
    let query = request.uri().query().unwrap_or_default();
    if !valid_form(query.as_bytes()) || request.body().len() > MAX_BODY {
        return None;
    }
    if !form_media_type(mime)? {
        return Some(String::new());
    }
    if !valid_form(request.body()) {
        return None;
    }
    let token = form_urlencoded::parse(request.body()).find(|(name, _)| name == "refresh_token");
    Some(
        token
            .map(|(_, value)| value.into_owned())
            .unwrap_or_default(),
    )
}

impl Access {
    /// The answer of the token service, when the host named an owner.
    pub(super) fn vmware_exchange(&self, host: &dyn Host, request: &Input) -> Option<Reply> {
        let path = request.uri().path().strip_prefix(PATH);
        (self.vmware_cloud && path == Some(TOKEN_PATH)).then(|| self.exchange(host, request))
    }

    fn exchange(&self, host: &dyn Host, request: &Input) -> Reply {
        if request.method() != Method::POST {
            let mut reply = refuse_token(405, "invalid_request", "The token service takes POST.");
            reply
                .headers_mut()
                .insert(header::ALLOW, http::HeaderValue::from_static("POST"));
            return reply;
        }
        let Some(token) = form_token(request) else {
            return refuse_token(
                400,
                "invalid_request",
                "The request must be a form with the field refresh_token.",
            );
        };
        let parent = digest(token.as_bytes());
        let Some(issued) = fresh(host) else {
            return internal();
        };
        let now = host.unix_millis();
        let Ok(mut state) = self.sessions.lock() else {
            return internal();
        };
        let Some(mut session) = self.credential(&mut state, parent, now) else {
            return refuse_token(
                400,
                "invalid_grant",
                "The API token is not a valid access token of this simulator.",
            );
        };
        session.expires = session.expires.min(now.saturating_add(LIFETIME_MS));
        let seconds = (session.expires - now) / 1000;
        let tokens = &mut state.vmware;
        tokens.prune(&parent, now);
        if tokens.sessions.len() >= LIMIT {
            return refuse_token(
                429,
                "too_many_requests",
                "Too many access tokens are in use.",
            );
        }
        tokens.issued += 1;
        let number = tokens.issued;
        tokens.sessions.insert(
            digest(issued.as_bytes()),
            Issued {
                session,
                parent,
                number,
            },
        );
        issue_token(&issued, seconds)
    }

    /// The identity of the token in the header of the official client. No path
    /// outside of this provider takes that header.
    pub(super) fn vmware_identity(
        &self,
        request: &Input,
        now: i64,
    ) -> Option<Result<String, Reply>> {
        let path = below(request).filter(|path| inside(path))?;
        let token = request
            .headers()
            .get(TOKEN_HEADER)
            .filter(|token| !token.is_empty())?;
        let Ok(mut state) = self.sessions.lock() else {
            return Some(Err(internal()));
        };
        let name = self.vmware_owner(&mut state, digest(token.as_bytes()), now);
        Some(name.ok_or_else(|| unauthenticated(&path)))
    }

    fn vmware_owner(&self, state: &mut Sessions, key: Key, now: i64) -> Option<String> {
        let token = state.vmware.sessions.get(&key)?;
        if !rules::active(now, token.session.expires) {
            return None;
        }
        let (name, parent) = (token.session.name.clone(), token.parent);
        self.credential(state, parent, now)
            .filter(|session| session.name == name)?;
        Some(name)
    }
}

/// The decoded path below the provider.
fn below(request: &Input) -> Option<String> {
    let path = percent_encoding::percent_decode_str(request.uri().path()).decode_utf8_lossy();
    let rest = path.strip_prefix(PATH)?;
    rest.starts_with('/').then(|| rest.to_owned())
}

/// The path names something of this provider also after its dots are resolved.
fn inside(path: &str) -> bool {
    let depth = path.split('/').try_fold(0usize, |depth, part| match part {
        "" | "." => Some(depth),
        ".." => depth.checked_sub(1),
        _ => Some(depth + 1),
    });
    depth.is_some_and(|depth| depth > 0)
}

/// A request without a valid token gets the error body of this API.
pub(super) fn unauthorized(request: &Input) -> Option<Reply> {
    below(request).map(|path| unauthenticated(&path))
}

#[cfg(test)]
mod tests {
    use super::super::tests::TestHost;
    use super::*;
    use http::Request;

    struct Team {
        access: Access,
        host: TestHost,
    }

    const OPERATOR: &str = "oooooooooooooooooooooooooooooooo";

    impl Team {
        fn new() -> Self {
            let mut access = Access::new(OPERATOR).unwrap();
            access.vmware_cloud = true;
            Self {
                access,
                host: TestHost::default(),
            }
        }

        fn participant(&self) -> String {
            let request = Request::post("/_simulator/v1/access")
                .header("x-simulator-token", OPERATOR)
                .body(br#"{"Principal":"reader"}"#.to_vec())
                .unwrap();
            let reply = self.access.handle(&self.host, &request).err().unwrap();
            let body: serde_json::Value = serde_json::from_slice(reply.body()).unwrap();
            body["AccessToken"].as_str().unwrap().into()
        }

        fn exchange(&self, token: &str) -> Reply {
            let request = Request::post(format!("{PATH}{TOKEN_PATH}"))
                .header(header::CONTENT_TYPE, "application/x-www-form-urlencoded")
                .body(format!("refresh_token={token}").into_bytes())
                .unwrap();
            self.access.handle(&self.host, &request).err().unwrap()
        }

        fn issue(&self, token: &str, seconds: i64) -> String {
            let reply = self.exchange(token);
            assert_eq!(reply.status(), 200);
            let body: serde_json::Value = serde_json::from_slice(reply.body()).unwrap();
            assert_eq!(body["token_type"], "bearer");
            assert_eq!(body["expires_in"], seconds);
            body["access_token"].as_str().unwrap().into()
        }

        fn open(&self, path: &str, header: &str, token: &str) -> Result<String, u16> {
            let request = Request::get(path)
                .header(header, token)
                .body(Vec::new())
                .unwrap();
            let actor = self.access.handle(&self.host, &request);
            actor.map(|a| a.selected).map_err(|r| r.status().as_u16())
        }

        fn orgs(&self, token: &str) -> Result<String, u16> {
            self.open(&format!("{PATH}/vmc/api/orgs"), TOKEN_HEADER, token)
        }
    }

    #[test]
    fn a_token_opens_one_provider_and_ends_with_its_parent() {
        let team = Team::new();
        let participant = team.participant();
        let whole = team.issue(OPERATOR, 1800);
        let short = team.issue(&participant, 900);
        assert_eq!(team.orgs(&whole).as_deref(), Ok("simulator-admin"));
        assert_eq!(team.orgs(&short).as_deref(), Ok("reader"));
        for token in [&whole, &short] {
            for (path, header) in [
                ("/_simulator/v1/capabilities", TOKEN_HEADER),
                (
                    "/_simulator/providers/vmware-cloud/../../v1/capabilities",
                    TOKEN_HEADER,
                ),
                (
                    "/_simulator/providers/vmware-cloud/%2e%2e/aws/",
                    TOKEN_HEADER,
                ),
                (
                    "/_simulator/providers/vmware-cloud/vmc/api/orgs",
                    "x-simulator-token",
                ),
            ] {
                assert_eq!(team.open(path, header, token), Err(401), "{path}");
            }
            assert_eq!(team.exchange(token).status(), 400);
        }
        for wrong in ["", "wrong"] {
            assert_eq!(team.exchange(wrong).status(), 400);
        }
        assert_eq!(team.orgs("wrong"), Err(401));
        team.host.now.set(15 * 60 * 1000);
        assert_eq!(team.orgs(&short), Err(401));
        assert!(team.orgs(&whole).is_ok());
        team.host.now.set(30 * 60 * 1000);
        assert_eq!(team.orgs(&whole), Err(401));
    }

    #[test]
    fn a_new_token_replaces_the_oldest_from_the_same_parent() {
        let team = Team::new();
        let other = team.issue(&team.participant(), 900);
        let first = team.issue(OPERATOR, 1800);
        let second = team.issue(OPERATOR, 1800);
        for _ in 2..LIMIT_OF_ONE {
            team.issue(OPERATOR, 1800);
        }
        assert!(team.orgs(&first).is_ok());
        team.issue(OPERATOR, 1800);
        assert_eq!(team.orgs(&first), Err(401));
        assert!(team.orgs(&second).is_ok() && team.orgs(&other).is_ok());
    }

    #[test]
    fn the_token_service_is_there_only_with_an_owner() {
        let mut team = Team::new();
        team.access.vmware_cloud = false;
        assert_eq!(team.exchange(OPERATOR).status(), 401);
    }
}
