//! Store only modeled definition members. The parent and all references are
//! checked in the same SQLite snapshot as the pending change.
use super::*;
use std::collections::BTreeSet;

fn time(ms: i64) -> Result<Value> {
    Ok(stamp::format(
        OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000)
            .map_err(|_| internal())?,
    )
    .into())
}
fn decode(doc: &str) -> Result<Value> {
    serde_json::from_str::<Value>(doc)
        .ok()
        .filter(Value::is_object)
        .ok_or_else(|| internal().into())
}
impl Scope<'_> {
    pub(super) fn identity(&self) -> Value {
        let mut out = json!({"botId":self.bot,"localeId":self.locale,"botVersion":"DRAFT"});
        if self.kind == "slot" {
            out["intentId"] = self.owner.into();
        }
        out
    }
    fn exists(&self, db: &Connection, kind: &str, owner: &str, id: &str) -> Result<bool> {
        Ok(db.query_row(
            "SELECT EXISTS(SELECT 1
             FROM aws_lex_elements
             WHERE region=? AND bot_id=? AND locale=?
             AND kind=?
             AND intent_id=? AND id=?)",
            [self.region, self.bot, self.locale, kind, owner, id],
            |r| r.get(0),
        )?)
    }
    pub(super) fn parent(&self, db: &Connection, read: bool, op: &str) -> Result<i64> {
        let bot: bool = db.query_row(
            "SELECT EXISTS(SELECT 1
             FROM aws_catalog_resources
             WHERE service='lexv2-models' AND region=?
             AND kind='bot' AND parent='' AND id=?)",
            [self.region, self.bot],
            |r| r.get(0),
        )?;
        if !bot {
            return Err(missing(read, format!("Bot {} does not exist.", self.bot)).into());
        }
        let doc: String = db
            .query_row(
                "SELECT document
             FROM aws_catalog_resources
             WHERE service='lexv2-models' AND region=?
             AND kind='botLocale' AND parent=?
             AND name=?",
                [self.region, self.bot, self.locale],
                |r| r.get(0),
            )
            .optional()?
            .ok_or_else(|| {
                missing(
                    read,
                    format!("Locale {} does not exist in bot {}.", self.locale, self.bot),
                )
            })?;
        // DeleteSlot checks for the slot itself even after its intent has been removed.
        if self.kind == "slot"
            && op != "DeleteSlot"
            && !self.exists(db, "intent", "", self.owner)?
        {
            return Err(missing(read, format!("Intent {} does not exist.", self.owner)).into());
        }
        Ok(attach::millis(&decode(&doc)?["creationDateTime"]).unwrap_or_default())
    }
    pub(super) fn load(
        &self,
        db: &Connection,
        id: Option<&str>,
        created: i64,
    ) -> Result<Vec<Value>> {
        let mut items = Vec::new();
        if self.kind == "intent" && id.is_none_or(|i| i == FALLBACK) {
            let mut fallback = self.identity();
            fallback["intentName"] = "FallbackIntent".into();
            fallback["intentId"] = FALLBACK.into();
            fallback["parentIntentSignature"] = "AMAZON.FallbackIntent".into();
            fallback["description"] = "Default intent when no other intent matches".into();
            fallback["creationDateTime"] = time(created)?;
            fallback["lastUpdatedDateTime"] = time(created)?;
            items.push(fallback);
        }
        let mut stmt = db.prepare(
            "SELECT id,name,doc,created_ms,updated_ms
             FROM aws_lex_elements
             WHERE region=?1 AND bot_id=?2 AND locale=?3
             AND kind=?4
             AND intent_id=?5 AND (?6 IS NULL OR id=?6) ORDER BY created_ms,id",
        )?;
        let mut rows = stmt.query(params![
            self.region,
            self.bot,
            self.locale,
            self.kind,
            self.owner,
            id
        ])?;
        while let Some(row) = rows.next()? {
            let mut item = decode(&row.get::<_, String>(2)?)?;
            for (k, v) in self.identity().as_object().ok_or_else(internal)? {
                item[k] = v.clone();
            }
            item[format!("{}Id", self.kind)] = row.get::<_, String>(0)?.into();
            item[format!("{}Name", self.kind)] = row.get::<_, String>(1)?.into();
            item["creationDateTime"] = time(row.get(3)?)?;
            item["lastUpdatedDateTime"] = time(row.get(4)?)?;
            items.push(item);
        }
        Ok(items)
    }
    fn limits(&self, db: &Connection, id: &str, doc: &Value, create: bool) -> Result<()> {
        if create {
            let large = matches!(self.locale, "en_US" | "en_GB" | "en_AU");
            let (limit, label) = match self.kind {
                "intent" => (if large { 1000 } else { 250 }, "intents"),
                "slotType" => (if large { 250 } else { 100 }, "custom slot types"),
                _ => (if large { 4000 } else { 2000 }, "slots"),
            };
            let (total, owned): (i64, i64) = db.query_row(
                "SELECT count(*),count(*) FILTER (WHERE intent_id=?)
             FROM aws_lex_elements
             WHERE region=? AND bot_id=? AND locale=?
             AND kind=?",
                [self.owner, self.region, self.bot, self.locale, self.kind],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )?;
            if self.kind == "slot" && owned >= 100 {
                return Err(quota("An intent holds at most 100 slots.").into());
            }
            if total + i64::from(self.kind == "intent") >= limit {
                return Err(quota(format!(
                    "Locale {} holds at most {limit} {label}.",
                    self.locale
                ))
                .into());
            }
        }
        if self.kind == "slotType" {
            let used: i64 = db.query_row(
                "SELECT coalesce(sum(1+coalesce(json_array_length(v.value,'$.synonyms'),0)),0)
             FROM aws_lex_elements e,json_each(e.doc,'$.slotTypeValues') v
             WHERE e.region=? AND e.bot_id=? AND e.locale=?
             AND e.kind='slotType' AND e.id<>?",
                [self.region, self.bot, self.locale, id],
                |r| r.get(0),
            )?;
            let count = list(&doc["slotTypeValues"])
                .iter()
                .map(|v| 1 + list(&v["synonyms"]).len())
                .sum::<usize>();
            if used + i64::try_from(count).map_err(|_| internal())? > 50000 {
                return Err(quota(format!(
                    "Locale {} holds at most 50000 slot type values and synonyms.",
                    self.locale
                ))
                .into());
            }
        }
        Ok(())
    }
    pub(super) fn save(
        &self,
        db: &Connection,
        id: &str,
        data: &Value,
        now: i64,
        create: bool,
    ) -> Result<Value> {
        let name = text(&data[format!("{}Name", self.kind)]);
        let members: &[&str] = match self.kind {
            "intent" => &[
                "intentDisplayName",
                "description",
                "sampleUtterances",
                "slotPriorities",
                "intentClosingSetting",
                "dialogCodeHook",
                "fulfillmentCodeHook",
            ],
            "slot" => &[
                "description",
                "slotTypeId",
                "valueElicitationSetting",
                "multipleValuesSetting",
            ],
            _ => &["description", "slotTypeValues", "valueSelectionSetting"],
        };
        let mut doc = json!({});
        for &key in members {
            if let Some(value) = data.get(key) {
                doc[key] = value.clone();
            }
        }
        if self.kind == "slot" {
            let ty = text(&data["slotTypeId"]);
            if ty != "AMAZON.Number" && !self.exists(db, "slotType", "", ty)? {
                return Err(missing(false, format!("Slot type {ty} does not exist.")).into());
            }
        }
        if self.kind == "intent" {
            if id == FALLBACK {
                return Err(invalid(
                    "The built-in AMAZON.FallbackIntent cannot be changed by the simulator.",
                )
                .into());
            }
            if name == "FallbackIntent" {
                return Err(conflict(
                    "The intent name FallbackIntent is used by the built-in AMAZON.FallbackIntent.",
                )
                .into());
            }
        }
        if !create && !self.exists(db, self.kind, self.owner, id)? {
            return Err(missing(false, format!("{} {id} does not exist.", self.label)).into());
        }
        let mut seen = BTreeSet::new();
        for entry in list(&doc["slotPriorities"]) {
            let slot = text(&entry["slotId"]);
            if !seen.insert(slot) {
                return Err(
                    invalid(format!("Slot {slot} is listed twice in slotPriorities.")).into(),
                );
            }
            if !self.exists(db, "slot", id, slot)? {
                return Err(
                    missing(false, format!("Slot {slot} is not a slot of intent {id}.")).into(),
                );
            }
        }
        self.limits(db, id, &doc, create)?;
        let duplicate: bool = db.query_row(
            "SELECT EXISTS(SELECT 1
             FROM aws_lex_elements
             WHERE region=? AND bot_id=? AND locale=?
             AND kind=?
             AND intent_id=?
             AND name=? AND id<>?)",
            [
                self.region,
                self.bot,
                self.locale,
                self.kind,
                self.owner,
                name,
                id,
            ],
            |r| r.get(0),
        )?;
        if duplicate {
            let parent = if self.kind == "slot" {
                "intent"
            } else {
                "locale"
            };
            return Err(conflict(format!(
                "{} name {name} is already used in this {parent}.",
                self.label
            ))
            .into());
        }
        let encoded = doc.to_string();
        let args = params![
            self.region,
            self.bot,
            self.locale,
            self.kind,
            self.owner,
            id,
            name,
            encoded,
            now
        ];
        let sql = if create {
            "INSERT INTO aws_lex_elements(region,bot_id,locale,kind,intent_id,id,name,doc,created_ms,updated_ms)
             VALUES(?1,?2,?3,?4,?5,?6,?7,?8,?9,?9)"
        } else {
            "UPDATE aws_lex_elements SET name=?7,doc=?8,updated_ms=?9
             WHERE region=?1 AND bot_id=?2 AND locale=?3
             AND kind=?4
             AND intent_id=?5 AND id=?6"
        };
        write::exactly_one(db.execute(sql, args))?;
        let mut item = self.load(db, Some(id), now)?.pop().ok_or_else(internal)?;
        if create {
            item.as_object_mut()
                .ok_or_else(internal)?
                .remove("lastUpdatedDateTime");
        }
        Ok(item)
    }
    pub(super) fn delete(&self, db: &Connection, id: &str, data: &Value, now: i64) -> Result<()> {
        if !self.exists(db, self.kind, self.owner, id)? {
            return Err(missing(false, format!("{} {id} does not exist.", self.label)).into());
        }
        let key = [self.region, self.bot, self.locale, id];
        match self.kind {
            "slotType" => {
                let n: i64 = db.query_row(
                    "SELECT count(*)
             FROM aws_lex_elements
             WHERE region=? AND bot_id=? AND locale=?
             AND kind='slot'
             AND json_extract(doc,'$.slotTypeId')=?",
                    key,
                    |r| r.get(0),
                )?;
                if n > 0 && data["skipResourceInUseCheck"] != true {
                    return Err(missing(false,format!("Slot type {id} is used by {n} slots; set skipResourceInUseCheck to true to delete it anyway.")).into());
                }
            }
            "intent" => {
                db.execute(
                    "DELETE
             FROM aws_lex_elements
             WHERE region=? AND bot_id=? AND locale=?
             AND kind='slot'
             AND intent_id=?",
                    key,
                )?;
            }
            _ => {
                let raw: String = db.query_row(
                    "SELECT doc
             FROM aws_lex_elements
             WHERE region=? AND bot_id=? AND locale=?
             AND kind='intent' AND id=?",
                    [self.region, self.bot, self.locale, self.owner],
                    |r| r.get(0),
                )?;
                let mut doc = decode(&raw)?;
                if let Some(items) = doc["slotPriorities"].as_array_mut() {
                    let n = items.len();
                    items.retain(|v| v["slotId"] != id);
                    if items.len() != n {
                        write::exactly_one(db.execute(
                            "UPDATE aws_lex_elements SET doc=?,updated_ms=?
             WHERE region=? AND bot_id=? AND locale=?
             AND kind='intent' AND id=?",
                            params![
                                doc.to_string(),
                                now,
                                self.region,
                                self.bot,
                                self.locale,
                                self.owner
                            ],
                        ))?;
                    }
                }
            }
        }
        write::exactly_one(db.execute(
            "DELETE
             FROM aws_lex_elements
             WHERE region=? AND bot_id=? AND locale=?
             AND kind=?
             AND intent_id=? AND id=?",
            [
                self.region,
                self.bot,
                self.locale,
                self.kind,
                self.owner,
                id,
            ],
        ))?;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn draft_references_and_replacement_share_the_parent_transaction() -> Result<()> {
        let db = Connection::open_in_memory()?;
        let schema = include_str!("../../../../generated/schema/default.sql");
        let ddl = schema
            .split_once("CREATE TABLE aws_lex_elements(")
            .unwrap()
            .1
            .split_once(';')
            .unwrap()
            .0;
        db.execute_batch(&format!("CREATE TABLE aws_lex_elements({ddl};"))?;
        let tx = db.unchecked_transaction()?;
        let intent = Scope {
            kind: "intent",
            label: "Intent",
            owner: "",
            bot: "SAMPLE0001",
            region: "us-east-1",
            locale: "en_US",
        };
        let ty = Scope {
            kind: "slotType",
            label: "Slot type",
            ..intent
        };
        let slot = Scope {
            kind: "slot",
            label: "Slot",
            owner: "INTENT0001",
            ..intent
        };
        let id = "SLOTTYPE01";
        let slot_id = "SLOT000001";
        let definition = json!({"slotName":"Color","slotTypeId":id,"valueElicitationSetting":{"slotConstraint":"Optional"}});
        intent.save(
            &tx,
            slot.owner,
            &json!({"intentName":"Select","description":"initial"}),
            10,
            true,
        )?;
        assert!(slot.save(&tx, slot_id, &definition, 11, true).is_err());
        ty.save(
            &tx,
            id,
            &json!({"slotTypeName":"Color","slotTypeValues":[{"sampleValue":{"value":"blue"}}]}),
            12,
            true,
        )?;
        slot.save(&tx, slot_id, &definition, 13, true)?;
        assert!(ty.delete(&tx, id, &json!({}), 14).is_err());
        let updated = intent.save(
            &tx,
            slot.owner,
            &json!({"intentName":"Select","slotPriorities":[{"slotId":slot_id,"priority":1}]}),
            15,
            false,
        )?;
        assert!(updated.get("description").is_none());
        assert_eq!(updated["creationDateTime"], time(10)?);
        slot.delete(&tx, slot_id, &json!({}), 16)?;
        assert_eq!(
            intent.load(&tx, Some(slot.owner), 0)?[0]["slotPriorities"],
            json!([])
        );
        slot.save(&tx, slot_id, &definition, 17, true)?;
        intent.delete(&tx, slot.owner, &json!({}), 18)?;
        assert!(slot.load(&tx, None, 0)?.is_empty());
        ty.delete(&tx, id, &json!({}), 19)?;
        tx.commit()?;
        Ok(())
    }
}
