//! Agent runtimes and their versions. Every update makes a new version, and
//! the DEFAULT endpoint follows it.
use super::{
    DEFAULT, RUNTIMES, VERSIONS, code, config, conflict, endpoint_arn, endpoints, invalid, quota,
    runtime_arn,
    state::{self, Runtime, Version, millis, settled, time},
    string, tokens,
};
use rusqlite::{Transaction, params};
use tenka_sim_aws_catalog::{
    attach::{self, Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{self, Raw},
    references::Result,
    store::{self, Row, read, write},
};

/// The simulator's page without maxResults.
const PAGE: usize = 10;

pub fn encoded(fields: &Fields) -> Result<String> {
    let data = raw::encode(&Raw::Object(fields.clone())).map_err(|_| internal())?;
    Ok(String::from_utf8(data).map_err(|_| internal())?)
}

/// The tags of the request. The official model checked them.
pub fn tags(input: &Fields) -> Fields {
    match input.get("tags") {
        Some(Raw::Object(tags)) => tags.clone(),
        _ => Fields::new(),
    }
}

pub fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let name = text(q.input, "agentRuntimeName");
    let config = config::requested(q.input)?;
    let tags = tags(q.input);
    let id = format!("{name}-{}", attach::issue(q, "alnum:10")?);
    let arn = runtime_arn(q, &id);
    let default = endpoint_arn(q, &id, DEFAULT);
    q.auth
        .action("bedrock-agentcore:CreateAgentRuntime", &arn)?;
    q.auth
        .action("bedrock-agentcore:CreateAgentRuntimeEndpoint", &default)?;
    q.auth.action("iam:PassRole", text(q.input, "roleArn"))?;
    if !tags.is_empty() {
        q.auth.action("bedrock-agentcore:TagResource", &arn)?;
    }
    let code = code::deploy(q, &config)?;
    let endpoint = format!("{DEFAULT}-{}", attach::issue(q, "alnum:10")?);
    let identity = format!(
        "arn:aws:bedrock-agentcore:{}:{}:workload-identity-directory/default/workload-identity/{id}",
        q.call.region, q.env.account
    );
    let (region, now) = (&q.call.region, millis(q.env.now));
    let tx = mutation::begin(q.call.request, q.db)?;
    if let Some(answer) = tokens::replay(q, &tx)? {
        mutation::commit(q.call.request, tx)?;
        return attach::output(q, answer);
    }
    admit(&tx, region, name)?;
    let seq = write::next_seq(&tx)?;
    tx.execute(
        "INSERT INTO aws_agentcore_runtimes(region, id, name, seq, latest, created_ms, identity_arn, tags) VALUES(?,?,?,?,1,?,?,?)",
        params![region, id, name, seq, now, identity, encoded(&tags)?],
    )?;
    tx.execute(
        "INSERT INTO aws_agentcore_versions(region, runtime, version, config, pending, changed_ms) VALUES(?,?,1,?,'CREATING',?)",
        params![region, id, encoded(&config)?, now],
    )?;
    code::store(q, &tx, (&id, 1), code.as_ref())?;
    tx.execute(
        "INSERT INTO aws_agentcore_endpoints(region, runtime, name, id, seq, target, pending, changed_ms, created_ms, tags) VALUES(?,?,?,?,?,1,'CREATING',?,?,'{}')",
        params![region, id, DEFAULT, endpoint, seq, now, now],
    )?;
    // An ordinary workload identity, so that its own operations show it.
    let stamp = time(now);
    write::insert_row(
        &tx,
        &Row {
            service: q.call.service.definition().model.clone(),
            region: region.clone(),
            kind: "workloadIdentity".into(),
            id: id.clone(),
            name: id.clone(),
            arn: identity.clone(),
            document: Fields::from([
                ("name".into(), string(&id)),
                ("workloadIdentityArn".into(), string(&identity)),
                ("createdTime".into(), stamp.clone()),
                ("lastUpdatedTime".into(), stamp.clone()),
            ]),
            seq: write::next_seq(&tx)?,
            ..Row::default()
        },
    )?;
    let answer = Fields::from([
        ("agentRuntimeArn".into(), string(arn)),
        ("agentRuntimeId".into(), string(id)),
        ("agentRuntimeVersion".into(), string("1")),
        ("workloadIdentityDetails".into(), details(&identity)),
        ("createdAt".into(), stamp),
        ("status".into(), string("CREATING")),
    ]);
    tokens::remember(q, &tx, &answer)?;
    mutation::commit(q.call.request, tx)?;
    attach::output(q, answer)
}

/// Whether the account takes a runtime of this name.
fn admit(tx: &Transaction<'_>, region: &str, name: &str) -> Result<()> {
    let (all, taken): (i64, i64) = tx.query_row(
        "SELECT count(*), count(*) FILTER (WHERE region=? AND name=?) FROM aws_agentcore_runtimes",
        [region, name],
        |row| Ok((row.get(0)?, row.get(1)?)),
    )?;
    if all >= RUNTIMES {
        return Err(quota(format!(
            "An account holds at most {RUNTIMES} agent runtimes (the default AgentCore quota)."
        ))
        .into());
    }
    if taken > 0 {
        return Err(conflict(format!(
            "An agent runtime named {name} already exists in this Region."
        ))
        .into());
    }
    Ok(())
}

fn details(identity: &str) -> Raw {
    Raw::Object(Fields::from([(
        "workloadIdentityArn".into(),
        string(identity),
    )]))
}

/// The number of the version that the request names.
pub fn requested_version(input: &Fields) -> Option<i64> {
    text(input, "agentRuntimeVersion").parse().ok()
}

/// A version of a runtime as lists show it.
fn summary(q: &Lookup<'_, '_, '_, '_>, runtime: &Runtime, version: &Version) -> Fields {
    let status = version.change.status(millis(q.env.now));
    let mut out = Fields::from([
        (
            "agentRuntimeArn".into(),
            string(runtime_arn(q, &runtime.id)),
        ),
        ("agentRuntimeId".into(), string(&runtime.id)),
        ("agentRuntimeName".into(), string(&runtime.name)),
        (
            "agentRuntimeVersion".into(),
            string(version.number.to_string()),
        ),
        ("lastUpdatedAt".into(), time(version.change.at)),
        ("status".into(), string(status)),
    ]);
    if let Some(description) = version.config.get("description") {
        out.insert("description".into(), description.clone());
    }
    out
}

pub fn get(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = text(q.input, "agentRuntimeId");
    let arn = runtime_arn(q, id);
    q.auth.action("bedrock-agentcore:GetAgentRuntime", &arn)?;
    let runtime = state::runtime(q.db, &q.call.region, id)?;
    let number = requested_version(q.input).unwrap_or(runtime.latest);
    let version = state::version(q.db, &q.call.region, id, number)?;
    let mut out = summary(q, &runtime, &version);
    out.extend(version.config);
    out.insert("createdAt".into(), time(runtime.created));
    out.insert("workloadIdentityDetails".into(), details(&runtime.identity));
    attach::output(q, out)
}

pub fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = text(q.input, "agentRuntimeId");
    let config = config::requested(q.input)?;
    let arn = runtime_arn(q, id);
    q.auth.action("iam:PassRole", text(q.input, "roleArn"))?;
    q.auth
        .action("bedrock-agentcore:UpdateAgentRuntime", &arn)?;
    let code = code::deploy(q, &config)?;
    let (region, now) = (&q.call.region, millis(q.env.now));
    let tx = mutation::begin(q.call.request, q.db)?;
    if let Some(answer) = tokens::replay(q, &tx)? {
        mutation::commit(q.call.request, tx)?;
        return attach::output(q, answer);
    }
    let runtime = state::runtime(&tx, region, id)?;
    let latest = state::version(&tx, region, id, runtime.latest)?;
    let status = latest.change.status(now);
    if !settled(status) {
        return Err(conflict(format!(
            "The agent runtime {id} is {status}; it can be updated once that has ended."
        ))
        .into());
    }
    if runtime.latest >= VERSIONS {
        return Err(quota(format!(
            "An agent runtime holds at most {VERSIONS} versions (the default AgentCore quota)."
        ))
        .into());
    }
    let next = runtime.latest + 1;
    tx.execute(
        "INSERT INTO aws_agentcore_versions(region, runtime, version, config, pending, changed_ms) VALUES(?,?,?,?,'UPDATING',?)",
        params![region, id, next, encoded(&config)?, now],
    )?;
    code::store(q, &tx, (id, next), code.as_ref())?;
    write::exactly_one(tx.execute(
        "UPDATE aws_agentcore_runtimes SET latest=? WHERE region=? AND id=? AND latest=?",
        params![next, region, id, runtime.latest],
    ))?;
    endpoints::retarget(&tx, (region, id, DEFAULT), next, now)?;
    let answer = Fields::from([
        ("agentRuntimeArn".into(), string(arn)),
        ("agentRuntimeId".into(), string(id)),
        ("agentRuntimeVersion".into(), string(next.to_string())),
        ("workloadIdentityDetails".into(), details(&runtime.identity)),
        ("createdAt".into(), time(runtime.created)),
        ("lastUpdatedAt".into(), time(now)),
        ("status".into(), string("UPDATING")),
    ]);
    tokens::remember(q, &tx, &answer)?;
    mutation::commit(q.call.request, tx)?;
    attach::output(q, answer)
}

pub fn delete(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let id = text(q.input, "agentRuntimeId");
    let arn = runtime_arn(q, id);
    let (region, now) = (&q.call.region, millis(q.env.now));
    q.auth
        .action("bedrock-agentcore:DeleteAgentRuntime", &arn)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    // The endpoints and the identity go with the runtime, and the caller must
    // be allowed to delete each of them.
    let found = state::runtime(&tx, region, id);
    if let Ok(runtime) = &found {
        for name in state::endpoint_names(&tx, region, id)? {
            let arn = endpoint_arn(q, id, &name);
            q.auth
                .action("bedrock-agentcore:DeleteAgentRuntimeEndpoint", &arn)?;
        }
        q.auth.action(
            "bedrock-agentcore:DeleteWorkloadIdentity",
            &runtime.identity,
        )?;
    }
    if let Some(answer) = tokens::replay(q, &tx)? {
        mutation::commit(q.call.request, tx)?;
        return attach::output(q, answer);
    }
    let runtime = found?;
    let latest = state::version(&tx, region, id, runtime.latest)?;
    let status = latest.change.status(now);
    if !settled(status) {
        return Err(conflict(format!(
            "The agent runtime {id} is {status}; it can be deleted once that has ended."
        ))
        .into());
    }
    write::exactly_one(tx.execute(
        "DELETE FROM aws_agentcore_runtimes WHERE region=? AND id=? AND seq=?",
        params![region, id, runtime.seq],
    ))?;
    match read::find_arn(&tx, &q.call.service.definition().model, &runtime.identity) {
        Ok(identity) => write::delete_row(&tx, &identity)?,
        // The identity has operations of its own, and one of them deletes it.
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {}
        Err(error) => return Err(error.into()),
    }
    let answer = Fields::from([
        ("agentRuntimeId".into(), string(id)),
        ("status".into(), string("DELETING")),
    ]);
    tokens::remember(q, &tx, &answer)?;
    mutation::commit(q.call.request, tx)?;
    attach::output(q, answer)
}

/// The place after which a list goes on, and the size of its page.
pub fn page(q: &Lookup<'_, '_, '_, '_>) -> Result<(i64, usize)> {
    let size = match q.input.get("maxResults") {
        Some(Raw::Number(size)) => size.parse().map_err(|_| internal())?,
        _ => PAGE,
    };
    let after = match q.input.get("nextToken") {
        Some(Raw::String(token)) => token
            .parse()
            .ok()
            .filter(|after| *after >= 0)
            .ok_or_else(|| invalid("The nextToken is not one this list returned."))?,
        _ => 0,
    };
    Ok((after, size))
}

/// A page of a list, made from one row more than the page holds.
pub fn paged<T>(
    member: &str,
    size: usize,
    rows: &[T],
    item: impl Fn(&T) -> Fields,
    place: impl Fn(&T) -> i64,
) -> Fields {
    let shown = &rows[..rows.len().min(size)];
    let items = shown.iter().map(|row| Raw::Object(item(row))).collect();
    let mut out = Fields::from([(member.into(), Raw::Array(items))]);
    if rows.len() > size {
        let last = shown.last().map_or(0, place);
        out.insert("nextToken".into(), string(last.to_string()));
    }
    out
}

/// The latest version of every runtime, or every version of one runtime with
/// the newest first.
pub fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let action = format!("bedrock-agentcore:{}", q.call.name);
    q.auth.action(&action, "*")?;
    let (after, size) = page(q)?;
    let (region, rows) = (&q.call.region, size as i64 + 1);
    let versions = q.call.name == "ListAgentRuntimeVersions";
    let found = if versions {
        let id = text(q.input, "agentRuntimeId");
        state::runtime(q.db, region, id)?;
        let before = if after == 0 { i64::MAX } else { after };
        state::versions(q.db, (region, id), before, rows)?
    } else {
        state::runtimes(q.db, region, after, rows)?
    };
    let out = paged(
        "agentRuntimes",
        size,
        &found,
        |(runtime, version)| summary(q, runtime, version),
        |(runtime, version)| {
            if versions {
                version.number
            } else {
                runtime.seq
            }
        },
    );
    attach::output(q, out)
}
