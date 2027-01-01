//! Amazon Aurora DSQL: cluster records with a lifecycle, peers in other
//! Regions and one resource policy. Every request first applies the steps
//! that are due by its clock, so it sees the state that the clock implies.
mod cluster;
mod lifecycle;
mod policy;
#[cfg(test)]
mod tests;

use rusqlite::{Connection, OptionalExtension as _, Transaction, params};
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, Input, arn, fault, generic, refusal, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{self, Raw},
    references::{Error, Result},
    store::{self, Row, read, write},
    value::Failure,
};

type Call<'a, 'c, 'e, 'p> = Lookup<'a, 'c, 'e, 'p>;
type Answers<'a, 'h> = Projection<'a, 'h>;

/// Each operation is served whole: its declaration does not say that the
/// lifecycle comes first.
pub(crate) const HOOKS: &[Attachment] = &[
    ("dsql.Resources.cluster.gone", Hook::Gone(lifecycle::gone)),
    ("dsql.CreateCluster", Hook::Handle(serve)),
    ("dsql.GetCluster", Hook::Handle(serve)),
    ("dsql.ListClusters", Hook::Handle(serve)),
    ("dsql.UpdateCluster", Hook::Handle(serve)),
    ("dsql.DeleteCluster", Hook::Handle(serve)),
    ("dsql.PutClusterPolicy", Hook::Handle(serve)),
    ("dsql.GetClusterPolicy", Hook::Handle(serve)),
    ("dsql.DeleteClusterPolicy", Hook::Handle(serve)),
    ("dsql.TagResource", Hook::Handle(serve)),
    ("dsql.UntagResource", Hook::Handle(serve)),
    ("dsql.ListTagsForResource", Hook::Handle(serve)),
];

/// How long a client token repeats its result, in seconds.
const TOKEN_LIFETIME: i64 = 24 * 3600;
const TOKENS: i64 = 10_000;

fn serve(
    q: &mut Call<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Answers<'_, '_>,
) -> Result<Fields> {
    lifecycle::settle(q)?;
    let result = match q.call.name {
        "CreateCluster" => cluster::create(q, input, out),
        "UpdateCluster" => cluster::update(q, input, out),
        "DeleteCluster" => cluster::delete(q, input, out),
        "PutClusterPolicy" => policy::put(q, input),
        "GetClusterPolicy" => policy::get(q),
        "DeleteClusterPolicy" => policy::delete(q, input),
        _ => generic(q, input, out),
    };
    result.map_err(|error| {
        let mut failure = refusal(error);
        if failure.fault.kind == "notfound" && failure.fields.is_empty() {
            // The shared reads and tag operations do not name the resource.
            let named = q.call.spec["Lookup"].as_str().unwrap_or_default();
            failure.fields = resource(text(q.input, named), "cluster");
        }
        Error::Modeled(failure)
    })
}

fn resource(id: &str, kind: &str) -> Fields {
    Fields::from([
        ("resourceId".into(), Raw::String(id.into())),
        ("resourceType".into(), Raw::String(kind.into())),
    ])
}

fn refused(reason: &str, message: impl Into<String>) -> Failure {
    let mut failure = fault("validation", "", message);
    failure
        .fields
        .insert("reason".into(), Raw::String(reason.into()));
    failure
}
fn invalid(message: impl Into<String>) -> Failure {
    refused("fieldValidationFailed", message)
}
fn missing(id: &str, kind: &str, message: impl Into<String>) -> Failure {
    let mut failure = fault("notfound", "", message);
    failure.fields = resource(id, kind);
    failure
}
fn conflict(id: &str, message: impl Into<String>) -> Failure {
    let mut failure = fault("conflict", "", message);
    failure.fields = resource(id, "cluster");
    failure
}

/// Ask IAM about one more action on each ARN, before the state that the
/// action is about is read.
fn permit(q: &mut Call<'_, '_, '_, '_>, action: &str, arns: &[&str]) -> Result<()> {
    for arn in arns {
        q.auth.action(&format!("dsql:{action}"), arn)?;
    }
    Ok(())
}

/// Authorize the operation on the cluster that the request names, which says
/// nothing about whether it exists.
fn allowed<'a>(q: &mut Call<'a, '_, '_, '_>) -> Result<&'a str> {
    let id = text(q.input, "identifier");
    let arn = arn(q, "cluster", id)?;
    permit(q, q.call.name, &[&arn])?;
    Ok(id)
}

fn find(db: &Connection, region: &str, id: &str) -> Result<Row> {
    match read::find(db, "dsql", region, "cluster", "", id) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            let message = format!("The cluster {id} does not exist.");
            Err(missing(id, "cluster", message).into())
        }
        found => Ok(found?),
    }
}

/// Run a change in one transaction.
fn change(
    q: &mut Call<'_, '_, '_, '_>,
    run: impl FnOnce(&mut Call<'_, '_, '_, '_>, &Transaction<'_>) -> Result<Fields>,
) -> Result<Fields> {
    let tx = mutation::begin(q.call.request, q.db)?;
    let result = run(q, &tx)?;
    mutation::commit(q.call.request, tx)?;
    Ok(result)
}

/// Run a change once for its client token. The same request again has the
/// stored result, and another request with the token is a conflict.
fn once(
    q: &mut Call<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    input: &Input,
    run: impl FnOnce(&mut Call<'_, '_, '_, '_>) -> Result<Fields>,
) -> Result<Fields> {
    let token = text(q.input, "clientToken");
    if token.is_empty() {
        return run(q);
    }
    let (region, operation) = (&q.call.region, q.call.name);
    let digest = store::fingerprint(input, &["clientToken"]).map_err(store::Error::from)?;
    let now = q.env.now.unix_timestamp();
    let saved = tx
        .query_row(
            "SELECT fingerprint,result FROM aws_dsql_receipts WHERE region=? AND operation=? AND token=? AND created>?",
            params![region, operation, token, now - TOKEN_LIFETIME],
            |row| Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?)),
        )
        .optional()
        .map_err(store::Error::from)?;
    if let Some((saved, result)) = saved {
        if saved != digest {
            return Err(fault(
                "conflict",
                "",
                "The client token was already used with different parameters.",
            )
            .into());
        }
        return raw::json_object(result.as_bytes())
            .map_err(|_| store::Error::Invalid("stored Aurora DSQL result").into());
    }
    let result = run(q)?;
    tx.execute(
        "DELETE FROM aws_dsql_receipts WHERE created<=?",
        [now - TOKEN_LIFETIME],
    )
    .map_err(store::Error::from)?;
    let count = tx
        .query_row("SELECT count(*) FROM aws_dsql_receipts", [], |row| {
            row.get::<_, i64>(0)
        })
        .map_err(store::Error::from)?;
    if count >= TOKENS {
        return Err(fault(
            "limit",
            "",
            "The simulator client-token budget is exhausted.",
        )
        .into());
    }
    let stored = raw::encode(&Raw::Object(result.clone())).map_err(store::Error::from)?;
    let stored =
        String::from_utf8(stored).map_err(|_| store::Error::Invalid("Aurora DSQL result"))?;
    write::exactly_one(tx.execute(
        "INSERT OR REPLACE INTO aws_dsql_receipts VALUES(?,?,?,?,?,?)",
        params![region, operation, token, digest, stored, now],
    ))?;
    Ok(result)
}
