//! Per-team access authority. The caller checks transport, host, origin and
//! public assets first. Only the returned actor can authorize provider calls.
pub(crate) mod handoff;
#[cfg(feature = "aws")]
pub(crate) mod lasting;
#[cfg(feature = "vmware-cloud")]
pub(crate) mod vmware;

use std::collections::BTreeMap;
use std::fmt::Write;
use std::sync::Mutex;

use http::{Method, Request, Response, header};
use serde::de::{self, MapAccess, Visitor};
use sha2::{Digest, Sha256};
use tenka_sim_core::Host;
use tenka_sim_wire::local::form_media_type;
use time::{OffsetDateTime, format_description};

#[cfg(test)]
use rules::{LIMIT, TTL_MS};
use tenka_sim_rules::{access as rules, policy::ADMINISTRATOR as ADMIN};
const MAX_BODY: usize = 4096;

type Key = [u8; 32];
type Reply = Response<Vec<u8>>;
type Input = Request<Vec<u8>>;

pub struct Principal {
    pub authenticated: String,
    pub selected: String,
    pub console_scope: Option<handoff::Scope>,
}

impl Principal {
    pub fn is_operator(&self) -> bool {
        rules::operator(&self.authenticated)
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

/// The secret that a request carries, as its digest.
pub(crate) enum Bearer {
    Token(Key),
    Browser(Key),
}

#[derive(Default)]
struct Sessions {
    participants: BTreeMap<Key, Session>,
    browsers: BTreeMap<Key, Browser>,
    pending: BTreeMap<Key, handoff::Binding>,
    bound: BTreeMap<Key, handoff::Binding>,
    #[cfg(feature = "vmware-cloud")]
    vmware: vmware::Tokens,
    #[cfg(has_machines)]
    terminals: terminal::bound::Terminals,
}

impl Sessions {
    fn prune(&mut self, now: i64) {
        self.pending.retain(|_, b| rules::active(now, b.expires));
        self.bound.retain(|_, b| {
            let keep = rules::active(now, b.expires);
            if !keep {
                b.end();
            }
            keep
        });
        self.browsers
            .retain(|_, b| rules::active(now, b.session.expires));
    }

    fn browser_full(&self, old: Option<Key>) -> bool {
        rules::full(
            self.browsers.len() + self.bound.len(),
            old.is_some_and(|key| self.has_browser(&key)),
        )
    }

    fn has_browser(&self, key: &Key) -> bool {
        self.browsers.contains_key(key) || self.bound.contains_key(key)
    }

    fn occupied(&self, key: &Key) -> bool {
        self.has_browser(key)
            || self.participants.contains_key(key)
            || self.pending.contains_key(key)
    }

    fn revoke(&mut self, key: &Key) {
        self.browsers.remove(key);
        if let Some(binding) = self.bound.remove(key) {
            binding.end();
        }
    }
}

pub struct Access {
    operator: Key,
    #[cfg(has_aws)]
    pub(crate) authority: tenka_sim_aws::sdk::Authority,
    #[cfg(has_machines)]
    pub(crate) instances: tenka_sim_aws::sdk::instances::Instances,
    /// The machines that run, whose inventory the console can open.
    #[cfg(has_machines)]
    pub(crate) nodes: Option<std::sync::Arc<dyn tenka_sim_aws::inventory::ManagedNodes>>,
    cookie: String,
    /// VMware Cloud has an owner, so its token service exists.
    #[cfg(feature = "vmware-cloud")]
    pub(crate) vmware_cloud: bool,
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
    tenka_sim_core::id::random_hex::<32>(host).ok()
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
    #[cfg(feature = "vmware-cloud")]
    if let Some(reply) = vmware::unauthorized(request) {
        return reply;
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
    rules::participant(&name).then_some(name)
}

pub(crate) fn valid_form(bytes: &[u8]) -> bool {
    // form_urlencoded tolerates malformed escapes. Go's ParseForm rejects them.
    bytes.iter().enumerate().all(|(i, b)| match b {
        b';' => false,
        b'%' => bytes
            .get(i + 1..i + 3)
            .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit)),
        _ => true,
    })
}

enum Login {
    Token(String),
    Handoff(String),
}

fn login_token(request: &Input) -> Result<Login, (u16, &'static str)> {
    const INVALID: (u16, &str) = (400, "Invalid sign-in request");
    let query = request.uri().query().unwrap_or_default();
    if !valid_form(query.as_bytes()) {
        return Err(INVALID);
    }
    let content_type = request
        .headers()
        .get(header::CONTENT_TYPE)
        .map(|v| v.as_bytes())
        .unwrap_or_default();
    if !form_media_type(content_type).ok_or(INVALID)? {
        return Ok(Login::Token(String::new()));
    }
    if request.body().len() > MAX_BODY || !valid_form(request.body()) {
        return Err(INVALID);
    }
    let fields: Vec<_> = form_urlencoded::parse(request.body()).collect();
    if let Some((_, code)) = fields.iter().find(|(k, _)| k == "handoff") {
        tenka_sim_rules::handoff::login_form(fields.len(), !query.is_empty())
            .map_err(|why| (400, why))?;
        return Ok(Login::Handoff(code.to_string()));
    }
    Ok(Login::Token(
        fields
            .into_iter()
            .find(|(k, _)| k == "token")
            .map(|(_, value)| value.into_owned())
            .unwrap_or_default(),
    ))
}

fn cookie_expiry(millis: i64) -> Option<String> {
    let format = format_description::parse_strftime_borrowed("%a, %d %b %Y %H:%M:%S GMT").unwrap();
    timestamp(millis)?.format(&format).ok()
}

fn timestamp(millis: i64) -> Option<OffsetDateTime> {
    OffsetDateTime::from_unix_timestamp(millis.div_euclid(1000)).ok()
}

impl Access {
    pub fn new(operator_token: &str) -> Result<Self, &'static str> {
        if !rules::operator_token(operator_token) {
            return Err("operator token must contain 32–256 URL-safe characters");
        }
        let operator = digest(operator_token.as_bytes());
        Ok(Self {
            operator,
            #[cfg(has_aws)]
            authority: tenka_sim_aws::sdk::Authority::new(operator_token),
            #[cfg(has_machines)]
            instances: Default::default(),
            #[cfg(has_machines)]
            nodes: None,
            cookie: format!("tcsim_{}", hex(&operator[..6])),
            #[cfg(feature = "vmware-cloud")]
            vmware_cloud: false,
            sessions: Mutex::default(),
        })
    }

    fn browser_key(&self, request: &Input) -> Option<Key> {
        self.cookie_value(request, false)
            .map(|value| digest(value.as_bytes()))
    }

    // Request.Cookie picks the first well-formed value, including an empty
    // value when the field is a bare cookie name.
    fn cookie_value<'a>(&self, request: &'a Input, terminal: bool) -> Option<&'a str> {
        let headers = request.headers().get_all(header::COOKIE);
        let fields = || {
            headers
                .iter()
                .flat_map(|h| h.as_bytes().split(|b| *b == b';'))
        };
        if fields().nth(3000).is_some() {
            return None;
        }
        fields().find_map(|pair| {
            let pair = std::str::from_utf8(pair.trim_ascii()).ok()?;
            if !pair.is_ascii() {
                return None;
            }
            let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
            let name = name.trim_ascii();
            let key = if terminal {
                name.strip_suffix("_terminal")?
            } else {
                name
            };
            if key != self.cookie {
                return None;
            }
            let value = value
                .strip_prefix('"')
                .and_then(|v| v.strip_suffix('"'))
                .unwrap_or(value);
            value
                .bytes()
                .all(|b| (0x20..0x7f).contains(&b) && !matches!(b, b'"' | b'\\' | b';'))
                .then_some(value)
        })
    }

    #[cfg(feature = "aws")]
    pub(crate) fn port_user(&self, key: [u8; 32], now: i64) -> Option<String> {
        self.credential(&mut *self.sessions.lock().ok()?, key, now)
            .map(|s| s.name)
    }

    fn credential(&self, state: &mut Sessions, key: Key, now: i64) -> Option<Session> {
        if constant_time_eq::constant_time_eq_32(&self.operator, &key) {
            return Some(Session {
                name: ADMIN.into(),
                expires: i64::MAX,
            });
        }
        let session = state.participants.get(&key)?;
        if !rules::active(now, session.expires) {
            state.participants.remove(&key);
            return None;
        }
        Some(session.clone())
    }

    fn identify(&self, state: &mut Sessions, request: &Input, now: i64) -> Option<String> {
        self.name(state, &self.bearer(request)?, now)
    }

    fn bearer(&self, request: &Input) -> Option<Bearer> {
        let token = request.headers().get("x-simulator-token");
        match token.filter(|t| !t.is_empty()) {
            Some(token) => Some(Bearer::Token(digest(token.as_bytes()))),
            None => self.browser_key(request).map(Bearer::Browser),
        }
    }

    fn name(&self, state: &mut Sessions, bearer: &Bearer, now: i64) -> Option<String> {
        let key = match bearer {
            Bearer::Token(key) => return self.credential(state, *key, now).map(|s| s.name),
            Bearer::Browser(key) => key,
        };
        let browser = state.browsers.get(key)?;
        let session = browser.session.clone();
        let parent = browser.parent;
        if rules::active(now, session.expires) {
            let parent = self.credential(state, parent, now);
            if let Some(name) =
                rules::browser_identity(session.name, parent.as_ref().map(|s| s.name.as_str()))
            {
                return Some(name);
            }
        }
        state.browsers.remove(key);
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
        {
            let Ok(mut state) = self.sessions.lock() else {
                return internal();
            };
            if let Some(key) = self.browser_key(request) {
                state.revoke(&key);
            }
            #[cfg(has_machines)]
            if let Some(cookie) = self.cookie_value(request, true) {
                state.terminals.revoke(&digest(cookie.as_bytes()));
            }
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
            Ok(Login::Token(value)) => value,
            Ok(Login::Handoff(code)) => return self.redeem(host, request, &code),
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
        state.prune(now);
        if state.browser_full(old) {
            return error(429, "Browser-session limit reached");
        }
        if key == self.operator || state.occupied(&key) {
            return internal();
        }
        session.expires = rules::expires(now, session.expires);
        let Some(expires) = cookie_expiry(session.expires) else {
            return internal();
        };
        if let Some(old) = old {
            state.revoke(&old);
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
        state
            .participants
            .retain(|_, s| rules::active(now, s.expires));
        if rules::full(state.participants.len(), false) {
            return error(429, "Access-session limit reached");
        }
        if key == self.operator || state.occupied(&key) {
            return internal();
        }
        let expires = rules::expires(now, i64::MAX);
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
        #[cfg(feature = "vmware-cloud")]
        if let Some(reply) = self.vmware_exchange(host, request) {
            return Err(reply);
        }
        let now = host.unix_millis();
        let signed = self.signed_handoff(request)?;
        #[cfg(feature = "vmware-cloud")]
        let native = self.vmware_identity(request, now).transpose()?;
        #[cfg(not(feature = "vmware-cloud"))]
        let native = None;
        let bound = if native.is_some() {
            None
        } else {
            self.bound_browser(request, now)?
        };
        let (authenticated, console_scope) = if let Some(identity) = signed {
            (identity.name.clone(), None)
        } else if let Some(name) = native {
            (name, None)
        } else if let Some(binding) = bound {
            (binding.name, Some(binding.scope))
        } else {
            let mut state = self.sessions.lock().map_err(|_| internal())?;
            let name = self
                .identify(&mut state, request, now)
                .ok_or_else(|| unauthorized(request))?;
            (name, None)
        };
        let selected = request
            .headers()
            .get("x-simulator-principal")
            .map(|s| s.as_bytes())
            .unwrap_or_default();
        let selected = rules::select(
            &authenticated,
            selected,
            path == "/_simulator/v1/capabilities",
        )
        .ok_or_else(|| error(403, "Cannot select another identity with this access token"))?;
        let actor = Principal {
            authenticated,
            selected,
            console_scope,
        };
        if path == handoff::PATH {
            return Err(self.issue_handoff(host, request, signed));
        }
        if path == "/_simulator/v1/access" {
            rules::issue_participant(&actor.authenticated).map_err(|why| error(403, why))?;
            return Err(self.issue(host, request));
        }
        if let Some(reply) = self.terminal_issue(request) {
            return Err(reply);
        }
        Ok(actor)
    }
}

#[cfg(has_aws)]
impl Access {
    pub(crate) fn admit(
        &self,
        host: &dyn Host,
        request: &mut Input,
        state: &std::sync::Arc<Mutex<crate::schema::Database>>,
    ) -> Result<Principal, Reply> {
        use std::sync::Arc;
        use tenka_sim_aws::sdk::{Session as RoleSession, Verified};
        request.extensions_mut().remove::<Verified>();
        request.extensions_mut().remove::<RoleSession>();
        #[cfg(feature = "aws")]
        if tenka_sim_aws::sdk::presigned(request) {
            return self.admit_mqtt(host, request, state);
        }
        let header = |name: &str| {
            request
                .headers()
                .get(name)
                .and_then(|v| v.to_str().ok())
                .unwrap_or_default()
        };
        if matches!(
            request.uri().path(),
            "/_simulator/login" | "/_simulator/logout"
        ) || !tenka_sim_rules::sdk::reserved(header("authorization"))
        {
            let actor = self.handle(host, request)?;
            if actor.console_scope.is_some() {
                let key = self
                    .browser_key(request)
                    .ok_or_else(|| unauthorized(request))?;
                let binding = self
                    .sessions
                    .lock()
                    .map_err(|_| internal())?
                    .bound
                    .get(&key)
                    .cloned()
                    .ok_or_else(|| unauthorized(request))?;
                #[cfg(has_machines)]
                if let Some(page) = binding.page(request) {
                    request.extensions_mut().insert(page);
                }
                #[cfg(has_machines)]
                if let Some(visitor) = binding.visitor(request) {
                    request.extensions_mut().insert(visitor);
                }
                let session = binding.session.ok_or_else(|| unauthorized(request))?;
                if session.name() != actor.authenticated {
                    return Err(unauthorized(request));
                }
                request.headers_mut().insert(
                    "x-simulator-principal",
                    session.name().parse().map_err(|_| internal())?,
                );
                request.extensions_mut().insert(session);
            }
            return Ok(actor);
        }
        let signed_s3 = tenka_sim_rules::sdk::s3::signed(header("authorization"));
        let mixed = !header("x-simulator-token").is_empty() || self.browser_key(request).is_some();
        let proof = if signed_s3 {
            use tenka_sim_rules::sdk::s3::Error;
            let refuse = |e| tenka_sim_aws::buckets::refuse_signed(host, request, e);
            if mixed {
                return Err(refuse(Error::Mixed));
            }
            let proof = self.authority.verify_s3(request, host).map_err(refuse)?;
            if let Some(role) = proof.role() {
                let db = state.lock().map_err(|_| refuse(Error::State))?;
                role.checked_snapshot(&db).map_err(refuse)?;
                proof.check_s3_time(host.unix_millis()).map_err(refuse)?;
            }
            proof
        } else {
            if mixed {
                return Err(handoff::sdk_error(request));
            }
            self.authority.verify(request, host).ok_or_else(|| {
                #[cfg(has_aws)]
                if let Some(service) = self.authority.unserved(request) {
                    return handoff::unserved(request, service);
                }
                handoff::sdk_error(request)
            })?
        };
        let session = proof.role().cloned();
        if !signed_s3 && let Some(s) = &session {
            let db = state.lock().map_err(|_| internal())?;
            if s.snapshot(&db).is_none() || s.expires() <= host.unix_millis() {
                return Err(handoff::sdk_error(request));
            }
        }
        let name = session.as_ref().map_or(ADMIN, |s| s.name());
        let selected = rules::select(name, header("x-simulator-principal").as_bytes(), false)
            .ok_or_else(|| error(403, "Cannot select another identity with this access token"))?;
        if request.uri().path() == handoff::PATH {
            #[cfg(has_machines)]
            let nodes = self.nodes.clone();
            #[cfg(has_machines)]
            let inventory_available = nodes.is_some();
            #[cfg(not(has_machines))]
            let inventory_available = false;
            let participant = session.clone().map(|s| {
                let state = state.clone();
                handoff::VerifiedParticipant {
                    session: Some(s.clone()),
                    name: s.name().to_owned(),
                    expires: s.expires(),
                    inventory_available,
                    bind: Arc::new(move |scope| {
                        use tenka_sim_rules::handoff::Target;
                        match &scope.target {
                            Target::ParameterName(_) | Target::CloudShell(_) => {}
                            Target::InstanceId(instance)
                                if terminal::may_start(&s, &state, &scope.region, instance) => {}
                            #[cfg(has_machines)]
                            Target::InventoryInstanceId(instance) => {
                                let nodes = nodes.clone()?;
                                return inventory(nodes, &s, &state, &scope.region, instance);
                            }
                            _ => return None,
                        }
                        let state = state.clone();
                        let session = s.clone();
                        Some(Arc::new(move |_| {
                            state.lock().is_ok_and(|db| session.snapshot(&db).is_some())
                        }))
                    }),
                }
            });
            return Err(self.issue_handoff(host, request, participant.as_ref()));
        }
        #[cfg(has_machines)]
        if let Some(reply) = self.issue_terminal(host, request, session.as_ref(), state) {
            return Err(reply);
        }
        if let Some(reply) = self.terminal_issue(request) {
            return Err(reply);
        }
        let authenticated = name.to_owned();
        if signed_s3 {
            proof
                .finish_s3(request)
                .map_err(|e| tenka_sim_aws::buckets::refuse_signed(host, request, e))?;
        }
        if let Some(s) = session {
            request.headers_mut().remove("x-amz-security-token");
            request.headers_mut().insert(
                "x-simulator-principal",
                authenticated.parse().map_err(|_| internal())?,
            );
            request.extensions_mut().insert(s);
        }
        request.extensions_mut().insert(proof);
        let passwords = self.authority.passwords().clone();
        request.extensions_mut().insert(passwords);
        Ok(Principal {
            authenticated,
            selected,
            console_scope: None,
        })
    }
}

/// A page for the inventory of one machine. The role must be allowed to list it
/// and the same machine must still run, now and at each request of the page.
#[cfg(has_machines)]
fn inventory(
    nodes: std::sync::Arc<dyn tenka_sim_aws::inventory::ManagedNodes>,
    session: &tenka_sim_aws::sdk::Session,
    state: &std::sync::Arc<Mutex<crate::schema::Database>>,
    region: &str,
    instance: &str,
) -> Option<handoff::Revalidate> {
    let (session, state) = (session.clone(), state.clone());
    let (region, instance) = (region.to_owned(), instance.to_owned());
    let listed = move || {
        let mut db = state.lock().ok()?;
        tenka_sim_aws::inventory::listed(&mut db, &*nodes, &session, &region, &instance).ok()
    };
    let first = listed()?;
    Some(std::sync::Arc::new(move |_| {
        listed().is_some_and(|now| now == first)
    }))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::{cell::Cell, time::Duration};
    use tenka_sim_core::Task;

    #[derive(Default)]
    pub(super) struct TestHost {
        pub(super) now: Cell<i64>,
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

    #[test]
    fn handoffs_are_spent_before_parent_revalidation() {
        use std::sync::{
            Arc,
            atomic::{AtomicBool, Ordering},
        };
        let host = TestHost::default();
        let access = Access::new(&"o".repeat(64)).unwrap();
        let live = Arc::new(AtomicBool::new(true));
        let parent = live.clone();
        let identity = handoff::VerifiedParticipant {
            #[cfg(has_aws)]
            session: None,
            name: "participant".into(),
            expires: 120_000,
            inventory_available: false,
            bind: Arc::new(move |_| {
                let parent = parent.clone();
                Some(Arc::new(move |_| parent.load(Ordering::SeqCst)))
            }),
        };
        let issue = Request::post(handoff::PATH)
            .body(br#"{"parameterName":"/exercise/value","region":"us-east-1"}"#.to_vec())
            .unwrap();
        let handoff = || {
            let reply = access.issue_handoff(&host, &issue, Some(&identity));
            let body: serde_json::Value = serde_json::from_slice(reply.body()).unwrap();
            let code = body["Code"].as_str().unwrap();
            let key = digest(code.as_bytes());
            let state = access.sessions.lock().unwrap();
            assert_eq!(
                state.pending[&key].expires,
                (host.now.get() + 60_000).min(identity.expires)
            );
            Request::post("/_simulator/login")
                .header(header::CONTENT_TYPE, "application/x-www-form-urlencoded")
                .body(format!("handoff={code}").into_bytes())
                .unwrap()
        };
        let spent = handoff();
        live.store(false, Ordering::SeqCst);
        assert_eq!(access.login(&host, &spent).status(), 401);
        live.store(true, Ordering::SeqCst);
        assert_eq!(access.login(&host, &spent).status(), 401);
        assert!(access.sessions.lock().unwrap().pending.is_empty());
        let expired = handoff();
        host.now.set(60_000);
        assert_eq!(access.login(&host, &expired).status(), 401);
        host.now.set(60_001);
        let login = handoff();
        let reply = access.login(&host, &login);
        assert_eq!(reply.status(), 303);
        assert_eq!(access.login(&host, &login).status(), 401);
        let cookie = reply.headers()[header::SET_COOKIE]
            .to_str()
            .unwrap()
            .split(';')
            .next()
            .unwrap();
        let browser = |path| {
            Request::get(path)
                .header(header::COOKIE, cookie)
                .body(Vec::new())
                .unwrap()
        };
        let caps = browser("/_simulator/v1/capabilities");
        let key = access.browser_key(&caps).unwrap();
        assert_eq!(
            access.sessions.lock().unwrap().bound[&key].expires,
            identity.expires
        );
        let actor = access.handle(&host, &caps).unwrap();
        assert_eq!(actor.selected, "participant");
        assert_eq!(
            serde_json::to_value(actor.console_scope).unwrap(),
            serde_json::json!({"region":"us-east-1","parameterName":"/exercise/value"})
        );
        assert_eq!(
            access
                .handle(&host, &browser("/_simulator/v1/access"))
                .err()
                .unwrap()
                .status(),
            403
        );
        live.store(false, Ordering::SeqCst);
        assert_eq!(access.handle(&host, &caps).err().unwrap().status(), 401);
        host.now.set(identity.expires);
        assert_eq!(access.handle(&host, &caps).err().unwrap().status(), 401);
        assert!(access.sessions.lock().unwrap().bound.is_empty());
    }
}
pub(crate) mod terminal;
