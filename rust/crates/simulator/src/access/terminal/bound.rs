//! Terminals of participants: a page that may use the shell of one instance
//! and nothing else. Its cookie stands for the role session that asked for it,
//! and the role is checked again before every use.
use super::{
    super::{
        Access, Input, Key, Reply, cookie_expiry, digest, error, fresh, handoff::Binding, internal,
        timestamp,
    },
    code_form, destination, form_media,
};
use crate::vm::shell::Visitor;
use http::{Response, header};
use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex},
    time::Duration,
};
use tenka_sim_aws::{sdk::Session, ssm::sessions::Caller};
use tenka_sim_core::Host;
use tenka_sim_guest::qga::Context;
use tenka_sim_rules::{
    access::{active, full},
    handoff::Target,
    terminal::{self as rules, Entry},
};
use time::format_description::well_known::Rfc3339;
use tokio::time::Instant;

type Database = Arc<Mutex<crate::schema::Database>>;
const CONSOLE: &str = "/_simulator/console/";

#[derive(Clone)]
pub(crate) struct Bound {
    session: Session,
    pub(crate) region: String,
    pub(crate) instance: String,
    expires: i64,
    /// Ends the connections of the page with its cookie.
    pub(crate) open: Context,
}
impl Bound {
    pub(crate) fn caller(&self) -> Caller {
        Caller {
            session: self.session.clone(),
            bound: Some((self.region.clone(), self.instance.clone())),
        }
    }
    fn live(&self, host: &dyn Host, state: &Database) -> bool {
        active(host.unix_millis(), self.session.expires())
            && state
                .lock()
                .is_ok_and(|db| self.session.snapshot(&db).is_some())
    }
}

fn until(left_ms: i64) -> Context {
    let left = Duration::from_millis(left_ms.try_into().unwrap_or_default());
    Context::until(Instant::now() + left)
}

/// Connections of one sign-in to the console. A new sign-in of the browser
/// leaves a terminal in another tab open, and its own end ends that one too.
#[derive(Clone, Default)]
pub(crate) struct Pages {
    now: Arc<Context>,
    earlier: Vec<Arc<Context>>,
}
impl Pages {
    pub(crate) fn open(&mut self, left_ms: i64, before: Option<Self>) {
        self.now = Arc::new(until(left_ms));
        self.earlier = before
            .into_iter()
            .flat_map(|b| b.earlier.into_iter().chain([b.now]))
            .filter(|c| !c.is_cancelled())
            .collect();
    }
    pub(crate) fn end(&self) {
        self.earlier.iter().for_each(|c| c.cancel());
        self.now.cancel();
    }
}

impl Binding {
    /// The console of one instance has the shell of that instance too.
    pub(crate) fn page(&self, request: &Input) -> Option<Bound> {
        let Target::InstanceId(instance) = &self.scope.target else {
            return None;
        };
        if !request.uri().path().starts_with("/_simulator/v1/terminal-") {
            return None;
        }
        Some(Bound {
            session: self.session.clone()?,
            region: self.scope.region.clone(),
            instance: instance.clone(),
            expires: self.expires,
            open: Context::clone(&self.pages.now),
        })
    }
    /// CloudShell is there beside every page of the console.
    pub(crate) fn visitor(&self, request: &Input) -> Option<Visitor> {
        crate::cloudshell::asked(request).then_some(())?;
        Some(Visitor {
            session: self.session.clone()?,
            region: self.scope.region.clone(),
            alive: self.pages.now.clone(),
        })
    }
}

#[derive(Default)]
pub(crate) struct Terminals {
    pending: BTreeMap<Key, Bound>,
    open: BTreeMap<Key, Bound>,
}
impl Terminals {
    pub(crate) fn revoke(&mut self, key: &Key) {
        if let Some(page) = self.open.remove(key) {
            page.open.cancel();
        }
    }
    fn prune(&mut self, now: i64) {
        self.pending.retain(|_, b| active(now, b.expires));
        self.open.retain(|_, b| {
            let keep = active(now, b.expires);
            if !keep {
                b.open.cancel();
            }
            keep
        });
    }
}

/// What the cookie of a terminal opens.
pub(crate) enum Use {
    Reply(Reply),
    /// The page itself.
    Page,
    Request(Bound),
}

fn json(body: &serde_json::Value) -> Reply {
    Response::builder()
        .header(header::CONTENT_TYPE, "application/json")
        .body(format!("{body}\n").into_bytes())
        .expect("fixed headers")
}

impl Access {
    /// A code for one page. Nothing for a request that gets none: what answers
    /// without machines says why.
    pub(crate) fn issue_terminal(
        &self,
        host: &dyn Host,
        request: &Input,
        session: Option<&Session>,
        state: &Database,
    ) -> Option<Reply> {
        if request.uri().path() != rules::ISSUE || request.method() != "POST" {
            return None;
        }
        let (region, instance) = destination(request.body())?;
        if !rules::valid_target(region.clone(), instance.clone()) {
            return None;
        }
        let session = session?;
        if !super::may_start(session, state, &region, &instance) {
            return None;
        }
        let Some(code) = fresh(host) else {
            return Some(internal());
        };
        let now = host.unix_millis();
        let expires = tenka_sim_rules::handoff::expires(now, session.expires());
        let date = timestamp(expires).and_then(|t| t.format(&Rfc3339).ok())?;
        let mut sessions = self.sessions.lock().ok()?;
        let terminals = &mut sessions.terminals;
        terminals.prune(now);
        if full(terminals.pending.len(), false) {
            return Some(error(429, "Terminal handoff limit"));
        }
        terminals.pending.insert(
            digest(code.as_bytes()),
            Bound {
                session: session.clone(),
                region,
                instance,
                expires,
                open: Context::default(),
            },
        );
        Some(json(&serde_json::json!({"Code": code, "ExpiresAt": date})))
    }

    fn redeem_terminal(&self, host: &dyn Host, request: &Input, state: &Database) -> Option<Reply> {
        if !form_media(request) || !code_form(request) {
            return None;
        }
        let (_, code) = form_urlencoded::parse(request.body()).next()?;
        let key = digest(code.as_bytes());
        // Any attempt spends the code.
        let pending = self.sessions.lock().ok()?.terminals.pending.remove(&key);
        let mut bound = pending.filter(|b| active(host.unix_millis(), b.expires))?;
        if !bound.live(host, state) {
            return Some(error(403, "Participant session unavailable"));
        }
        let Some(token) = fresh(host) else {
            return Some(internal());
        };
        let now = host.unix_millis();
        bound.expires = bound.session.expires();
        let left = bound.expires.saturating_sub(now);
        bound.open = until(left);
        let expires = cookie_expiry(bound.expires)?;
        let old = self
            .cookie_value(request, true)
            .map(|value| digest(value.as_bytes()));
        let mut sessions = self.sessions.lock().ok()?;
        let terminals = &mut sessions.terminals;
        terminals.prune(now);
        if full(terminals.open.len(), false) {
            return Some(error(429, "Terminal session limit"));
        }
        if let Some(old) = old {
            terminals.revoke(&old);
        }
        terminals.open.insert(digest(token.as_bytes()), bound);
        drop(sessions);
        let reply = Response::builder()
            .status(303)
            .header(header::LOCATION, "/_simulator/console/#/terminal")
            .header(
                header::SET_COOKIE,
                self.cookie(request, "_terminal", &token, &expires),
            )
            .body(Vec::new());
        Some(reply.expect("fixed headers"))
    }

    /// Only after the checks of host and origin. The cookie opens no AWS,
    /// identity or operator route. Nothing for an unknown code or cookie.
    pub(crate) fn terminal(
        &self,
        host: &dyn Host,
        request: &Input,
        state: &Database,
    ) -> Option<Use> {
        match self.terminal_route(request) {
            Entry::Redeem => return self.redeem_terminal(host, request, state).map(Use::Reply),
            Entry::SessionUnavailable => {}
            _ => return None,
        }
        let key = digest(self.cookie_value(request, true)?.as_bytes());
        let bound = self.sessions.lock().ok()?.terminals.open.get(&key).cloned();
        let bound =
            bound.filter(|b| active(host.unix_millis(), b.expires) && !b.open.is_cancelled())?;
        if !bound.live(host, state) {
            return Some(Use::Reply(error(403, "Participant session unavailable")));
        }
        let path = percent_encoding::percent_decode_str(request.uri().path()).decode_utf8_lossy();
        if path.starts_with(CONSOLE) {
            return Some(Use::Page);
        }
        let origin = request
            .headers()
            .get(header::ORIGIN)
            .is_some_and(|v| !v.is_empty());
        Some(match (path.as_ref(), request.method().as_str()) {
            ("/_simulator/v1/terminal-context", "GET") => Use::Reply(json(
                &serde_json::json!({"Target": bound.instance, "Region": bound.region}),
            )),
            ("/_simulator/v1/terminal-control", "POST") => Use::Request(bound),
            ("/_simulator/v1/terminal-context" | "/_simulator/v1/terminal-control", _) => {
                Use::Reply(super::empty(405))
            }
            _ if !origin => Use::Reply(error(403, "Terminal Origin required")),
            _ => Use::Request(bound),
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_last_sign_in_of_a_browser_ends_the_terminals_of_the_earlier_ones() {
        let mut first = Pages::default();
        first.open(60_000, None);
        let terminal = first.now.clone();
        let mut second = Pages::default();
        second.open(60_000, Some(first));
        let mut third = Pages::default();
        third.open(60_000, Some(second));
        assert!(!terminal.is_cancelled() && !third.now.is_cancelled());
        third.end();
        assert!(terminal.is_cancelled() && third.now.is_cancelled());
        // Time ends a sign-in too.
        third.open(0, None);
        assert!(third.now.is_cancelled());
    }
}
