//! One authenticated request: admission, its operation and the answer.
use super::*;
use crate::bedrock_runtime::{Inference, Operation as Generation};
use files::Place;
use http::{HeaderValue, Response, StatusCode, header};
use models::Mapped;
use request::{Call, Input, Operation};
use serde_json::{Value, json};
use std::sync::{Arc, atomic::AtomicBool};
use tenka_sim_core::policy::Identities;
use workspaces::Listing;

/// The exercise identity of a request. It is ordinary unless the request has
/// temporary credentials or comes from a console page with a narrower scope.
pub struct Caller<'a> {
    pub principal: &'a str,
    pub ordinary: bool,
}

/// What an operation answers: its JSON, or the reply of the local model.
enum Answer {
    Body(Vec<u8>),
    Message(Response<Value>),
}

/// The headers that an answer has even when it is a refusal.
#[derive(Default)]
struct Noted {
    workspace: Option<String>,
    decision: Option<Decision>,
}

/// What the endpoint serves and its local limits.
pub fn capabilities(inference: Option<&Inference>) -> Value {
    let models = mapped(inference).ids;
    json!({
        "protocol": format!("REST/JSON /v1, SigV4 service name {SERVICE}"),
        "operations": request::operations(),
        "reference": "/_simulator/docs/claude-platform.html",
        "inference": {
            "enabled": !models.is_empty(), "models": models, "streaming": false, "content": "text only",
            "answeredBy": "a local model that the operator selected, not Claude",
            "persistence": "none: prompts and answers are not stored or logged"
        },
        "limits": {
            "workspaces": workspaces::LIMIT, "workspaceRecords": workspaces::RECORDS, "tagsPerWorkspace": workspaces::TAGS,
            "fileBytes": files::FILE_BYTES, "storedBytes": files::STORED_BYTES, "files": files::FILES
        }
    })
}

fn mapped(inference: Option<&Inference>) -> Mapped<'_> {
    Mapped {
        backend: inference.map_or("", Inference::backend_name),
        ids: inference
            .map(Inference::claude_model_ids)
            .unwrap_or_default(),
    }
}

/// Serves a request that `matches` accepted. The state is locked only while it
/// is used, never while a local model answers.
pub fn handle(
    state: &State,
    host: &dyn Host,
    inference: Option<&Inference>,
    caller: &Caller<'_>,
    request: &Input,
) -> std::result::Result<Response<Vec<u8>>, String> {
    let request_id = format!("req_01{}", &id::random_text(host)?[..22]);
    let mut uuid = id::random_hex::<16>(host)?;
    for index in [20, 16, 12, 8] {
        uuid.insert(index, '-');
    }
    let mut noted = Noted::default();
    let answer = serve(state, host, inference, caller, request, &mut noted);
    let mut reply = match answer {
        Ok(Answer::Body(body)) => Response::new(body),
        Ok(Answer::Message(reply)) => flat(reply)?,
        Err(error) => refusal(error, &request_id)?,
    };
    let length = reply.body().len();
    let headers = reply.headers_mut();
    let mut set = |name: &'static str, value: &str| {
        HeaderValue::from_str(value)
            .map(|value| headers.insert(name, value))
            .map_err(|e| e.to_string())
    };
    set("request-id", &request_id)?;
    set("x-amzn-requestid", &uuid)?;
    if let Some(workspace) = noted.workspace {
        set("anthropic-workspace-id", &workspace)?;
    }
    if let Some(decision) = noted.decision {
        set("x-simulator-iam-decision", decision.as_str())?;
    }
    set("content-type", "application/json")?;
    headers.insert(header::CONTENT_LENGTH, length.into());
    Ok(reply)
}

fn flat(reply: Response<Value>) -> std::result::Result<Response<Vec<u8>>, String> {
    let (parts, value) = reply.into_parts();
    let body = encode(&value).map_err(|_| "a JSON value has no text".to_owned())?;
    Ok(Response::from_parts(parts, body))
}

fn refusal(error: Error, request_id: &str) -> std::result::Result<Response<Vec<u8>>, String> {
    let error = match error {
        // The version has no influence on the envelope.
        Error::Inference(error) => match error.response(Generation::Claude(""), request_id) {
            Some(reply) => return flat(reply),
            None => Error::State,
        },
        other => other,
    };
    let fault = match error {
        Error::Refused(fault) => fault,
        _ => Fault {
            status: 500,
            kind: "api_error",
            message: "The local Claude Platform on AWS state could not be used.".into(),
            code: None,
            last: false,
        },
    };
    let mut detail = json!({"type": fault.kind, "message": fault.message});
    if let Some(code) = fault.code {
        detail["details"] = json!({"error_code": code});
    }
    let body = json!({"type": "error", "error": detail, "request_id": request_id});
    let mut reply = Response::new(body);
    *reply.status_mut() = StatusCode::from_u16(fault.status).map_err(|e| e.to_string())?;
    if fault.last {
        // The official clients repeat a 5xx otherwise.
        let never = HeaderValue::from_static("false");
        reply.headers_mut().insert("x-should-retry", never);
    }
    flat(reply)
}

fn serve(
    state: &State,
    host: &dyn Host,
    inference: Option<&Inference>,
    caller: &Caller<'_>,
    request: &Input,
    noted: &mut Noted,
) -> Result<Answer> {
    let call = Call::parse(request, caller.ordinary)?;
    let mut access = Access {
        principal: caller.principal,
        policy: transact(state, |tx| {
            Identities::snapshot_in(tx, caller.principal).map_err(|_| Error::State)
        })?,
        decision: None,
    };
    let answer = if call.organization {
        organization(state, host, &call, request, &mut access).map(Answer::Body)
    } else {
        let workspace = request::workspace_header(request.headers())?;
        noted.workspace = Some(workspace.clone());
        let place = &mut Place {
            region: call.region,
            workspace: &workspace,
            access: &mut access,
        };
        match call.operation {
            Operation::CreateMessage => {
                message(state, host, inference, &call, place, request).map(Answer::Message)
            }
            _ => content(state, host, inference, &call, place, request).map(Answer::Body),
        }
    };
    noted.decision = access.decision;
    answer
}

fn organization(
    state: &State,
    host: &dyn Host,
    call: &Call,
    request: &Input,
    access: &mut Access<'_>,
) -> Result<Vec<u8>> {
    let (region, id) = (call.region, call.object.as_str());
    if !id.is_empty() && !workspaces::valid_id(id) {
        return Err(invalid("The workspace ID in the path is not valid."));
    }
    let workspace = match call.operation {
        Operation::CreateWorkspace => {
            let change = request::change(request, true)?;
            workspaces::create(state, host, region, change, access)?
        }
        Operation::UpdateWorkspace => {
            let change = request::change(request, false)?;
            workspaces::update(state, region, id, change, access)?
        }
        Operation::ArchiveWorkspace => {
            request::no_members(request)?;
            workspaces::archive(state, host, region, id, access)?
        }
        Operation::GetWorkspace => workspaces::get(state, region, id, access)?,
        _ => {
            let query = &call.query;
            let listing = Listing {
                after: query.get("after_id"),
                before: query.get("before_id"),
                limit: query.limit()?,
                ids: query.ids()?,
                archived: query.flag("include_archived")?,
                default: query.flag("include_default")?,
            };
            return encode(&workspaces::list(state, region, &listing, access)?);
        }
    };
    encode(&workspace)
}

/// Checks that the caller may use a workspace before a body is looked at.
fn admit(state: &State, place: &mut Place<'_, '_>, action: &str) -> Result<()> {
    transact(state, |tx| {
        workspaces::admit(tx, place.region, place.workspace, action, place.access)
    })
}

/// An operation on the files or the models of a workspace.
fn content(
    state: &State,
    host: &dyn Host,
    inference: Option<&Inference>,
    call: &Call,
    place: &mut Place<'_, '_>,
    request: &Input,
) -> Result<Vec<u8>> {
    let (query, id) = (&call.query, call.object.as_str());
    match call.operation {
        Operation::CreateFile => {
            // The store checks the permission again together with the change.
            admit(state, place, "CreateFile")?;
            let media = request.headers().get(header::CONTENT_TYPE);
            let media = media.map(HeaderValue::as_bytes).unwrap_or_default();
            let upload = form::upload(media, request.body())?;
            encode(&files::create(state, host, place, upload)?)
        }
        Operation::ListFiles => {
            let mut limit = query.limit()?;
            let ids = query.ids()?;
            if !ids.is_empty() {
                if query.has("limit") || query.has("page") {
                    return Err(invalid("ids[] cannot be used together with page or limit."));
                }
                limit = request::IDS;
            }
            let page = query.get("page");
            encode(&files::list(state, host, place, page, limit, &ids)?)
        }
        Operation::GetFile => encode(&files::get(state, host, place, id)?),
        Operation::GetFileContent => {
            files::content(state, host, place, id)?;
            Err(Error::State)
        }
        Operation::DeleteFile => encode(&files::delete(state, host, place, id)?),
        Operation::GetModel => {
            admit(state, place, "GetModel")?;
            encode(&mapped(inference).get(id)?)
        }
        _ => {
            let limit = query.limit()?;
            models::lifecycle(query)?;
            admit(state, place, "ListModels")?;
            encode(&mapped(inference).list(query, limit)?)
        }
    }
}

/// A local model answers under the requested ID, with the slots and the deadline
/// of Bedrock Runtime. Prompts and answers are neither stored nor logged.
fn message(
    state: &State,
    host: &dyn Host,
    inference: Option<&Inference>,
    call: &Call,
    place: &mut Place<'_, '_>,
    request: &Input,
) -> Result<Response<Value>> {
    let Some(inference) = inference.filter(|i| !i.claude_model_ids().is_empty()) else {
        return Err(Error::Inference(bedrock_runtime::Error::Disabled));
    };
    admit(state, place, "CreateInference")?;
    let body = request::message(request)?;
    let gone = request.extensions().get::<Arc<AtomicBool>>();
    inference
        .answer(
            host,
            Generation::Claude(call.version),
            body,
            gone.map(Arc::as_ref),
        )
        .map_err(Error::Inference)
}
