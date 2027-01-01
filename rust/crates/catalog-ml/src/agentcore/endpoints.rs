//! Endpoints of an agent runtime. An endpoint moves to a version, and the one
//! that it served before stays live until the move has ended well.
use super::{
    DEFAULT, ENDPOINTS, code,
    config::{holds_nul, nul},
    conflict, endpoint_arn, invalid, quota, runtime_arn,
    runtimes::{encoded, page, paged, requested_version, tags},
    state::{self, Endpoint, Runtime, millis, settled, time},
    string, tokens,
};
use rusqlite::{Transaction, params};
use tenka_sim_aws_catalog::{
    attach::{self, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::write,
};

/// Point an endpoint at a version, unless it is already on the way to one.
pub fn retarget(
    tx: &Transaction<'_>,
    (region, runtime, name): (&str, &str, &str),
    version: i64,
    now: i64,
) -> Result<()> {
    let endpoint = state::endpoint(tx, region, runtime, name)?;
    let status = endpoint.change.status(now);
    if !settled(status) {
        return Err(conflict(format!(
            "The endpoint {name} is {status}; it can be updated once that has ended."
        ))
        .into());
    }
    write::exactly_one(tx.execute(
        "UPDATE aws_agentcore_endpoints SET target=?, live=?, pending='UPDATING', changed_ms=? WHERE region=? AND runtime=? AND name=? AND changed_ms=?",
        params![version, endpoint.live(now), now, region, runtime, name, endpoint.change.at],
    ))?;
    Ok(())
}

fn document(q: &Lookup<'_, '_, '_, '_>, runtime: &str, endpoint: &Endpoint) -> Fields {
    let now = millis(q.env.now);
    let mut out = Fields::from([
        ("name".into(), string(&endpoint.name)),
        ("id".into(), string(&endpoint.id)),
        (
            "agentRuntimeEndpointArn".into(),
            string(endpoint_arn(q, runtime, &endpoint.name)),
        ),
        ("agentRuntimeArn".into(), string(runtime_arn(q, runtime))),
        ("status".into(), string(endpoint.change.status(now))),
        ("targetVersion".into(), string(endpoint.target.to_string())),
        ("createdAt".into(), time(endpoint.created)),
        ("lastUpdatedAt".into(), time(endpoint.change.at)),
    ]);
    if let Some(live) = endpoint.live(now) {
        out.insert("liveVersion".into(), string(live.to_string()));
    }
    if let Some(description) = &endpoint.description {
        out.insert("description".into(), string(description));
    }
    out
}

pub fn get(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (runtime, name) = (
        text(q.input, "agentRuntimeId"),
        text(q.input, "endpointName"),
    );
    for arn in [runtime_arn(q, runtime), endpoint_arn(q, runtime, name)] {
        q.auth
            .action("bedrock-agentcore:GetAgentRuntimeEndpoint", &arn)?;
    }
    state::runtime(q.db, &q.call.region, runtime)?;
    let endpoint = state::endpoint(q.db, &q.call.region, runtime, name)?;
    let mut out = document(q, runtime, &endpoint);
    if let Some(reason) = code::failure(q, runtime, &endpoint)? {
        out.insert("failureReason".into(), string(reason));
    }
    attach::output(q, out)
}

pub fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let runtime = text(q.input, "agentRuntimeId");
    q.auth
        .action("bedrock-agentcore:ListAgentRuntimeEndpoints", "*")?;
    let (after, size) = page(q)?;
    let region = &q.call.region;
    state::runtime(q.db, region, runtime)?;
    let found = state::endpoints(q.db, (region, runtime), after, size as i64 + 1)?;
    let out = paged(
        "runtimeEndpoints",
        size,
        &found,
        |endpoint| document(q, runtime, endpoint),
        |endpoint| endpoint.seq,
    );
    attach::output(q, out)
}

/// What every change of an endpoint checks before it reads anything.
fn admit(q: &mut Lookup<'_, '_, '_, '_>, runtime: &str, name: &str, tagged: bool) -> Result<()> {
    let creates = q.call.name == "CreateAgentRuntimeEndpoint";
    if q.input.get("description").is_some_and(holds_nul) {
        return Err(nul().into());
    }
    if name == DEFAULT && q.call.name != "UpdateAgentRuntimeEndpoint" {
        return Err(invalid("The DEFAULT endpoint is created with the agent runtime, follows its latest version and is deleted with it.").into());
    }
    let action = format!("bedrock-agentcore:{}", q.call.name);
    let arn = endpoint_arn(q, runtime, name);
    q.auth.action(&action, &runtime_arn(q, runtime))?;
    if !creates {
        q.auth.action(&action, &arn)?;
    } else if tagged {
        q.auth.action("bedrock-agentcore:TagResource", &arn)?;
    }
    Ok(())
}

/// The version that a changed endpoint points at, which must be ready.
fn target(q: &Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, runtime: &Runtime) -> Result<i64> {
    let number = requested_version(q.input).unwrap_or(runtime.latest);
    let id = &runtime.id;
    let version = state::version(tx, &q.call.region, id, number)?;
    let status = version.change.status(millis(q.env.now));
    if status != "READY" {
        return Err(conflict(format!(
            "Version {number} of the agent runtime {id} is {status}; an endpoint can point only at a READY version."
        ))
        .into());
    }
    Ok(number)
}

/// Make a change once for each client token.
fn change(
    q: &mut Lookup<'_, '_, '_, '_>,
    runtime: &str,
    apply: impl FnOnce(&mut Lookup<'_, '_, '_, '_>, &Transaction<'_>, &Runtime) -> Result<Fields>,
) -> Result<Fields> {
    let tx = mutation::begin(q.call.request, q.db)?;
    let answer = match tokens::replay(q, &tx)? {
        Some(answer) => answer,
        None => {
            let runtime = state::runtime(&tx, &q.call.region, runtime)?;
            let answer = apply(q, &tx, &runtime)?;
            tokens::remember(q, &tx, &answer)?;
            answer
        }
    };
    mutation::commit(q.call.request, tx)?;
    attach::output(q, answer)
}

pub fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (runtime, name) = (text(q.input, "agentRuntimeId"), text(q.input, "name"));
    let tags = tags(q.input);
    admit(q, runtime, name, !tags.is_empty())?;
    change(q, runtime, |q, tx, found| {
        let version = target(q, tx, found)?;
        let (region, now) = (q.call.region.clone(), millis(q.env.now));
        let (all, taken): (i64, i64) = tx.query_row(
            "SELECT count(*), count(*) FILTER (WHERE name=?) FROM aws_agentcore_endpoints WHERE region=? AND runtime=?",
            [name, &region, runtime],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )?;
        if all >= ENDPOINTS {
            return Err(quota(format!("An agent runtime holds at most {ENDPOINTS} endpoints, DEFAULT included (the default AgentCore quota).")).into());
        }
        if taken > 0 {
            return Err(conflict(format!(
                "The agent runtime {runtime} already has an endpoint named {name}."
            ))
            .into());
        }
        let id = format!("{name}-{}", attach::issue(q, "alnum:10")?);
        let description = match q.input.get("description") {
            Some(Raw::String(description)) => Some(description),
            _ => None,
        };
        tx.execute(
            "INSERT INTO aws_agentcore_endpoints(region, runtime, name, id, seq, description, target, pending, changed_ms, created_ms, tags) VALUES(?,?,?,?,?,?,?,'CREATING',?,?,?)",
            params![region, runtime, name, id, write::next_seq(tx)?, description, version, now, now, encoded(&tags)?],
        )?;
        Ok(Fields::from([
            ("targetVersion".into(), string(version.to_string())),
            (
                "agentRuntimeEndpointArn".into(),
                string(endpoint_arn(q, runtime, name)),
            ),
            ("agentRuntimeArn".into(), string(runtime_arn(q, runtime))),
            ("agentRuntimeId".into(), string(runtime)),
            ("endpointName".into(), string(name)),
            ("status".into(), string("CREATING")),
            ("createdAt".into(), time(now)),
        ]))
    })
}

pub fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (runtime, name) = (
        text(q.input, "agentRuntimeId"),
        text(q.input, "endpointName"),
    );
    admit(q, runtime, name, false)?;
    change(q, runtime, |q, tx, found| {
        let version = target(q, tx, found)?;
        if name == DEFAULT && version != found.latest {
            return Err(invalid(
                "The DEFAULT endpoint follows the latest version of the agent runtime.",
            )
            .into());
        }
        let (region, now) = (q.call.region.as_str(), millis(q.env.now));
        retarget(tx, (region, runtime, name), version, now)?;
        if let Some(Raw::String(description)) = q.input.get("description") {
            tx.execute(
                "UPDATE aws_agentcore_endpoints SET description=? WHERE region=? AND runtime=? AND name=?",
                [description, region, runtime, name],
            )?;
        }
        let endpoint = state::endpoint(tx, region, runtime, name)?;
        Ok(document(q, runtime, &endpoint))
    })
}

pub fn delete(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (runtime, name) = (
        text(q.input, "agentRuntimeId"),
        text(q.input, "endpointName"),
    );
    admit(q, runtime, name, false)?;
    change(q, runtime, |q, tx, _| {
        let region = q.call.region.as_str();
        let endpoint = state::endpoint(tx, region, runtime, name)?;
        let status = endpoint.change.status(millis(q.env.now));
        if !settled(status) {
            return Err(conflict(format!(
                "The endpoint {name} is {status}; it can be deleted once that has ended."
            ))
            .into());
        }
        write::exactly_one(tx.execute(
            "DELETE FROM aws_agentcore_endpoints WHERE region=? AND runtime=? AND name=? AND seq=?",
            params![region, runtime, name, endpoint.seq],
        ))?;
        Ok(Fields::from([
            ("status".into(), string("DELETING")),
            ("agentRuntimeId".into(), string(runtime)),
            ("endpointName".into(), string(name)),
        ]))
    })
}
