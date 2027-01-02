//! DRAFT locale metadata under an existing bot. A submitted build is only
//! observed from stored timestamps. No speech, inference or builds are run.
use super::{Fields, Input, Lookup, Projection, Result, attach, invalid};
use tenka_sim_aws_catalog::{
    attach::{Checked, Viewed, text},
    authorize::Checks,
    raw::Raw,
};
use time::{Duration, OffsetDateTime, format_description::well_known::Rfc3339};

pub(super) fn bot(checks: &Checks<'_>, _: &str) -> String {
    format!(
        "arn:aws:lex:{}:{}:bot/{}",
        checks.region(),
        checks.account(),
        text(checks.input(), "botId")
    )
}

fn locale_id(value: &str) -> bool {
    let Some((language, region)) = value.split_once('_') else {
        return false;
    };
    (2..=3).contains(&language.len())
        && language.bytes().all(|b| b.is_ascii_lowercase())
        && (2..=3).contains(&region.len())
        && region
            .bytes()
            .all(|b| b.is_ascii_uppercase() || b.is_ascii_digit())
}

pub(super) fn metadata(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    if text(q.input, "botVersion") != "DRAFT" {
        return Err(attach::fault(
            "notfound",
            "ResourceNotFoundException",
            "Only the DRAFT bot version exists in the simulator.",
        )
        .into());
    }
    if q.call.name == "CreateBotLocale" && !locale_id(text(q.input, "localeId")) {
        return Err(
            invalid("localeId must have the language_REGION form, for example en_US.").into(),
        );
    }
    if [
        "voiceSettings",
        "unifiedSpeechSettings",
        "speechRecognitionSettings",
        "generativeAISettings",
    ]
    .iter()
    .any(|key| q.input.contains_key(*key))
    {
        return Err(
            attach::fault("unimplemented", "", "Only locale metadata is supported.").into(),
        );
    }
    if q.call.name == "DeleteBotLocale" {
        return delete(q, out);
    }
    attach::generic(q, input, out)
}

// The catalog row and its separately stored DRAFT definitions must disappear
// together. Leave snapshots and runtime state entirely outside this operation.
fn delete(q: &mut Lookup<'_, '_, '_, '_>, out: &mut Projection<'_, '_>) -> Result<Fields> {
    attach::only(q, &[])?;
    let (mut row, _) = q.lookup(attach::resource(q, "botLocale")?)?;
    let tx = super::mutation::begin(q.call.request, q.db)?;
    let key = [row.region.as_str(), row.parent.as_str(), row.name.as_str()];
    if row.document.contains_key("SimulatorBuildSubmitted")
        || text(&row.document, "botLocaleStatus") != "NotBuilt"
        || tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_lex_builds WHERE region=?1 AND bot_id=?2 AND locale=?3)
             OR EXISTS(SELECT 1 FROM aws_lex_sessions WHERE region=?1 AND bot_id=?2 AND locale=?3)",
            key, |r| r.get::<_, bool>(0),
        )?
    {
        return Err(attach::fault("unimplemented", "", "Only unbuilt DRAFT locale definitions can be deleted.").into());
    }
    super::write::delete_row(&tx, &row)?;
    tx.execute(
        "DELETE FROM aws_lex_elements WHERE region=? AND bot_id=? AND locale=?",
        key,
    )?;
    row.document
        .insert("botLocaleStatus".into(), Raw::String("Deleting".into()));
    let reply = out.output(&row)?;
    super::mutation::commit(q.call.request, tx)?;
    Ok(reply)
}

pub(super) fn view(view: &Viewed<'_>, out: &mut Fields) -> Checked {
    let doc = &view.row.document;
    let Some(Raw::String(submitted)) = doc.get("SimulatorBuildSubmitted") else {
        return Ok(());
    };
    let since = OffsetDateTime::parse(submitted, &Rfc3339).map_err(|_| attach::internal())?;
    let failure = text(doc, "SimulatorBuildFailure");
    let status = if view.now - since < Duration::seconds(3) {
        "Building"
    } else if failure.is_empty() {
        "Built"
    } else {
        "Failed"
    };
    out.insert("botLocaleStatus".into(), Raw::String(status.into()));
    out.insert(
        "lastBuildSubmittedDateTime".into(),
        Raw::String(submitted.clone()),
    );
    if !failure.is_empty() {
        out.insert(
            "failureReasons".into(),
            Raw::Array(vec![Raw::String(failure.into())]),
        );
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use tenka_sim_aws_catalog::store::Row;
    #[test]
    fn stored_locale_transitions_are_observed_without_mutation() {
        assert!(locale_id("en_US") && locale_id("abc_419"));
        assert!(!locale_id("en_us") && !locale_id("a_US") && !locale_id("en_US_1"));
        let db = rusqlite::Connection::open_in_memory().unwrap();
        let mut row = Row::default();
        row.document.insert(
            "SimulatorBuildSubmitted".into(),
            Raw::String("1970-01-01T00:00:00Z".into()),
        );
        row.document.insert(
            "SimulatorBuildFailure".into(),
            Raw::String("Example".into()),
        );
        for (second, status) in [(2, "Building"), (3, "Failed")] {
            let mut answer = Fields::new();
            view(
                &Viewed {
                    db: &db,
                    row: &row,
                    now: OffsetDateTime::UNIX_EPOCH + Duration::seconds(second),
                    answer: "read",
                },
                &mut answer,
            )
            .unwrap();
            assert_eq!(text(&answer, "botLocaleStatus"), status);
        }
        assert!(!row.document.contains_key("botLocaleStatus"));
    }
}
