use super::*;
use rusqlite::Connection;
use tenka_sim_aws_catalog::{
    generate::Generator,
    mutation,
    store::{
        Row,
        read::{find_arn, find_by},
    },
};

use rules::LIMIT;
const SERVERLESS: &str = "redshift-serverless";

#[derive(Default)]
struct Target {
    cluster: String,
    user: String,
    workgroup: String,
    arn: String,
}
fn optional(row: store::Result<Row>) -> Result<Option<Row>> {
    match row {
        Ok(row) => Ok(Some(row)),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        Err(e) => Err(e.into()),
    }
}
fn workgroup(db: &Connection, region: &str, id: &str) -> Result<Option<Row>> {
    if id.starts_with("arn:") {
        Ok(optional(find_arn(db, SERVERLESS, id))?
            .filter(|r| r.region == region && r.kind == "workgroup"))
    } else {
        optional(find_by(db, SERVERLESS, region, "workgroup", "", id, "name"))
    }
}

impl Target {
    fn authorize(q: &mut Lookup) -> Result<Self> {
        let region = &q.call.region;
        let account = q.env.account;
        if let Some(name) = get(q.input, "WorkgroupName") {
            let (workgroup, arn) = match workgroup(q.db, region, name)? {
                Some(row) => (row.name, row.arn),
                None if name.starts_with("arn:") => (name.into(), name.into()),
                None => (
                    name.into(),
                    format!("arn:aws:redshift-serverless:{region}:{account}:workgroup/{name}"),
                ),
            };
            q.auth.authorize(&arn)?;
            q.auth.action("redshift-serverless:GetCredentials", &arn)?;
            Ok(Self {
                workgroup,
                arn,
                ..Self::default()
            })
        } else {
            let cluster = field(q.input, "ClusterIdentifier");
            let user = field(q.input, "DbUser");
            let prefix = format!("arn:aws:redshift:{region}:{account}");
            q.auth.authorize(&format!("{prefix}:cluster:{cluster}"))?;
            q.auth.action(
                "redshift:GetClusterCredentials",
                &format!("{prefix}:dbuser:{cluster}/{user}"),
            )?;
            Ok(Self {
                cluster: cluster.into(),
                user: user.into(),
                ..Self::default()
            })
        }
    }
    fn connect(
        &self,
        db: &Connection,
        region: &str,
        now: OffsetDateTime,
    ) -> Result<(String, String)> {
        if !self.workgroup.is_empty() {
            let group = workgroup(db, region, &self.arn)?.ok_or_else(|| {
                missing(
                    &self.workgroup,
                    format!(
                        "Workgroup {} does not exist in this Region.",
                        self.workgroup
                    ),
                )
            })?;
            let ns = find_by(
                db,
                SERVERLESS,
                region,
                "namespace",
                "",
                field(&group.document, "namespaceName"),
                "name",
            )?;
            return Ok((field(&ns.document, "dbName").into(), String::new()));
        }
        let name = &self.cluster;
        let row = optional(find_by(db, "redshift", region, "cluster", "", name, "id"))?
            .ok_or_else(|| {
                missing(
                    name,
                    format!("Cluster {name} does not exist in this Region."),
                )
            })?;
        let elapsed = OffsetDateTime::parse(field(&row.document, "ClusterCreateTime"), &Rfc3339)
            .ok()
            .map(|created| (now - created).whole_milliseconds());
        rules::check_cluster(
            name,
            field(&row.document, "ClusterStatus"),
            elapsed,
            field(&row.document, "NodeType"),
        )
        .map_err(invalid)?;
        Ok((
            field(&row.document, "DBName").into(),
            field(&row.document, "MasterUsername").into(),
        ))
    }
    fn response(&self, id: &str, created: i64, database: &str) -> Result<Value> {
        let mut out = json!({"Id":id,"CreatedAt":stamp(created)?,"Database":database});
        target(&mut out, &self.cluster, &self.user, &self.workgroup);
        Ok(out)
    }
}

pub(super) fn expire(db: &rusqlite::Transaction, region: &str, now: i64) -> store::Result<()> {
    db.execute(
        "DELETE FROM aws_redshift_data_statements WHERE region=? AND created_ms<=?",
        params![region, rules::statement_cutoff(now)],
    )?;
    db.execute(
        "UPDATE aws_redshift_data_statements SET client_token=NULL
         WHERE region=? AND client_token IS NOT NULL AND created_ms<=?",
        params![region, rules::token_cutoff(now)],
    )?;
    Ok(())
}

// Match Go's %q for the validated database and user names. Unlike the
// protocol's short diagnostic labels these stored values are never clipped.
fn quote(name: &str) -> String {
    use std::fmt::Write;
    static PRINTABLE: std::sync::LazyLock<regex::Regex> =
        std::sync::LazyLock::new(|| regex::Regex::new(r"[\pL\pM\pN\pP\pS]").unwrap());
    let mut out = String::from("\"");
    for c in name.chars() {
        match c {
            '"' | '\\' => {
                out.push('\\');
                out.push(c);
            }
            c if c.is_ascii() || PRINTABLE.is_match(c.encode_utf8(&mut [0; 4])) => out.push(c),
            c if c as u32 <= 0xffff => write!(out, "\\u{:04x}", c as u32).unwrap(),
            c => write!(out, "\\U{:08x}", c as u32).unwrap(),
        }
    }
    out.push('"');
    out
}

// The error text is durable and its encoded length counts toward the regional limit.
pub(super) fn failure_reason(
    database: &str,
    expected_db: &str,
    user: &str,
    expected_user: &str,
    syntax: Option<String>,
) -> Option<String> {
    if database != expected_db {
        Some(format!("database {} does not exist", quote(database)))
    } else if user != expected_user {
        Some(format!("user {} does not exist", quote(user)))
    } else {
        syntax
    }
}

pub(super) fn execute(q: &mut Lookup, input: &Input, now: i64) -> Result<Value> {
    let t = Target::authorize(q)?;
    let query = field(q.input, "Sql");
    let database = field(q.input, "Database");
    let name = get(q.input, "StatementName");
    let token = get(q.input, "ClientToken");
    let (columns, syntax) = input::parse(query)?;
    let fingerprint = store::fingerprint(input, &["ClientToken"]).map_err(Failure::from)?;
    let region = &q.call.region;
    let principal = q.call.principal;
    let tx = mutation::begin(q.call.request, q.db)?;
    expire(&tx, region, now)?;
    if let Some(token) = token {
        let previous = tx
            .query_row(
                "SELECT id,fingerprint,created_ms FROM aws_redshift_data_statements
             WHERE region=? AND principal=? AND client_token=?",
                params![region, principal, token],
                |r| {
                    Ok((
                        r.get::<_, String>(0)?,
                        r.get::<_, String>(1)?,
                        r.get::<_, i64>(2)?,
                    ))
                },
            )
            .optional()
            .map_err(store::Error::from)?;
        if let Some((id, prior, created)) = previous {
            if prior != fingerprint {
                return Err(invalid("The client token was already used for a different statement request within the last 8 hours.").into());
            }
            let out = t.response(&id, created, database)?;
            mutation::commit(q.call.request, tx)?;
            return Ok(out);
        }
    }
    let (db, user) = t.connect(&tx, region, q.env.now)?;
    let error = failure_reason(database, &db, &t.user, &user, syntax);
    let (status, rows) = rules::terminal(error.is_some());
    let result = if error.is_none() {
        Some(serde_json::to_string(&columns).map_err(|_| internal())?)
    } else {
        None
    };
    let stored: i64 = tx
        .query_row(
            "SELECT COALESCE(SUM(length(CAST(query AS BLOB))
          + COALESCE(length(CAST(statement_name AS BLOB)),0)
          + COALESCE(length(CAST(result AS BLOB)),0)
          + COALESCE(length(CAST(error AS BLOB)),0)),0)
         FROM aws_redshift_data_statements WHERE region=?",
            [region],
            |r| r.get(0),
        )
        .map_err(store::Error::from)?;
    if usize::try_from(stored).map_err(|_| internal())?
        + query.len()
        + name.unwrap_or_default().len()
        + result.as_deref().unwrap_or_default().len()
        + error.as_deref().unwrap_or_default().len()
        > LIMIT
    {
        return Err(Failure::from(Fault{
            kind:"limit".into(),
            message:format!(
                "The simulator keeps at most {LIMIT} bytes of statement text, names, results and errors per Region for the 24-hour retention."
            )
        }).into());
    }
    let id = Generator::parse("uuid")
        .and_then(|g| g.issue("", q.env.entropy))
        .map_err(|_| internal())?;
    tx.execute(
        "INSERT INTO aws_redshift_data_statements(
            id,region,principal,cluster,workgroup,workgroup_arn,database,db_user,statement_name,
            query,status,error,result,result_rows,created_ms,updated_ms,client_token,fingerprint)
         VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
        params![
            id,
            region,
            principal,
            t.cluster,
            t.workgroup,
            t.arn,
            database,
            t.user,
            name,
            query,
            status,
            error,
            result,
            rows,
            now,
            now,
            token,
            fingerprint
        ],
    )
    .map_err(store::Error::from)?;
    let out = t.response(&id, now, database)?;
    mutation::commit(q.call.request, tx)?;
    Ok(out)
}
