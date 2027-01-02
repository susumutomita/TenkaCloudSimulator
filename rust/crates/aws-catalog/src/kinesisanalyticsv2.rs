//! Regional inventory of stored Managed Service for Apache Flink applications.
use crate::{
    attach::{self, Attachment, Hook, Input},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{self, page},
    value::{Canonical, project},
};

pub(crate) const HOOKS: &[Attachment] = &[(
    "kinesisanalyticsv2.ListApplications.handle",
    Hook::Handle(list),
)];

fn list(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let call = q.call;
    let limit = match input.get("Limit") {
        Some(Canonical::Integer(n @ 1..=50)) => *n,
        None => 50,
        _ => return Err(attach::refuse("InvalidArgumentException", "Invalid Limit.").into()),
    };
    let after = match input.get("NextToken") {
        None => 0,
        Some(Canonical::String(token)) => page::page_after(token, call.name, &call.region, "")
            .ok_or_else(|| {
                attach::fault(
                    "token",
                    "InvalidArgumentException",
                    "The NextToken is not valid for this request.",
                )
            })?,
        _ => return Err(store::Error::Invalid("invalid application token type").into()),
    };
    q.auth.authorize("*")?;
    let mut statement = q.db.prepare(
        "SELECT arn,name,runtime,mode,version,seq FROM aws_flink_applications
         WHERE region=? AND seq>? ORDER BY seq LIMIT ?",
    )?;
    let mut rows = statement.query(rusqlite::params![call.region, after, limit + 1])?;
    let mut summaries = Vec::new();
    let mut fields = Fields::new();
    let mut last = 0;
    while let Some(row) = rows.next()? {
        if summaries.len() == limit as usize {
            fields.insert(
                "NextToken".into(),
                Raw::String(page::page_token(call.name, &call.region, "", last)),
            );
            break;
        }
        // The Go catalog stores application definitions only. Its summaries
        // always report READY, independent of any execution environment.
        let mut summary = Fields::from([
            ("ApplicationARN".into(), Raw::String(row.get(0)?)),
            ("ApplicationName".into(), Raw::String(row.get(1)?)),
            ("RuntimeEnvironment".into(), Raw::String(row.get(2)?)),
            (
                "ApplicationVersionId".into(),
                Raw::Number(row.get::<_, i64>(4)?.to_string()),
            ),
            ("ApplicationStatus".into(), Raw::String("READY".into())),
        ]);
        if let Some(mode) = row.get::<_, Option<String>>(3)? {
            summary.insert("ApplicationMode".into(), Raw::String(mode));
        }
        last = row.get(5)?;
        summaries.push(Raw::Object(summary));
    }
    fields.insert("ApplicationSummaries".into(), Raw::Array(summaries));
    let model = call.service.model();
    let shape = model.operations[call.name]
        .output
        .as_deref()
        .ok_or(store::Error::Invalid("missing application list shape"))?;
    match project(model, shape, &Raw::Object(fields), 0) {
        Some(Raw::Object(output)) => Ok(output),
        _ => Err(store::Error::Invalid("invalid application summaries").into()),
    }
}
