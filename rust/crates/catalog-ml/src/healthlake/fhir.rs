//! The FHIR R4 endpoint of a data store. AWS serves it at
//! `https://healthlake.{region}.amazonaws.com/datastore/{datastoreId}/r4/`,
//! signed for healthlake, and it is not part of the official model. The
//! simulator serves the same path on its own port.
use super::{
    Fail, Fields, Refusal, active, invalid,
    page::Page,
    resource::{SENT_BYTES, decode, is_id, text},
    search::{self, Search},
    store::{self, Key, Stored},
};
use http::{Method, Request, Response, StatusCode};
use rusqlite::Transaction;
use tenka_sim_aws_catalog::{
    attach::internal,
    form::{self, Form},
    lookup::lookup_path,
    mutation,
    raw::{Raw, encode, encode_text, unique_object},
    route::rest_service,
    traffic::{Traffic, Visit, denied, path},
};
use time::OffsetDateTime;

pub(crate) const TRAFFIC: Traffic = Traffic {
    model: super::MODEL,
    owns,
    serve,
};

fn owns(request: &Request<Vec<u8>>) -> bool {
    rest_service(request) == super::MODEL && path(request).starts_with("/datastore/")
}

fn serve(visit: &mut Visit<'_>) -> Response<Vec<u8>> {
    let mut decision = None;
    let reply = answer(visit, &mut decision).unwrap_or_else(|fail| {
        let denied = matches!(&fail, Fail::Failure(failure) if failure.fault.kind == "denied");
        let refusal = refused(fail);
        let outcome = encode(&refusal.outcome()).unwrap_or_default();
        Reply {
            status: refusal.status,
            headers: denied
                .then(|| ("x-amzn-errortype", "AccessDeniedException".to_owned()))
                .into_iter()
                .collect(),
            body: Some(outcome),
        }
    });
    let mut response = Response::new(Vec::new());
    *response.status_mut() = reply.status;
    let fixed = [("cache-control", "no-store".to_owned())];
    let media = reply
        .body
        .as_ref()
        .map(|_| ("content-type", "application/fhir+json".to_owned()));
    let decision = decision.map(|decision| ("x-simulator-iam-decision", decision));
    for (name, value) in fixed
        .into_iter()
        .chain(media)
        .chain(decision)
        .chain(reply.headers)
    {
        if let Ok(value) = http::HeaderValue::from_str(&value) {
            response.headers_mut().insert(name, value);
        }
    }
    *response.body_mut() = reply.body.unwrap_or_default();
    response
}

fn refused(fail: Fail) -> Refusal {
    match fail {
        Fail::Refused(refusal) => refusal,
        Fail::Full => store::full(),
        Fail::Failure(failure) => match failure.fault.kind.as_str() {
            "denied" => Refusal::new(StatusCode::FORBIDDEN, "forbidden", failure.fault.message),
            "internal" => Refusal::new(
                StatusCode::INTERNAL_SERVER_ERROR,
                "exception",
                "The local FHIR interaction could not be completed.",
            ),
            _ => invalid("invalid", failure.fault.message),
        },
    }
}

/// An interaction with a data store, by the name of its IAM action.
#[derive(Clone, Copy, Debug, PartialEq)]
enum Action {
    SearchWithGet,
    SearchWithPost,
    CreateResource,
    ReadResource,
    UpdateResource,
    DeleteResource,
}

/// The interaction of a method and a path below `r4/`, with its resource type
/// and id.
fn route<'a>(method: &Method, path: &'a str) -> Option<(Action, &'static str, &'a str)> {
    let (kind, rest) = match path.split_once('/') {
        Some((kind, rest)) => (kind, Some(rest)),
        None => (path, None),
    };
    let kind = search::served(kind)?;
    let (action, id) = match (rest, method) {
        (None, &Method::GET) => (Action::SearchWithGet, ""),
        (None, &Method::POST) => (Action::CreateResource, ""),
        (Some("_search"), &Method::POST) => (Action::SearchWithPost, ""),
        (Some(id), method) if is_id(id) => match *method {
            Method::GET => (Action::ReadResource, id),
            Method::PUT => (Action::UpdateResource, id),
            Method::DELETE => (Action::DeleteResource, id),
            _ => return None,
        },
        _ => return None,
    };
    Some((action, kind, id))
}

/// The id of the data store and the rest of the path.
fn address(path: &str) -> Option<(&str, &str)> {
    let (id, rest) = path
        .strip_prefix("/datastore/")?
        .split_once("/r4/")
        .filter(|(id, _)| (1..=32).contains(&id.len()))?;
    let plain = id.bytes().all(|b| b.is_ascii_alphanumeric()) && !rest.contains('\n');
    plain.then_some((id, rest))
}

/// The headers that change what an interaction does, with the interactions
/// that apply them. Elsewhere they are refused.
const HEADERS: &[(&str, &[Action])] = &[
    (
        "If-Match",
        &[Action::UpdateResource, Action::DeleteResource],
    ),
    ("If-None-Match", &[Action::UpdateResource]),
    ("If-None-Exist", &[]),
    ("If-Modified-Since", &[]),
    ("X-Amz-Fhir-Idempotency-Key", &[]),
    ("X-Amzn-Healthlake-Fhir-Validation-Level", &[]),
];

struct Reply {
    status: StatusCode,
    headers: Vec<(&'static str, String)>,
    body: Option<Vec<u8>>,
}

fn unsupported(message: impl Into<String>) -> Refusal {
    Refusal::new(StatusCode::NOT_IMPLEMENTED, "not-supported", message)
}

fn answer(visit: &mut Visit<'_>, decision: &mut Option<String>) -> Result<Reply, Fail> {
    let path = visit.path();
    let Some((id, rest)) = address(&path) else {
        return Err(Refusal::new(
            StatusCode::NOT_FOUND,
            "not-found",
            "A FHIR endpoint has the path /datastore/{datastoreId}/r4/.",
        )
        .into());
    };
    let region = visit.region()?;
    let Some((action, kind, item)) = route(visit.request.method(), rest) else {
        return Err(unsupported(format!(
            "The simulator serves create, read, update, delete and search of {} only.",
            search::names()
        ))
        .into());
    };
    let datastore = format!(
        "arn:aws:healthlake:{region}:{}:datastore/fhir/{id}",
        visit.account
    );
    let decided = visit.decide(&format!("healthlake:{action:?}"), &datastore)?;
    let allowed = decided == "allowed";
    let refusal = denied(&decided);
    *decision = Some(decided);
    if !allowed {
        return Err(refusal.into());
    }
    for (name, actions) in HEADERS {
        if !visit.header(name).is_empty() && !actions.contains(&action) {
            return Err(unsupported(format!(
                "The simulator does not support the header {name} on this interaction."
            ))
            .into());
        }
    }
    let (parameters, resource) = read(visit, action, kind, item)?;
    let mut call = Interaction {
        action,
        kind,
        id: item.into(),
        base: format!("{}/datastore/{id}/r4/", visit.origin().unwrap_or_default()),
        datastore,
        if_match: visit.header("if-match").into(),
        if_none_match: visit.header("if-none-match").into(),
        now: visit.clock(),
    };
    if action == Action::CreateResource {
        // The server assigns the id; one in the body is ignored, as R4 defines.
        call.id = visit.issue("uuid")?;
    }
    let tx = mutation::begin(visit.request, visit.db).map_err(|_| internal())?;
    let store = active(&tx, &call.datastore, call.now)?;
    let strategy = lookup_path(
        &store.document,
        "IdentityProviderConfiguration.AuthorizationStrategy",
    );
    if strategy.is_some() && text(strategy) != "AWS_AUTH" {
        return Err(unsupported(
            "This data store authorizes FHIR requests with SMART on FHIR tokens, which the simulator does not validate.",
        )
        .into());
    }
    let reply = call.run(&tx, &parameters, resource)?;
    mutation::commit(visit.request, tx).map_err(|_| internal())?;
    Ok(reply)
}

/// The parameters and the resource of the request.
fn read(
    visit: &Visit<'_>,
    action: Action,
    kind: &str,
    id: &str,
) -> Result<(Form, Option<Fields>), Refusal> {
    let query = visit.request.uri().query().unwrap_or_default();
    let Some(mut parameters) = form::fields(query.as_bytes()) else {
        return Err(invalid("invalid", "The query string is malformed."));
    };
    let body = visit.request.body();
    if body.len() > SENT_BYTES {
        return Err(Refusal::new(
            StatusCode::PAYLOAD_TOO_LARGE,
            "too-long",
            format!("The simulator accepts a request body of at most {SENT_BYTES} bytes."),
        ));
    }
    let mut resource = None;
    match action {
        Action::SearchWithPost if body.is_empty() => return Ok((parameters, None)),
        Action::SearchWithPost => {
            let media = visit.header("content-type").as_bytes();
            if !form::is_form(media) || !parameters.is_empty() {
                return Err(invalid(
                    "invalid",
                    "Send the parameters of _search either in the URL or in an application/x-www-form-urlencoded body.",
                ));
            }
            return match form::fields(body) {
                Some(parameters) => Ok((parameters, None)),
                None => Err(invalid("invalid", "The form body is malformed.")),
            };
        }
        Action::CreateResource | Action::UpdateResource => {
            let (sent, fields) = decode(body)?;
            if sent != kind {
                return Err(invalid(
                    "invalid",
                    format!("The body holds a {sent}, but the URL names {kind}."),
                ));
            }
            if action == Action::UpdateResource && text(fields.get("id")) != id {
                return Err(invalid("invalid", "The body must carry the id of the URL."));
            }
            resource = Some(fields);
        }
        _ => {}
    }
    if action != Action::SearchWithGet {
        if let Some(format) = parameters.remove(b"_format".as_slice()) {
            search::format(&format[0])?;
        }
        if !parameters.is_empty() {
            return Err(unsupported(
                "The simulator does not support conditional interactions: only _format may be a parameter here.",
            ));
        }
    }
    if resource.is_none() && !body.is_empty() {
        return Err(invalid(
            "invalid",
            "This interaction takes no request body.",
        ));
    }
    Ok((parameters, resource))
}

/// One authorized interaction.
struct Interaction {
    action: Action,
    kind: &'static str,
    id: String,
    base: String,
    datastore: String,
    if_match: String,
    if_none_match: String,
    now: OffsetDateTime,
}

impl Interaction {
    fn run(
        &self,
        tx: &Transaction<'_>,
        parameters: &Form,
        resource: Option<Fields>,
    ) -> Result<Reply, Fail> {
        if matches!(self.action, Action::SearchWithGet | Action::SearchWithPost) {
            return self.search(tx, parameters);
        }
        let key = Key {
            datastore: &self.datastore,
            kind: self.kind,
            id: &self.id,
        };
        let stored = store::load(tx, &key)?;
        precondition(&self.if_match, &self.if_none_match, &stored)?;
        let named = || format!("{}/{}", self.kind, self.id);
        match self.action {
            Action::ReadResource | Action::DeleteResource if stored.version == 0 => {
                Err(Refusal::new(
                    StatusCode::NOT_FOUND,
                    "not-found",
                    format!("{} does not exist.", named()),
                )
                .into())
            }
            Action::DeleteResource => {
                if stored.body.is_some() {
                    store::write(tx, &key, &stored, None, self.now)?;
                }
                Ok(Reply {
                    status: StatusCode::NO_CONTENT,
                    headers: Vec::new(),
                    body: None,
                })
            }
            Action::ReadResource if stored.body.is_none() => Err(Refusal::new(
                StatusCode::GONE,
                "deleted",
                format!("{} was deleted.", named()),
            )
            .into()),
            Action::ReadResource => Ok(self.reply(StatusCode::OK, stored)),
            _ => {
                let status = if stored.body.is_some() {
                    StatusCode::OK
                } else {
                    StatusCode::CREATED
                };
                let written = store::write(tx, &key, &stored, resource, self.now)?;
                Ok(self.reply(status, written))
            }
        }
    }

    /// One resource, its version as ETag and, when it is new, its Location.
    fn reply(&self, status: StatusCode, stored: Stored) -> Reply {
        let version = stored.version;
        let mut headers = vec![("etag", format!("W/\"{version}\""))];
        if status == StatusCode::CREATED {
            let Self { base, kind, id, .. } = self;
            headers.push(("location", format!("{base}{kind}/{id}/_history/{version}")));
        }
        Reply {
            status,
            headers,
            body: Some(stored.body.unwrap_or_default().into_bytes()),
        }
    }

    fn search(&self, tx: &Transaction<'_>, parameters: &Form) -> Result<Reply, Fail> {
        let mut page = Page::new(Search::parse(self.kind, parameters)?);
        store::each(
            tx,
            &self.datastore,
            self.kind,
            |id, body| match unique_object(body.as_bytes()) {
                Some(resource) => page.take(id, Raw::Object(resource)),
                None => true,
            },
        )?;
        let bundle = page.bundle(&format!("{}{}", self.base, self.kind));
        Ok(Reply {
            status: StatusCode::OK,
            headers: Vec::new(),
            body: Some(encode_text(&bundle).map_err(|_| internal())?),
        })
    }
}

fn precondition(if_match: &str, if_none_match: &str, stored: &Stored) -> Result<(), Refusal> {
    let failed = |message| {
        Err(Refusal::new(
            StatusCode::PRECONDITION_FAILED,
            "conflict",
            message,
        ))
    };
    if !if_none_match.is_empty() {
        if if_none_match != "*" {
            return Err(invalid("value", "If-None-Match takes only * on an update."));
        }
        if stored.body.is_some() {
            return failed("The resource exists.");
        }
    }
    let named = if_match.strip_prefix("W/").unwrap_or(if_match);
    if !if_match.is_empty() && (stored.body.is_none() || named != format!("\"{}\"", stored.version))
    {
        return failed("If-Match does not name the current version of the resource.");
    }
    Ok(())
}
