//! InvokeAgentRuntime runs the code of a version for one request, and
//! StopRuntimeSession ends a session and what runs in it. Neither the payload
//! nor the answer is stored or logged.
use super::{
    DEFAULT,
    code::{self, Code, HANDLER},
    config, endpoint_arn, invalid, not_found, runtime_arn,
    sessions::{self, Place},
    state::{self, millis, settled},
    string, tokens,
};
use std::{collections::BTreeMap, time::Duration};
use tenka_sim_aws_catalog::{
    attach::{self, Input, internal, text},
    dispatch::Fields,
    guest::{self, End, Run, Turn},
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{self, Raw},
    references::Result,
    value::{Canonical, Failure},
    wire::is_media,
};

/// The time of one request, with the start of its interpreter.
const RUN_MS: i64 = 30_000;
/// The bytes of an agent's own text in an error.
const DETAIL: usize = 4096;

const UNSUPPORTED: [&str; 7] = [
    "runtimeUserId",
    "mcpSessionId",
    "mcpProtocolVersion",
    "traceId",
    "traceParent",
    "traceState",
    "baggage",
];

fn client_error(message: impl Into<String>) -> Failure {
    attach::fault("unsupported", "RuntimeClientError", message)
}

/// The same with text of the agent, which only the caller gets to see. The
/// event history has the message alone.
fn reported(message: &str, detail: &str) -> Failure {
    let mut failure = client_error(message);
    if !detail.is_empty() {
        let text = format!("{message} {detail}");
        failure.fields.insert("message".into(), string(text));
    }
    failure
}

fn clip(text: &str) -> &str {
    &text[..text.floor_char_boundary(DETAIL)]
}

/// Whether a text is one letter and up to `more` letters, digits or `_`.
fn named(text: &str, more: usize) -> bool {
    text.len() <= more + 1
        && text.starts_with(|c: char| c.is_ascii_alphabetic())
        && text.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
}

fn is_runtime(id: &str) -> bool {
    id.rsplit_once('-').is_some_and(|(name, suffix)| {
        named(name, 99) && suffix.len() == 10 && suffix.bytes().all(|b| b.is_ascii_alphanumeric())
    })
}

/// The runtime and the endpoint of the request. The caller needs permission
/// for both.
fn target<'a>(q: &mut Lookup<'a, '_, '_, '_>) -> Result<(&'a str, &'a str)> {
    let arn = text(q.input, "agentRuntimeArn");
    let local = arn.strip_prefix(&runtime_arn(q, ""));
    let runtime = local.unwrap_or(arn);
    if !is_runtime(runtime) || local.is_none() && !q.input.contains_key("accountId") {
        return Err(invalid("agentRuntimeArn must be the ARN of an agent runtime of this account and Region, or its ID together with accountId.").into());
    }
    let endpoint = match q.input.get("qualifier") {
        Some(Raw::String(given)) => given,
        _ => DEFAULT,
    };
    if !named(endpoint, 47) {
        return Err(
            invalid("qualifier must be the name of an endpoint of the agent runtime.").into(),
        );
    }
    let action = format!("bedrock-agentcore:{}", q.call.name);
    for arn in [runtime_arn(q, runtime), endpoint_arn(q, runtime, endpoint)] {
        q.auth.action(&action, &arn)?;
    }
    Ok((runtime, endpoint))
}

/// The JSON payload of an invocation that the simulator can pass on.
fn payload(request: &Fields, input: &Input) -> std::result::Result<Vec<u8>, Failure> {
    if let Some(member) = UNSUPPORTED
        .into_iter()
        .find(|member| request.contains_key(*member))
    {
        return Err(invalid(format!(
            "The simulator does not support {member}: it has no workload access tokens, no MCP and no tracing."
        )));
    }
    let given = |member: &str| match request.get(member) {
        Some(Raw::String(value)) => Some(value),
        _ => None,
    };
    if given("contentType").is_some_and(|kind| {
        !is_media(kind, "application/json") && !is_media(kind, "application/octet-stream")
    }) {
        return Err(invalid(
            "The simulator passes only a JSON payload to an agent; use the content type application/json.",
        ));
    }
    if given("accept").is_some_and(|accept| {
        !["application/json", "application/*", "*/*"]
            .iter()
            .any(|kind| accept.contains(kind))
    }) {
        return Err(invalid(
            "The simulator answers only with application/json; it serves no event stream.",
        ));
    }
    let payload = match input.get("payload") {
        Some(Canonical::Blob(payload)) => payload.as_slice(),
        _ => &[],
    };
    if !is_json(payload) {
        return Err(client_error(
            "Received error (400) from runtime. The payload is not JSON.",
        ));
    }
    Ok(payload.to_vec())
}

fn is_json(data: &[u8]) -> bool {
    std::str::from_utf8(data)
        .is_ok_and(|text| serde_json::from_str::<serde::de::IgnoredAny>(text).is_ok())
}

/// The version that serves a session: the one that it started with, or the
/// live version of the endpoint for a new one.
fn serving(q: &Lookup<'_, '_, '_, '_>, place: &Place<'_>, now: i64) -> Result<i64> {
    state::runtime(q.db, place.region, place.runtime)?;
    let endpoint = state::endpoint(q.db, place.region, place.runtime, place.endpoint)?;
    if let Some(session) = sessions::find(q.db, place, now)? {
        return Ok(session.version);
    }
    endpoint.live(now).ok_or_else(|| {
        let status = endpoint.change.status(now);
        let mut message = format!(
            "The endpoint {} is {status}; it can be invoked once it is READY.",
            place.endpoint
        );
        if settled(status) {
            message = format!("{message} {}", endpoint.change.problem);
        }
        client_error(message).into()
    })
}

pub fn invoke(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    if let Some((end, kept)) = guest::turn(q).and_then(Turn::end) {
        return complete(q, end, &kept);
    }
    let (runtime, endpoint) = target(q)?;
    let payload = payload(q.input, input)?;
    let session = match q.input.get("runtimeSessionId") {
        Some(Raw::String(session)) => session.clone(),
        _ => attach::issue(q, "uuid")?,
    };
    let (request, generation) = (attach::issue(q, "uuid")?, attach::issue(q, "uuid")?);
    let (region, now) = (q.call.region.as_str(), millis(q.env.now));
    let place = Place {
        region,
        runtime,
        endpoint,
        id: &session,
    };
    let number = serving(q, &place, now)?;
    let version = state::version(q.db, region, runtime, number)?;
    if let Some(reason) = config::unrunnable(&version.config) {
        return Err(client_error(reason).into());
    }
    let package = config::package(&version.config).ok_or_else(internal)?;
    let interpreter = attach::platform(q).interpreter();
    let (Some(turn), Some(interpreter)) = (guest::turn(q), interpreter) else {
        return Err(
            client_error("This simulator is composed without an interpreter for agents.").into(),
        );
    };
    // A version from before agents ran reads its package now.
    let fetched = match code::load(q.db, region, runtime, number)? {
        Some(_) => None,
        None => match code::fetch(q, interpreter, &package)? {
            Code::Problem(problem) => return Err(client_error(problem).into()),
            bundle => Some(bundle),
        },
    };
    if turn.started() != Some(true) {
        return Err(internal().into());
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    state::endpoint(&tx, region, runtime, endpoint)?;
    if let Err(problem) = code::role(q, &tx, package.role)? {
        return Err(client_error(problem).into());
    }
    code::store(q, &tx, (runtime, number), fetched.as_ref())?;
    let bundle = match code::load(&tx, region, runtime, number)? {
        Some(Code::Bundle(bundle)) => bundle,
        Some(Code::Problem(problem)) => return Err(client_error(problem).into()),
        None => return Err(internal().into()),
    };
    let opened = sessions::open(&tx, &place, &version, generation, now)?;
    let limit = u64::try_from(RUN_MS.min(opened.ends - now)).map_err(|_| internal())?;
    // The run is known before the commit, so whoever finds the session can
    // stop what runs in it.
    let ticket = turn.running.enter(&opened.generation);
    mutation::commit(q.call.request, tx)?;
    let run = Run {
        region: region.into(),
        role: package.role.into(),
        code: bundle,
        handler: HANDLER,
        event: payload,
        context: BTreeMap::from([
            ("entry_point".into(), package.entry.into()),
            ("session_id".into(), session.clone()),
            ("request_id".into(), request),
        ]),
        environment: config::environment(&version.config),
        limit: Duration::from_millis(limit),
        ticket,
    };
    let kept = Fields::from([
        ("session".into(), string(session)),
        ("generation".into(), string(opened.generation)),
    ]);
    turn.ask(run, kept);
    Err(internal().into())
}

/// What the adapter reports: the JSON of the answer, the error that the agent
/// raised, or why its program ended without an answer; and the ping status.
#[derive(Debug, Default, PartialEq)]
pub struct Answer {
    body: Option<String>,
    raised: String,
    ended: String,
    ping: String,
}

/// Read a report. Nothing when the agent changed the adapter that makes it.
pub fn report(data: &[u8]) -> Option<Answer> {
    match data.trim_ascii() {
        b"" => return None,
        b"null" => return Some(Answer::default()),
        _ => {}
    }
    let mut report = raw::json_object(data).ok()?;
    let mut member = |name: &str| match report.remove(name) {
        None | Some(Raw::Null) => Some(None),
        Some(Raw::String(text)) => Some(Some(text)),
        Some(_) => None,
    };
    Some(Answer {
        body: member("body")?,
        raised: member("raised")?.unwrap_or_default(),
        ended: member("ended")?.unwrap_or_default(),
        ping: member("ping")?.unwrap_or_default(),
    })
}

/// Answer the request with what its run gave. The caller was authorized when
/// the run began.
fn complete(q: &mut Lookup<'_, '_, '_, '_>, end: End, kept: &Fields) -> Result<Fields> {
    q.auth.decision = Some("allowed".into());
    let answer = match end {
        End::Returned(data) => {
            report(&data).ok_or("The agent damaged the interpreter that ran it.")
        }
        End::Raised => Err("The agent damaged the interpreter that ran it."),
        End::Late => Err(
            "The agent did not answer within the simulator's 30 seconds, the wait for a sandbox included, or before the session reached its maximum lifetime.",
        ),
        End::Stopped => Err(
            "The sandbox stopped the agent: it ended the interpreter, ran out of its 128 MiB of memory or wrote more than 256 KiB.",
        ),
    };
    let busy = answer.as_ref().is_ok_and(|a| a.ping == "HealthyBusy");
    let tx = mutation::begin(q.call.request, q.db)?;
    if !sessions::used(&tx, text(kept, "generation"), busy, millis(q.env.now))? {
        return Err(client_error(
            "The session was stopped, expired or deleted before the agent answered.",
        )
        .into());
    }
    mutation::commit(q.call.request, tx)?;
    let body = answered(answer.map_err(client_error)?)?;
    let body = Canonical::Blob(body.into_bytes()).stored();
    Ok(Fields::from([
        ("runtimeSessionId".into(), string(text(kept, "session"))),
        ("contentType".into(), string("application/json")),
        ("response".into(), body.map_err(Failure::from)?),
        ("statusCode".into(), Raw::Number("200".into())),
    ]))
}

fn answered(answer: Answer) -> std::result::Result<String, Failure> {
    if !answer.raised.is_empty() {
        return Err(reported(
            "Received error (500) from runtime. The simulator writes no agent logs.",
            &format!("The agent reported: {}", clip(&answer.raised)),
        ));
    }
    let Some(body) = answer.body else {
        return Err(reported(
            "The agent's program ended before it answered. The simulator writes no agent logs.",
            clip(&answer.ended),
        ));
    };
    if !is_json(body.as_bytes()) {
        return Err(client_error("The agent's answer is not JSON."));
    }
    Ok(body)
}

pub fn stop(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (runtime, endpoint) = target(q)?;
    let id = text(q.input, "runtimeSessionId");
    let answer = Fields::from([
        ("runtimeSessionId".into(), string(id)),
        ("statusCode".into(), Raw::Number("200".into())),
    ]);
    let region = q.call.region.as_str();
    let tx = mutation::begin(q.call.request, q.db)?;
    // A repeated request stopped its session before.
    let ended = match tokens::replay(q, &tx)? {
        Some(_) => None,
        None => {
            state::endpoint(&tx, region, runtime, endpoint)?;
            let place = Place {
                region,
                runtime,
                endpoint,
                id,
            };
            let session = sessions::find(&tx, &place, millis(q.env.now))?
                .ok_or_else(|| not_found("The session was not found or has already ended."))?;
            sessions::end(&tx, &session.generation)?;
            tokens::remember(q, &tx, &answer)?;
            Some(session.generation)
        }
    };
    mutation::commit(q.call.request, tx)?;
    if let (Some(generation), Some(turn)) = (ended, guest::turn(q)) {
        turn.running.stop(&generation);
    }
    Ok(answer)
}
