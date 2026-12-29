//! Per-team access authority. The caller checks transport, host, origin and
//! public assets first. Only the returned actor can authorize provider calls.
use std::collections::BTreeMap;
use std::fmt::Write;
use std::sync::Mutex;

use http::{Method, Request, Response, header};
use serde::de::{self, MapAccess, Visitor};
use sha2::{Digest, Sha256};
use tenka_sim_core::Host;
use time::{OffsetDateTime, format_description};

const ADMIN: &str = "simulator-admin";
const TTL_MS: i64 = 15 * 60 * 1000;
const LIMIT: usize = 1000;
const MAX_BODY: usize = 4096;

type Key = [u8; 32];
type Reply = Response<Vec<u8>>;
type Input = Request<Vec<u8>>;

pub struct Principal {
    pub authenticated: String,
    pub selected: String,
}

impl Principal {
    pub fn is_operator(&self) -> bool {
        self.authenticated == ADMIN
    }
}

#[derive(Clone)]
struct Session {
    name: String,
    expires: i64,
}

struct Browser {
    session: Session,
    parent: Key,
}

#[derive(Default)]
struct Sessions {
    participants: BTreeMap<Key, Session>,
    browsers: BTreeMap<Key, Browser>,
}

pub struct Access {
    operator: Key,
    cookie: String,
    sessions: Mutex<Sessions>,
}

fn digest(value: &[u8]) -> Key {
    Sha256::digest(value).into()
}

fn hex(bytes: &[u8]) -> String {
    let mut result = String::with_capacity(bytes.len() * 2);
    for byte in bytes {
        write!(result, "{byte:02x}").unwrap();
    }
    result
}

fn fresh(host: &dyn Host) -> Option<String> {
    let mut bytes = [0; 32];
    host.random(&mut bytes).ok()?;
    Some(hex(&bytes))
}

fn valid_name(name: &str) -> bool {
    name.bytes()
        .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
}

fn empty(status: u16) -> Reply {
    Response::builder().status(status).body(Vec::new()).unwrap()
}

fn error(status: u16, message: &str) -> Reply {
    Response::builder()
        .status(status)
        .header(header::CONTENT_TYPE, "text/plain; charset=utf-8")
        .body(format!("{message}\n").into_bytes())
        .unwrap()
}

fn internal() -> Reply {
    error(500, "Internal Server Error")
}

fn unauthorized(request: &Input) -> Reply {
    let path = request.uri().path();
    if request.method() == Method::GET
        && (path.starts_with("/_simulator/console/") || path.starts_with("/_simulator/docs/"))
    {
        return Response::builder()
            .status(303)
            .header(header::LOCATION, "/_simulator/login")
            .header(header::CONTENT_TYPE, "text/html; charset=utf-8")
            .body(b"<a href=\"/_simulator/login\">See Other</a>.\n\n".to_vec())
            .unwrap();
    }
    let message = if path.starts_with("/_simulator/providers/gcp/") {
        r#"{"error":{"code":401,"message":"A valid simulator access token is required","status":"UNAUTHENTICATED"}}"#
    } else if path.starts_with("/_simulator/providers/azure-arm/") {
        r#"{"error":{"code":"AuthenticationFailed","message":"A valid simulator access token is required"}}"#
    } else {
        r#"{"error":"A valid simulator access token is required"}"#
    };
    Response::builder()
        .status(401)
        .header(header::CONTENT_TYPE, "application/json")
        .body(message.as_bytes().to_vec())
        .unwrap()
}

// Go's JSON decoder accepts case-insensitive field names. Decode in order so
// a malformed or unknown field cannot be hidden by a later valid one.
struct Issue;
impl<'de> Visitor<'de> for Issue {
    type Value = String;

    fn expecting(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("an object containing Principal")
    }

    fn visit_map<M: MapAccess<'de>>(self, mut map: M) -> Result<String, M::Error> {
        let mut name = String::new();
        while let Some(key) = map.next_key::<String>()? {
            if !key.eq_ignore_ascii_case("Principal") {
                return Err(de::Error::unknown_field(&key, &["Principal"]));
            }
            if let Some(value) = map.next_value::<Option<String>>()? {
                name = value;
            }
        }
        Ok(name)
    }
}

fn issue_name(body: &[u8]) -> Option<String> {
    if body.len() > MAX_BODY {
        return None;
    }
    let mut decoder = serde_json::Deserializer::from_slice(body);
    let name = de::Deserializer::deserialize_map(&mut decoder, Issue).ok()?;
    decoder.end().ok()?;
    ((1..=64).contains(&name.len()) && name != ADMIN && valid_name(&name)).then_some(name)
}

fn valid_form(bytes: &[u8]) -> bool {
    // form_urlencoded tolerates malformed escapes. Go's ParseForm rejects them.
    bytes.iter().enumerate().all(|(i, b)| match b {
        b';' => false,
        b'%' => bytes
            .get(i + 1..i + 3)
            .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit)),
        _ => true,
    })
}

fn login_token(request: &Input) -> Result<String, (u16, &'static str)> {
    const INVALID: (u16, &str) = (400, "Invalid sign-in request");
    let query = request.uri().query().unwrap_or_default();
    if !valid_form(query.as_bytes()) {
        return Err(INVALID);
    }
    let content_type = request
        .headers()
        .get(header::CONTENT_TYPE)
        .map(|v| v.to_str())
        .transpose()
        .map_err(|_| INVALID)?
        .unwrap_or("");
    let mut fields = content_type.split(';');
    let mime = fields.next().unwrap_or_default().trim();
    if fields.any(|f| !f.trim().is_empty() && !f.contains('=')) {
        return Err(INVALID);
    }
    if !mime.eq_ignore_ascii_case("application/x-www-form-urlencoded") {
        return Ok(String::new());
    }
    if request.body().len() > MAX_BODY || !valid_form(request.body()) {
        return Err(INVALID);
    }
    let fields: Vec<_> = form_urlencoded::parse(request.body()).collect();
    if fields.iter().any(|(k, _)| k == "handoff") {
        return Err(if fields.len() != 1 || !query.is_empty() {
            (400, "Invalid handoff request")
        } else {
            (401, "Invalid or expired handoff")
        });
    }
    Ok(fields
        .into_iter()
        .find(|(k, _)| k == "token")
        .map(|(_, value)| value.into_owned())
        .unwrap_or_default())
}

fn timestamp(millis: i64) -> Option<OffsetDateTime> {
    OffsetDateTime::from_unix_timestamp(millis.div_euclid(1000)).ok()
}

impl Access {
    pub fn new(operator_token: &str) -> Result<Self, &'static str> {
        if !(32..=256).contains(&operator_token.len()) || !valid_name(operator_token) {
            return Err("operator token must contain 32–256 URL-safe characters");
        }
        let operator = digest(operator_token.as_bytes());
        Ok(Self {
            operator,
            cookie: format!("tcsim_{}", hex(&operator[..6])),
            sessions: Mutex::default(),
        })
    }

    fn browser_key(&self, request: &Input) -> Option<Key> {
        request
            .headers()
            .get_all(header::COOKIE)
            .iter()
            .filter_map(|header| header.to_str().ok())
            .flat_map(|s| s.split(';'))
            .find_map(|pair| {
                let (key, value) = pair.trim().split_once('=')?;
                if key.trim() != self.cookie {
                    return None;
                }
                let token = value
                    .strip_prefix('"')
                    .and_then(|s| s.strip_suffix('"'))
                    .unwrap_or(value);
                Some(digest(token.as_bytes()))
            })
    }

    fn credential(&self, state: &mut Sessions, key: Key, now: i64) -> Option<Session> {
        if constant_time_eq::constant_time_eq_32(&self.operator, &key) {
            return Some(Session {
                name: ADMIN.into(),
                expires: i64::MAX,
            });
        }
        let session = state.participants.get(&key)?;
        if session.expires <= now {
            state.participants.remove(&key);
            return None;
        }
        Some(session.clone())
    }

    fn identify(&self, state: &mut Sessions, request: &Input, now: i64) -> Option<String> {
        if let Some(token) = request
            .headers()
            .get("x-simulator-token")
            .filter(|t| !t.is_empty())
        {
            return self
                .credential(state, digest(token.as_bytes()), now)
                .map(|s| s.name);
        }
        let key = self.browser_key(request)?;
        let browser = state.browsers.get(&key)?;
        let session = browser.session.clone();
        let parent = browser.parent;
        if now < session.expires
            && self
                .credential(state, parent, now)
                .is_some_and(|s| s.name == session.name)
        {
            return Some(session.name);
        }
        state.browsers.remove(&key);
        None
    }

    fn cookie(&self, request: &Input, suffix: &str, token: &str, expires: &str) -> String {
        let secure = if request.uri().scheme_str() == Some("https") {
            "; Secure"
        } else {
            ""
        };
        let clear = if token.is_empty() { "; Max-Age=0" } else { "" };
        format!(
            "{}{suffix}={token}; Path=/; Expires={expires}{clear}; HttpOnly{secure}; SameSite=Strict",
            self.cookie
        )
    }

    fn logout(&self, request: &Input) -> Reply {
        if request.method() != Method::POST {
            let mut response = empty(405);
            response
                .headers_mut()
                .insert(header::ALLOW, "POST".parse().unwrap());
            return response;
        }
        if let Some(key) = self.browser_key(request) {
            let Ok(mut state) = self.sessions.lock() else {
                return internal();
            };
            state.browsers.remove(&key);
        }
        let mut response = empty(204);
        for suffix in ["", "_terminal"] {
            let cookie = self.cookie(request, suffix, "", "Thu, 01 Jan 1970 00:00:01 GMT");
            response
                .headers_mut()
                .append(header::SET_COOKIE, cookie.parse().unwrap());
        }
        response
    }

    fn login(&self, host: &dyn Host, request: &Input) -> Reply {
        if request.method() != Method::POST {
            return empty(405);
        }
        let token = match login_token(request) {
            Ok(value) => value,
            Err((code, message)) => return error(code, message),
        };
        let parent = digest(token.as_bytes());
        // Do not consume entropy for invalid credentials. Recheck under
        // the lock after the host call so an expired parent cannot sign in.
        let now = host.unix_millis();
        {
            let Ok(mut state) = self.sessions.lock() else {
                return internal();
            };
            if self.credential(&mut state, parent, now).is_none() {
                return error(401, "Invalid or expired access token");
            }
        }
        let old = self.browser_key(request);
        let Some(browser) = fresh(host) else {
            return internal();
        };
        let key = digest(browser.as_bytes());
        let now = host.unix_millis();
        let Ok(mut state) = self.sessions.lock() else {
            return internal();
        };
        let Some(mut session) = self.credential(&mut state, parent, now) else {
            return error(401, "Invalid or expired access token");
        };
        state.browsers.retain(|_, b| now < b.session.expires);
        if state.browsers.len() >= LIMIT && !old.is_some_and(|k| state.browsers.contains_key(&k)) {
            return error(429, "Browser-session limit reached");
        }
        if key == self.operator
            || state.browsers.contains_key(&key)
            || state.participants.contains_key(&key)
        {
            return internal();
        }
        session.expires = session.expires.min(now.saturating_add(TTL_MS));
        let format =
            format_description::parse_strftime_borrowed("%a, %d %b %Y %H:%M:%S GMT").unwrap();
        let Some(expires) = timestamp(session.expires).and_then(|t| t.format(&format).ok()) else {
            return internal();
        };
        if let Some(old) = old {
            state.browsers.remove(&old);
        }
        state.browsers.insert(key, Browser { session, parent });
        drop(state);
        Response::builder()
            .status(303)
            .header(header::LOCATION, "/_simulator/console/")
            .header(
                header::SET_COOKIE,
                self.cookie(request, "", &browser, &expires),
            )
            .body(Vec::new())
            .unwrap()
    }

    fn issue(&self, host: &dyn Host, request: &Input) -> Reply {
        if request.method() != Method::POST {
            return empty(405);
        }
        let Some(name) = issue_name(request.body()) else {
            return error(400, "Choose a non-reserved exercise identity");
        };
        let Some(token) = fresh(host) else {
            return internal();
        };
        let key = digest(token.as_bytes());
        let now = host.unix_millis();
        let Ok(mut state) = self.sessions.lock() else {
            return internal();
        };
        state.participants.retain(|_, s| now < s.expires);
        if state.participants.len() >= LIMIT {
            return error(429, "Access-session limit reached");
        }
        if key == self.operator
            || state.browsers.contains_key(&key)
            || state.participants.contains_key(&key)
        {
            return internal();
        }
        let expires = now.saturating_add(TTL_MS);
        let Some(date) = timestamp(expires)
            .and_then(|t| t.format(&format_description::well_known::Rfc3339).ok())
        else {
            return internal();
        };
        let mut body = serde_json::json!({"AccessToken":token, "ExpiresAt":date, "Principal":name})
            .to_string();
        body.push('\n');
        state.participants.insert(key, Session { name, expires });
        drop(state);
        Response::builder()
            .header(header::CONTENT_TYPE, "application/json")
            .body(body.into_bytes())
            .unwrap()
    }

    /// Return an authenticated actor for downstream routes, or the final HTTP
    /// response for access endpoints, redirects and authentication failures.
    pub fn handle(&self, host: &dyn Host, request: &Input) -> Result<Principal, Reply> {
        let path = request.uri().path();
        match path {
            "/_simulator/login" => return Err(self.login(host, request)),
            "/_simulator/logout" => return Err(self.logout(request)),
            _ => {}
        }
        let now = host.unix_millis();
        let authenticated = {
            let mut state = self.sessions.lock().map_err(|_| internal())?;
            self.identify(&mut state, request, now)
                .ok_or_else(|| unauthorized(request))?
        };
        let selected = request
            .headers()
            .get("x-simulator-principal")
            .map(|s| s.as_bytes())
            .unwrap_or_default();
        let selected = if authenticated == ADMIN && !selected.is_empty() {
            String::from_utf8_lossy(selected).into_owned()
        } else {
            if !selected.is_empty()
                && selected != authenticated.as_bytes()
                && path != "/_simulator/v1/capabilities"
            {
                return Err(error(
                    403,
                    "Cannot select another identity with this access token",
                ));
            }
            authenticated.clone()
        };
        let actor = Principal {
            authenticated,
            selected,
        };
        if path == "/_simulator/v1/access" {
            return Err(if actor.is_operator() {
                self.issue(host, request)
            } else {
                error(403, "Only the host may issue participant access")
            });
        }
        Ok(actor)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::{cell::Cell, time::Duration};
    use tenka_sim_core::Task;

    #[derive(Default)]
    struct TestHost {
        now: Cell<i64>,
        next: Cell<u64>,
    }

    impl Host for TestHost {
        fn unix_millis(&self) -> i64 {
            self.now.get()
        }
        fn elapsed(&self) -> Duration {
            unreachable!()
        }
        fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
            let n = self.next.get() + 1;
            self.next.set(n);
            bytes[..8].copy_from_slice(&n.to_be_bytes());
            Ok(())
        }
        fn log(&self, _: &str) {
            unreachable!()
        }
        fn sleep(&self, _: Duration) -> Task {
            unreachable!()
        }
        fn spawn(&self, _: Task) {
            unreachable!()
        }
    }

    #[test]
    fn parent_revocation_and_session_capacity() {
        let host = TestHost::default();
        let operator = "o".repeat(64);
        let access = Access::new(&operator).unwrap();
        let issue = Request::post("/_simulator/v1/access")
            .header("x-simulator-token", &operator)
            .body(br#"{"Principal":"reader"}"#.to_vec())
            .unwrap();
        let reply = access.handle(&host, &issue).err().unwrap();
        let body: serde_json::Value = serde_json::from_slice(reply.body()).unwrap();
        let participant = body["AccessToken"].as_str().unwrap();
        host.now.set(TTL_MS - 1);
        let login = Request::post("https://localhost/_simulator/login")
            .header(header::CONTENT_TYPE, "application/x-www-form-urlencoded")
            .body(format!("token={participant}").into_bytes())
            .unwrap();
        let reply = access.handle(&host, &login).err().unwrap();
        let cookie = reply.headers()[header::SET_COOKIE].to_str().unwrap();
        assert!(cookie.ends_with(
            "; Expires=Thu, 01 Jan 1970 00:15:00 GMT; HttpOnly; Secure; SameSite=Strict"
        ));
        let request = Request::get("/")
            .header(header::COOKIE, cookie.split(';').next().unwrap())
            .body(Vec::new())
            .unwrap();
        let key = access.browser_key(&request).unwrap();
        {
            let mut state = access.sessions.lock().unwrap();
            let browser = &state.browsers[&key];
            assert_eq!(browser.session.expires, TTL_MS);
            assert_eq!(browser.parent, digest(participant.as_bytes()));
            state
                .participants
                .get_mut(&digest(participant.as_bytes()))
                .unwrap()
                .name = "other".into();
        }
        assert_eq!(access.handle(&host, &request).err().unwrap().status(), 401);
        assert!(access.sessions.lock().unwrap().browsers.is_empty());
        for _ in 1..LIMIT {
            assert_eq!(access.handle(&host, &issue).err().unwrap().status(), 200);
        }
        assert_eq!(access.handle(&host, &issue).err().unwrap().status(), 429);
        host.now.set(TTL_MS);
        assert_eq!(access.handle(&host, &issue).err().unwrap().status(), 200);
    }
}
