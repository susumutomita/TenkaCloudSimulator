//! Lists for the console of the operator: what the AWS Emulator stores for the
//! services that it owns. An item never holds an address or a credential of it.
mod call;
mod identity;
mod listing;
mod services;
mod single;

use crate::{
    Input, Reply,
    clock::{Ctx, Ended},
    emulator::Emulator,
    form::Form,
    gate::Busy,
    routes::Assignments,
    start::Start,
};
use call::{Refusal, Source};
use http::{HeaderValue, Method, StatusCode, header};
use listing::{Item, LISTINGS, Listing};
use serde_json::{Value, json};
use std::{collections::BTreeMap, sync::Arc, time::Duration};
use tenka_sim_rules::aws::REGIONS;
use tokio::sync::watch;

/// The route of these lists. Its caller admits only the operator.
pub const PATH: &str = "/_simulator/v1/emulator-resources/";

/// The time of all calls for one list together.
const DEADLINE: Duration = Duration::from_secs(25);

/// Tenka still has to make or to remove its part of a stack.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Unfinished {
    /// Nobody tries this again.
    pub failed: bool,
}

/// A resource that Tenka adds to a stack.
#[derive(Clone, Debug, Default)]
pub struct OwnRow {
    /// The ID of its event.
    pub id: String,
    pub logical: String,
    pub physical: String,
    pub kind: String,
    pub time: String,
}

#[derive(Clone, Debug, Default)]
pub struct OwnPart {
    pub rows: Vec<OwnRow>,
    pub outputs: BTreeMap<String, String>,
}

/// The parts that Tenka makes of the stacks, while no request changes them.
pub trait View {
    /// A stack that Tenka has not made whole. One without an ID is found by its name.
    fn unfinished(&self, region: &str, id: &str, name: &str) -> Option<Unfinished>;
    /// What Tenka added to the whole stack with this ID.
    fn part(&self, region: &str, id: &str) -> Option<OwnPart>;
}

pub trait OwnParts: Send + Sync {
    fn read(&self, ctx: &Ctx) -> Result<Box<dyn View + '_>, Busy>;
}

pub struct Resources {
    emulator: Arc<Emulator>,
    routes: Arc<Assignments>,
    parts: Option<Arc<dyn OwnParts>>,
    stop: watch::Receiver<bool>,
}

/// An answer that is no list.
struct Refused(StatusCode, String);

fn refused<T>(status: StatusCode, message: &str) -> Result<T, Refused> {
    Err(Refused(status, message.into()))
}

/// JSON as Go writes it. These characters are only inside of texts.
fn json_text(value: &Value) -> String {
    value
        .to_string()
        .replace('&', r"\u0026")
        .replace('<', r"\u003c")
        .replace('>', r"\u003e")
        .replace('\u{2028}', r"\u2028")
        .replace('\u{2029}', r"\u2029")
}

fn answer(status: StatusCode, value: &Value) -> Reply {
    let mut reply = Reply::new((json_text(value) + "\n").into_bytes());
    *reply.status_mut() = status;
    let media = HeaderValue::from_static("application/json");
    reply.headers_mut().insert(header::CONTENT_TYPE, media);
    reply
}

/// Tells the operator which call failed. An error message of the emulator can hold
/// its address, so only its code is repeated.
fn failure(error: &anyhow::Error) -> String {
    let Some(Refusal { operation, code }) = error.downcast_ref() else {
        return "The AWS Emulator is unavailable or gave an invalid answer.".into();
    };
    let named = (1..=100).contains(&code.len())
        && code.starts_with(|first: char| first.is_ascii_alphabetic())
        && code.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'.');
    if named {
        format!("The AWS Emulator refused {operation}: {code}.")
    } else {
        format!("The AWS Emulator refused {operation}.")
    }
}

impl Resources {
    pub fn new(start: &Start, parts: Option<Arc<dyn OwnParts>>) -> Self {
        Self {
            emulator: start.emulator.clone(),
            routes: start.routes.clone(),
            parts,
            stop: start.stop.clone(),
        }
    }

    /// Whether the emulator keeps the listed resources.
    fn keeps(&self, listing: &Listing) -> bool {
        self.routes.delegated(listing.service)
            || listing.service == "codebuild" && self.routes.divided("codebuild")
    }

    /// The services whose resources the emulator keeps. The value is "all", or "part"
    /// when Tenka still owns the rest of the service.
    pub fn services(&self) -> BTreeMap<&'static str, &'static str> {
        let kept = LISTINGS.iter().filter(|listing| self.keeps(listing));
        kept.map(|listing| {
            let whole = self.routes.delegated(listing.service);
            (listing.service, if whole { "all" } else { "part" })
        })
        .collect()
    }

    fn list(&self, listing: &Listing, name: &str, query: &Form) -> Result<Value, Refused> {
        let region = query.get("region");
        let ctx = Ctx::lasting(DEADLINE).stopped_by(self.stop.clone());
        let source = Source {
            emulator: &self.emulator,
            ctx: &ctx,
            region: if listing.global { "us-east-1" } else { region },
        };
        if name != listing.service {
            return self.single(&source, name, region, query);
        }
        let (items, truncated) = self.whole_list(&source, listing, region)?;
        let items: Vec<_> = items.into_iter().map(|item| item.fields).collect();
        Ok(json!({"Service": name, "Region": region, "Items": items, "Truncated": truncated}))
    }

    /// Reads the whole list before anybody gets it, so that a console that reads slowly
    /// never holds up a change. A call that changes a stack or a user pool holds its
    /// gate to its end.
    fn whole_list(
        &self,
        source: &Source<'_>,
        listing: &Listing,
        region: &str,
    ) -> Result<(Vec<Item>, bool), Refused> {
        let busy = |Busy(ended)| match ended {
            Ended::Late => Refused(
                StatusCode::SERVICE_UNAVAILABLE,
                "Another request is using these resources. Try again later.".into(),
            ),
            Ended::Stopped => gone(&Ended::Stopped.into()),
        };
        let parts = self.parts.as_ref();
        let parts = parts.filter(|_| listing.service == "cloudformation");
        let view = parts.map(|parts| parts.read(source.ctx)).transpose();
        let view = view.map_err(busy)?;
        let pools = (listing.service == "cognito-idp").then(|| &self.emulator.pools);
        let pools = pools.map(|pools| pools.read(source.ctx)).transpose();
        let _place = pools.map_err(busy)?;
        let listed = listing.read(source, region).map_err(|error| gone(&error))?;
        // The last answer can take longer to read than to arrive.
        source.ctx.check().map_err(|ended| gone(&ended.into()))?;
        let (mut items, truncated) = listed;
        if let Some(view) = view {
            // The emulator knows only its own part of a stack, and would report that
            // one as complete. A create with a lost result left no ID.
            for item in &mut items {
                let text = |name: &str| item.fields[name].as_str().unwrap_or_default();
                if view.unfinished(region, text("id"), text("name")).is_some() {
                    item.fields.insert("status".into(), "INCOMPLETE".into());
                }
            }
        }
        Ok((items, truncated))
    }
}

fn gone(error: &anyhow::Error) -> Refused {
    Refused(StatusCode::BAD_GATEWAY, failure(error))
}

fn asked(known: Option<&Resources>, name: &str, query: &str) -> Result<Value, Refused> {
    let service = single::service_of(name).unwrap_or(name);
    let Some(listing) = LISTINGS.iter().find(|listing| listing.service == service) else {
        return refused(
            StatusCode::NOT_FOUND,
            "Resources of this service cannot be listed.",
        );
    };
    let query = Form::parse(query)
        .filter(|query| query.all("region").len() == 1 && REGIONS.contains(&query.get("region")));
    let Some(query) = query else {
        return refused(StatusCode::BAD_REQUEST, "Name one Region of the simulator.");
    };
    let Some(known) = known.filter(|known| known.keeps(listing)) else {
        return refused(
            StatusCode::CONFLICT,
            "The AWS Emulator does not own this service.",
        );
    };
    known.list(listing, name, &query)
}

/// Answers a request of the operator for a path below `PATH`. Nothing is listed
/// without an emulator.
pub fn serve(known: Option<&Resources>, request: &Input) -> Reply {
    if request.method() != Method::GET {
        let error = json!({"error": "This resource is read-only."});
        let mut reply = answer(StatusCode::METHOD_NOT_ALLOWED, &error);
        let only = HeaderValue::from_static("GET");
        reply.headers_mut().insert(header::ALLOW, only);
        return reply;
    }
    let uri = request.uri();
    let name = uri.path().strip_prefix(PATH).unwrap_or_default();
    match asked(known, name, uri.query().unwrap_or_default()) {
        Ok(list) => answer(StatusCode::OK, &list),
        Err(Refused(status, message)) => answer(status, &json!({"error": message})),
    }
}

#[test]
fn an_error_repeats_only_a_code() {
    let error = |code: &str| {
        let code = code.to_owned();
        let operation = "ListTables";
        failure(&Refusal { operation, code }.into())
    };
    assert_eq!(
        error("AccessDenied.Now"),
        "The AWS Emulator refused ListTables: AccessDenied.Now."
    );
    for code in ["", "at http://127.0.0.1:1", "1x"] {
        assert_eq!(error(code), "The AWS Emulator refused ListTables.");
    }
    let other = failure(&anyhow::anyhow!("connect to 127.0.0.1:1"));
    assert!(other.starts_with("The AWS Emulator is unavailable"));
}
