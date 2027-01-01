//! What belongs to an incident besides its timeline.
use super::{
    GLOBAL, MODEL, RECORD, RELATED, commit, document, insert, invalid, missing, object,
    open::{Desk, desk},
    printed, row, string,
};
use crate::paged::{paged, shown};
use tenka_sim_aws_catalog::{
    attach::{Input, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{Row, read, write},
};

/// The documented quota of related items per incident.
const ITEMS: usize = 50;
const OF: &str = "incidentRecordArn";

impl Desk<'_, '_> {
    /// Two items are the same when their identifiers are.
    pub(super) fn relate(&mut self, incident: &Row, items: &[&Fields]) -> Result<()> {
        let held = read::list(self.tx, MODEL, GLOBAL, RELATED, &incident.id)?;
        if held.len() + items.len() > ITEMS {
            return Err(fault("limit", "", "An incident holds at most 50 related items.").into());
        }
        let mut seen: Vec<_> = held
            .iter()
            .map(|item| printed(item.document.get("identifier")))
            .collect();
        for item in items {
            let none = Fields::new();
            let identifier = object(item, "identifier").unwrap_or(&none);
            if object(identifier, "value")
                .is_some_and(|value| value.contains_key("pagerDutyIncidentDetail"))
            {
                return Err(invalid("PagerDuty incident details contact an external system and are not supported by the simulator.").into());
            }
            let key = printed(item.get("identifier"));
            if seen.contains(&key) {
                let message = "The incident already holds this related item.";
                return Err(fault("conflict", "", message).into());
            }
            seen.push(key);
            let generated = format!(
                "related-item/{}/{}",
                printed(identifier.get("type")),
                self.issue("hex:32")?.to_uppercase()
            );
            let mut document = document([
                ("generatedId", string(&generated)),
                ("identifier", Raw::Object(identifier.clone())),
            ]);
            if let Some(title) = item.get("title") {
                document.insert("title".into(), title.clone());
            }
            insert(
                self.tx,
                Row {
                    kind: RELATED.into(),
                    parent: incident.id.clone(),
                    id: generated.replace('/', "-"),
                    arn: format!("{}/{generated}", incident.arn),
                    document,
                    ..Row::default()
                },
            )?;
        }
        Ok(())
    }
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, OF);
    q.auth.authorize(arn)?;
    let none = Fields::new();
    let update = object(q.input, "relatedItemsUpdate").unwrap_or(&none);
    commit(q, |q, tx| {
        let incident = row(tx, RECORD, arn)?;
        if let Some(add) = object(update, "itemToAdd") {
            desk(q, tx).relate(&incident, &[add])?;
            return Ok(write::within_budget(tx)?);
        }
        let remove = printed(update.get("itemToRemove"));
        let item = read::list(tx, MODEL, GLOBAL, RELATED, &incident.id)?
            .into_iter()
            .find(|item| printed(item.document.get("identifier")) == remove)
            .ok_or_else(|| missing("related item", &remove))?;
        Ok(write::delete_row(tx, &item)?)
    })?;
    Ok(Fields::new())
}

pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, OF);
    q.auth.authorize(arn)?;
    let incident = row(q.db, RECORD, arn)?;
    let items = read::list(q.db, MODEL, GLOBAL, RELATED, &incident.id)?
        .into_iter()
        .map(|item| shown(q, "RelatedItem", item.document))
        .collect();
    paged(q, input, items, "relatedItems")
}
