//! Package decisions. No statement changes a stored one: its row holds what was
//! true when the package was evaluated.
use super::{
    absent, cursor, invalid, missing,
    packages::Package,
    page, rules,
    stored::{self, RETENTION},
    supplied,
};
use rusqlite::{OptionalExtension, Transaction, params};
use tenka_sim_aws_catalog::{
    attach::{self, Input, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{self, Raw},
    references::Result,
    store::write::exactly_one,
    value::{Canonical, Failure, stamp},
};
use time::{Duration, OffsetDateTime};

/// Bounds of the simulator, not quotas of AWS.
pub(super) const KEPT: i64 = 10000;
pub(super) const BYTES: i64 = 32 << 20;
/// How long a client token is recognized, in milliseconds.
const TOKEN_LIFE: i64 = 3_600_000;
const COLUMNS: &str = "seq, id, purl, mode, reason, evidence, records, completed_ms";

pub(super) struct Decision {
    seq: i64,
    id: String,
    purl: String,
    mode: String,
    reason: String,
    evidence: String,
    records: i64,
    completed: i64,
}

fn millis(time: OffsetDateTime) -> i64 {
    i64::try_from(time.unix_timestamp_nanos().div_euclid(1_000_000)).unwrap_or(i64::MAX)
}

/// The time after which a decision is still kept.
fn floor(q: &Lookup<'_, '_, '_, '_>) -> i64 {
    millis(q.env.now - RETENTION)
}

impl Decision {
    fn read(row: &rusqlite::Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            seq: row.get(0)?,
            id: row.get(1)?,
            purl: row.get(2)?,
            mode: row.get(3)?,
            reason: row.get(4)?,
            evidence: row.get(5)?,
            records: row.get(6)?,
            completed: row.get(7)?,
        })
    }

    /// Both actions follow from the mode: a match that no exception suppressed
    /// is evaluated as DENY, and only ENFORCE acts on it.
    fn view(&self) -> Result<Fields> {
        let (evaluated, enforced) = match self.mode.as_str() {
            "NONE" => ("ALLOW", "ALLOW"),
            "ENFORCE" => ("DENY", "DENY"),
            _ => ("DENY", "ALLOW"),
        };
        let at = OffsetDateTime::UNIX_EPOCH
            .checked_add(Duration::milliseconds(self.completed))
            .map(stamp::format)
            .ok_or_else(internal)?;
        let members = [
            ("decisionId", self.id.as_str()),
            ("canonicalPurl", &self.purl),
            ("evaluatedAction", evaluated),
            ("enforcementAction", enforced),
            ("enforcementMode", &self.mode),
            ("reason", &self.reason),
            ("evaluatedAt", &at),
            ("completedAt", &at),
        ];
        let members = members.map(|(member, text)| (member.into(), Raw::String(text.into())));
        Ok(Fields::from(members))
    }

    /// The header tells an ALLOW without any record of the package from one
    /// about a package that the file knows.
    fn answer(&self, q: &Lookup<'_, '_, '_, '_>) -> Result<Fields> {
        let mut out = attach::output(q, self.view()?)?;
        attach::header(
            &mut out,
            "X-Simulator-Package-Records",
            self.records.to_string(),
        );
        Ok(out)
    }
}

pub(super) fn decide(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let (token, purl) = (text(q.input, "clientToken"), text(q.input, "purl"));
    let id = attach::issue(q, "alnum:26")?;
    let package = Package::read(purl)?;
    let facts = supplied::about(&supplied::vulnerabilities(q)?, &package);
    let completed = millis(q.env.now);
    let tx = mutation::begin(q.call.request, q.db)?;
    let earlier = tx
        .query_row(
            &format!("SELECT {COLUMNS} FROM aws_continuum_decisions WHERE region=? AND token=? AND completed_ms>? ORDER BY seq DESC LIMIT 1"),
            params![q.call.region, token, completed - TOKEN_LIFE],
            Decision::read,
        )
        .optional()?;
    let decision = match earlier {
        Some(earlier) if earlier.purl != purl => {
            return Err(invalid(
                "clientToken",
                "The client token was already used with a different package URL.",
            )
            .into());
        }
        Some(earlier) => earlier,
        None => {
            let verdict = rules::evaluate(
                &package,
                &facts,
                &stored::policies(q, &tx)?,
                &stored::exceptions(q, &tx)?,
            );
            let decision = Decision {
                seq: 0,
                id,
                purl: purl.into(),
                mode: verdict.mode.name().into(),
                reason: verdict.reason.into(),
                evidence: encoded(&verdict.evidence)?,
                records: facts.ids.len() as i64,
                completed,
            };
            keep(&tx, &q.call.region, token, &decision, floor(q))?;
            decision
        }
    };
    mutation::commit(q.call.request, tx)?;
    decision.answer(q)
}

/// The evidence as it is stored. No evidence is null.
fn encoded(evidence: &[serde_json::Value]) -> Result<String> {
    if evidence.is_empty() {
        return Ok("null".into());
    }
    let items = evidence
        .iter()
        .map(|item| attach::document(item).map(Raw::Object))
        .collect::<std::result::Result<_, _>>()?;
    let data = raw::encode(&Raw::Array(items)).map_err(Failure::from)?;
    Ok(String::from_utf8(data).map_err(|_| internal())?)
}

/// Store a decision and remove the ones that no longer have a place.
pub(super) fn keep(
    tx: &Transaction<'_>,
    region: &str,
    token: &str,
    decision: &Decision,
    floor: i64,
) -> Result<()> {
    let bytes = decision.purl.len() + decision.evidence.len();
    exactly_one(tx.execute(
        "INSERT INTO aws_continuum_decisions(region,id,token,purl,mode,reason,evidence,records,bytes,completed_ms) VALUES(?,?,?,?,?,?,?,?,?,?)",
        params![
            region,
            decision.id,
            token,
            decision.purl,
            decision.mode,
            decision.reason,
            decision.evidence,
            decision.records,
            bytes as i64,
            decision.completed
        ],
    ))?;
    tx.execute(
        "DELETE FROM aws_continuum_decisions WHERE seq IN (SELECT seq FROM (
            SELECT seq, completed_ms, row_number() OVER newest AS place, sum(bytes) OVER newest AS size
            FROM aws_continuum_decisions WHERE region=? WINDOW newest AS (ORDER BY seq DESC)) WHERE place>? OR size>? OR completed_ms<=?)",
        params![region, KEPT, BYTES, floor],
    )?;
    Ok(())
}

/// The decision that a request names.
fn named(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Decision> {
    q.auth.authorize("*")?;
    let id = text(q.input, "decisionId");
    let found = q
        .db
        .query_row(
            &format!("SELECT {COLUMNS} FROM aws_continuum_decisions WHERE region=? AND id=? AND completed_ms>?"),
            params![q.call.region, id, floor(q)],
            Decision::read,
        )
        .optional()?;
    Ok(found.ok_or_else(|| missing(id))?)
}

pub(super) fn get(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    named(q)?.answer(q)
}

pub(super) fn evidence(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let decision = named(q)?;
    let items = serde_json::from_str::<Option<Vec<serde_json::Value>>>(&decision.evidence)
        .map_err(|_| internal())?
        .unwrap_or_default();
    let items = (1..)
        .zip(&items)
        .map(|(place, item)| Ok((place, attach::document(item)?)))
        .collect::<Result<_>>()?;
    page(q, input, "evidence", items)
}

/// The newest decision first. `completedAfter` includes its time and
/// `completedBefore` does not.
pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let cursor = cursor(q, input)?;
    let sent = |member: &str| match input.get(member) {
        Some(Canonical::Timestamp(at)) => Some(millis(*at)),
        _ => None,
    };
    let from = sent("completedAfter").map_or(floor(q) + 1, |from| from.max(floor(q) + 1));
    let until = sent("completedBefore").unwrap_or(1 << 62);
    let below = cursor.after.unwrap_or(1 << 62);
    let more = cursor.limit as i64 + 1;
    let mut statement = q.db.prepare(&format!("SELECT {COLUMNS} FROM aws_continuum_decisions WHERE region=? AND seq<? AND completed_ms>=? AND completed_ms<? ORDER BY seq DESC LIMIT ?"))?;
    let mut found = statement
        .query_map(
            params![q.call.region, below, from, until, more],
            Decision::read,
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut out = Fields::new();
    if found.len() > cursor.limit {
        found.truncate(cursor.limit);
        cursor.next(q, &mut out, found.last().map_or(0, |last| last.seq));
    }
    let page = found
        .iter()
        .map(|one| one.view().map(Raw::Object))
        .collect::<Result<_>>()?;
    out.insert("decisions".into(), Raw::Array(page));
    attach::output(q, out)
}

pub(super) fn vulnerability(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let id = text(q.input, "vulnerabilityId");
    let known = supplied::vulnerabilities(q)?;
    let Some(known) = known.into_iter().find(|one| one.id == id) else {
        return Err(absent(format!(
            "The simulator has no information about the vulnerability '{id}'. It knows only the vulnerabilities in the operator's file."
        ))
        .into());
    };
    attach::output(q, known.record)
}

/// A decision without any match.
#[cfg(test)]
pub(super) fn sample() -> Decision {
    Decision {
        seq: 0,
        id: "new".into(),
        purl: "pkg:npm/a@1.0.0".into(),
        mode: "NONE".into(),
        reason: "NO_DENY_MATCH".into(),
        evidence: "null".into(),
        records: 0,
        completed: 2,
    }
}
