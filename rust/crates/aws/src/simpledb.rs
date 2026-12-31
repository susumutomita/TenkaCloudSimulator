//! SimpleDB Query transport. Account and region are fixed by the standalone
//! host. Continuation tokens are scoped to the simulator instance.
mod input;
mod store;
use crate::{roles::xml::escape, sdk::Verified};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::{Request, Response};
use rusqlite::Connection;
use std::sync::{
    Arc, Mutex, OnceLock, TryLockError,
    atomic::{AtomicBool, Ordering},
};
use std::time::Duration;
use tenka_sim_core::{
    Host,
    id::random_hex,
    policy::{ADMINISTRATOR, Decision, Identities},
};
use tenka_sim_rules::simpledb::{Attributes, INVALID, Result};

const ACCOUNT: &str = "000000000000";
const REGION: &str = "us-east-1";
const XML: &str = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n";
const INTERNAL: &str = "InternalError";
const DENIED: &str = "AccessDenied";
type Input = Request<Vec<u8>>;
type Reply = Response<Vec<u8>>;

pub fn matches(r: &Input) -> bool {
    let Some(service) = r
        .headers()
        .get("x-simulator-service")
        .filter(|v| *v == "sdb")
    else {
        return false;
    };
    // Select is dispatched before waiting for the DB. Preserve the precedence
    // of STS, Logs and IAM when the native selectors disagree.
    let auth = r
        .headers()
        .get("authorization")
        .map(|h| h.as_bytes())
        .unwrap_or_default();
    r.headers().get("x-amz-target").is_none_or(|v| v.is_empty())
        && !std::str::from_utf8(auth).is_ok_and(|v| v.contains("/sts/aws4_request"))
        && !crate::logs::matches(r)
        && !tenka_sim_rules::roles::http::matches(
            service.as_bytes(),
            &String::from_utf8_lossy(auth),
        )
}
pub fn capabilities() -> serde_json::Value {
    serde_json::from_str(include_str!("simpledb/capabilities.json")).expect("SimpleDB capabilities")
}
fn text(tag: &str, s: &str) -> String {
    if s.chars().any(|c| {
        matches!(c as u32,0..=8|11|12|14..=31|127..=132|134..=159|0xfdd0..=0xfdef)
            || (c as u32 & 0xffff) >= 0xfffe
    }) {
        format!("<{tag} encoding=\"base64\">{}</{tag}>", STANDARD.encode(s))
    } else {
        format!("<{tag}>{}</{tag}>", escape(s))
    }
}
fn attributes(attrs: &Attributes) -> String {
    let mut out = String::new();
    for (name, values) in attrs {
        let mut sorted: Vec<_> = values.iter().collect();
        sorted.sort_unstable();
        for value in sorted {
            out.push_str(&format!(
                "<Attribute>{}{}</Attribute>",
                text("Name", name),
                text("Value", value)
            ))
        }
    }
    out
}
fn item_xml(name: &str, attrs: &Attributes) -> String {
    format!("<Item>{}{}</Item>", text("Name", name), attributes(attrs))
}
fn page(tag: &str, body: String, token: &str) -> String {
    let next = if token.is_empty() {
        String::new()
    } else {
        text("NextToken", token)
    };
    format!("<{tag}Result>{body}{next}</{tag}Result>")
}
struct SelectBudget<'a> {
    host: &'a dyn Host,
    started: Duration,
}

impl<'a> SelectBudget<'a> {
    fn start(host: &'a dyn Host) -> Self {
        Self {
            host,
            started: host.elapsed(),
        }
    }

    fn remaining(&self) -> Result<Duration> {
        Duration::from_secs(5)
            .checked_sub(self.host.elapsed().saturating_sub(self.started))
            .filter(|left| !left.is_zero())
            .ok_or("QueryTimeout")
    }

    fn acquire<'b>(
        &self,
        state: &'b Mutex<Connection>,
    ) -> Result<std::sync::MutexGuard<'b, Connection>> {
        loop {
            let remaining = self.remaining()?;
            match state.try_lock() {
                Ok(db) => return Ok(db),
                Err(TryLockError::Poisoned(_)) => return Err(INTERNAL),
                Err(TryLockError::WouldBlock) => self
                    .host
                    .blocking_sleep(remaining.min(Duration::from_millis(5)))
                    .map_err(|_| INTERNAL)?,
            }
        }
    }
}

fn run(
    s: &store::Store<'_>,
    host: &dyn Host,
    q: &input::Form,
    budget: Option<&SelectBudget<'_>>,
) -> Result<String> {
    let d = &q.domain;
    let item = &q.item;
    let token = q.token.as_deref().unwrap_or_default();
    match q.action.as_str() {
        "CreateDomain" => s.create(d)?,
        "DeleteDomain" => s.delete(d)?,
        "PutAttributes" => s.put(d, item, &q.values, &q.replace, q.condition.as_ref())?,
        "DeleteAttributes" => s.remove(d, item, &q.removals, q.condition.as_ref())?,
        "GetAttributes" => {
            return Ok(format!(
                "<GetAttributesResult>{}</GetAttributesResult>",
                attributes(&s.get(d, item, &q.names)?)
            ));
        }
        "DomainMetadata" => {
            let t = s.metadata(host, d)?;
            let mut out = String::from("<DomainMetadataResult>");
            for (tag, value) in [
                ("ItemCount", t.item_count),
                ("ItemNamesSizeBytes", t.item_names_size_bytes),
                ("AttributeNameCount", t.attribute_name_count),
                ("AttributeNamesSizeBytes", t.attribute_names_size_bytes),
                ("AttributeValueCount", t.attribute_value_count),
                ("AttributeValuesSizeBytes", t.attribute_values_size_bytes),
                ("Timestamp", t.timestamp),
            ] {
                out.push_str(&text(tag, &value.to_string()))
            }
            out.push_str("</DomainMetadataResult>");
            return Ok(out);
        }
        "ListDomains" => {
            let (names, next) = s.list(q.limit, token)?;
            return Ok(page(
                "ListDomains",
                names.iter().map(|v| text("DomainName", v)).collect(),
                &next,
            ));
        }
        "Select" => {
            if q.token.is_some() && token.is_empty() {
                return Err("InvalidNextToken");
            }
            let (items, next) = s.select(
                budget.ok_or(INTERNAL)?,
                q.plan.as_ref().ok_or(INTERNAL)?,
                &q.expression,
                q.consistent,
                token,
            )?;
            return Ok(page("Select", items.concat(), &next));
        }
        _ => return Err("InvalidAction"),
    }
    Ok(String::new())
}

fn region_error(r: &Input, message: &str) -> Reply {
    let resource = escape(r.uri().path());
    Response::builder().status(400).header("content-type","application/xml").body(format!("{XML}<Error><Code>{INVALID}</Code><Message>{message}</Message><Resource>{resource}</Resource><RequestId></RequestId></Error>").into_bytes()).expect("SimpleDB scope failure")
}
fn admitted(r: &Input) -> bool {
    r.method() == "POST"
        && r.uri().path() == "/"
        && r.uri().query().is_none_or(str::is_empty)
        && r.headers()
            .get("content-type")
            .and_then(|v| v.to_str().ok())
            .is_some_and(|v| {
                tenka_sim_rules::logs::matches_media_type(v, "application/x-www-form-urlencoded")
            })
}

pub fn handle(
    state: &Mutex<Connection>,
    host: &dyn Host,
    key: &OnceLock<[u8; 32]>,
    principal: &str,
    bound: bool,
    r: &Input,
) -> Reply {
    let h = r.headers();
    if h.get("x-simulator-region")
        .is_some_and(|v| !v.is_empty() && v != REGION)
    {
        return region_error(r, "Unsupported configured region.");
    }
    if h.get_all("x-simulator-service").iter().count() != 1
        || h.get_all("x-simulator-region").iter().count() > 1
    {
        return region_error(r, "Ambiguous service or region.");
    }
    let mut builder = Response::builder().header("content-type", "text/xml; charset=utf-8");
    let mut decision = None;
    let oversized = admitted(r) && r.body().len() > 1 << 20;
    if oversized && r.version() == http::Version::HTTP_11 {
        builder = builder.header("connection", "close")
    }
    let id = random_hex::<16>(host);
    let result = (|| {
        if !admitted(r) || oversized {
            return Err(INVALID);
        }
        let q = input::parse(r.body())?;
        let budget = q.plan.as_ref().map(|_| SelectBudget::start(host));
        let mut db = match &budget {
            Some(budget) => budget.acquire(state)?,
            None => state.lock().map_err(|_| INTERNAL)?,
        };
        let tx = db.transaction().map_err(|_| INTERNAL)?;
        let snapshot = if let Some(role) = r.extensions().get::<Verified>().and_then(Verified::role)
        {
            role.snapshot(&tx)
                .filter(|_| role.name() == principal && role.expires() > host.unix_millis())
                .ok_or(DENIED)?
        } else {
            Identities::snapshot_in(
                &tx,
                if principal.is_empty() {
                    ADMINISTRATOR
                } else {
                    principal
                },
            )
            .map_err(|_| DENIED)?
        };
        let resource = if q.action == "ListDomains" {
            "*".into()
        } else {
            format!("arn:aws:sdb:{REGION}:{ACCOUNT}:domain/{}", q.domain)
        };
        let d = if bound {
            Decision::ImplicitDeny
        } else {
            snapshot.decision(&format!("sdb:{}", q.action), &resource)
        };
        decision = Some(d.as_str());
        if d != Decision::Allowed {
            return Err(DENIED);
        }
        if key.get().is_none() {
            let mut fresh = [0; 32];
            host.random(&mut fresh).map_err(|_| INTERNAL)?;
            let _ = key.set(fresh);
        }
        let s = store::Store::new(&tx, ACCOUNT, REGION, key.get().ok_or(INTERNAL)?);
        let out = run(&s, host, &q, budget.as_ref())?;
        if let Some(budget) = &budget {
            budget.remaining()?;
        }
        if r.extensions()
            .get::<Arc<AtomicBool>>()
            .is_some_and(|v| v.load(Ordering::Acquire))
        {
            return Err(INTERNAL);
        }
        tx.commit().map_err(|_| INTERNAL)?;
        Ok((format!("{}Response", q.action), out))
    })();
    if let Some(d) = decision {
        builder = builder.header("x-simulator-iam-decision", d)
    }
    let (tag, out) = match result {
        Ok(reply) => reply,
        Err(code) => {
            let status = match code {
                DENIED => 403,
                "AttributeDoesNotExist" => 404,
                "ConditionalCheckFailed"
                | "MultiValuedAttribute"
                | "NumberItemAttributesExceeded" => 409,
                "QueryTimeout" => 408,
                INTERNAL => 500,
                _ => 400,
            };
            builder = builder.status(status);
            (
                "Response".to_owned(),
                format!(
                    "<Errors><Error><Code>{code}</Code><Message>{code}</Message></Error></Errors>"
                ),
            )
        }
    };
    let id = id.unwrap_or_else(|_| "0".repeat(32));
    builder.body(format!("{XML}<{tag} xmlns=\"http://sdb.amazonaws.com/doc/2009-04-15/\">{out}<ResponseMetadata><RequestId>{id}</RequestId></ResponseMetadata></{tag}>").into_bytes()).expect("SimpleDB response")
}
