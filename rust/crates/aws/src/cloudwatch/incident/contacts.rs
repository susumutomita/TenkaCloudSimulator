//! Settle locally scheduled contact pages before starting another engagement.
//! No address in a stored channel is ever contacted.
use super::*;
use rusqlite::params;
use serde::{Deserialize, Serialize};

const CONTACTS: &str = "ssm-contacts";
fn millis(ms: i64) -> Step<String> {
    catalog::stamp(i128::from(ms) * 1_000_000)
}

#[derive(Default, Serialize, Deserialize)]
#[serde(default)]
struct Page {
    at: i64,
    channel: String,
}

#[derive(Default, Serialize, Deserialize)]
#[serde(default)]
struct Track {
    contact: String,
    stage: i64,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    essential: bool,
    start: i64,
    end: i64,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    steps: Vec<Page>,
}

#[derive(Default, Serialize, Deserialize)]
#[serde(default)]
struct State {
    end: i64,
    tracks: Option<Vec<Track>>,
}

fn targets(stage: &Value) -> Vec<(&str, bool)> {
    let mut result: Vec<(&str, bool)> = Vec::new();
    for item in list(&stage["Targets"]) {
        let info = &item["ContactTargetInfo"];
        let (arn, essential) = if info.is_object() {
            (text(&info["ContactId"]), info["IsEssential"] == true)
        } else if item["ChannelTargetInfo"].is_object() {
            (text(&item["ChannelTargetInfo"]["ContactChannelId"]), false)
        } else {
            continue;
        };
        if let Some((_, required)) = result.iter_mut().find(|(key, _)| *key == arn) {
            *required |= essential;
        } else {
            result.push((arn, essential));
        }
    }
    result
}
fn duration(stage: &Value) -> i64 {
    (stage["DurationInMinutes"].as_f64().unwrap_or_default() as i64).wrapping_mul(60_000)
}
fn track(contact: &Resource, stage: i64, essential: bool, start: i64) -> Track {
    let mut t = Track {
        contact: contact.arn.clone(),
        stage,
        essential,
        start,
        end: start,
        steps: Vec::new(),
    };
    for s in list(&contact.doc["Plan"]["Stages"]) {
        for (channel, _) in targets(s) {
            t.steps.push(Page {
                at: t.end,
                channel: channel.into(),
            });
        }
        t.end = t.end.wrapping_add(duration(s));
    }
    t
}

impl State {
    fn pages(&self) -> impl Iterator<Item = &Page> {
        self.tracks.iter().flatten().flat_map(|t| &t.steps)
    }
    fn save(&self, doc: &mut Value, now: i64) -> Step<()> {
        let end = self
            .tracks
            .iter()
            .flatten()
            .fold(self.end, |n, t| n.max(t.end));
        doc["simulatorProgress"] = encode(self).into();
        doc["simulatorEnds"] = end.into();
        doc["simulatorLeft"] = self.pages().count().into();
        doc.as_object_mut()
            .ok_or(Fault::Storage)?
            .remove("simulatorDue");
        if let Some(due) = self.pages().map(|p| p.at).min().filter(|&t| t < i64::MAX) {
            doc["simulatorDue"] = due.into();
        }
        if doc["StopTime"].is_null() && end <= now {
            doc["StopTime"] = millis(end)?.into();
        }
        Ok(())
    }
}

impl Context<'_, '_> {
    pub(super) fn engage(&self, plan: &Resource, incident: &Resource) -> Step<()> {
        let mut seen = std::collections::BTreeSet::new();
        for arn in list(&plan.doc["engagements"]).iter().map(text) {
            if !seen.insert(arn) {
                continue;
            }
            let (_, reason) = self.attempt(|| {
                let Some(contact) = self.find(CONTACTS, arn)?.filter(|r| r.kind == "contact")
                else {
                    return refused(format!("The contact {arn} does not exist."));
                };
                self.settle(&contact.region, self.host.unix_millis())?;
                self.start_engagement(&contact, incident, self.host.unix_nanos())
            })?;
            if !reason.is_empty() {
                self.event(
                    incident,
                    "Simulator Engagement Start Failure",
                    json!({"contactArn":arn,"reason":reason}),
                )?;
            }
        }
        Ok(())
    }

    fn planned(&self, contact: &Resource, now: i64) -> Step<State> {
        if contact.doc["Type"] != "ESCALATION" {
            return Ok(State {
                end: now,
                tracks: Some(vec![track(contact, -1, false, now)]),
            });
        }
        let mut state = State {
            end: now,
            tracks: None,
        };
        let mut size = 0;
        for (stage, s) in list(&contact.doc["Plan"]["Stages"]).iter().enumerate() {
            for (arn, essential) in targets(s) {
                let Some(person) = self.find(CONTACTS, arn)? else {
                    continue;
                };
                let t = track(&person, stage as i64, essential, state.end);
                size += t.steps.len().max(1);
                if size > 100 {
                    return refused(
                        "The simulator engages at most 100 contact channels in all stages of one plan, those of its contacts included.",
                    );
                }
                state.tracks.get_or_insert_default().push(t);
            }
            state.end = state.end.wrapping_add(duration(s));
        }
        Ok(state)
    }

    fn start_engagement(
        &self,
        contact: &Resource,
        incident: &Resource,
        nanos: i128,
    ) -> Step<String> {
        let now = nanos.div_euclid(1_000_000) as i64;
        let state = self.planned(contact, now)?;
        self.make_room(&contact.region, state.pages().count() as i64, now)?;
        let id = self.id()?;
        let arn = format!(
            "arn:aws:ssm-contacts:{}:000000000000:engagement/{}/{id}",
            contact.region, contact.name
        );
        let title = text(&incident.doc["title"]);
        let impact = &incident.doc["impact"];
        let doc = json!({"Sender":WATCH,"IncidentId":incident.arn,"Subject":format!("Incident: {title}"),
            "Content":format!("Incident: {title}\nImpact: {impact}\nRecord: {}",incident.arn),
            "PublicSubject":"Incident Manager","PublicContent":"You are engaged in an incident. Open Incident Manager for the details.",
            "EngagementArn":arn,"ContactArn":contact.arn,"StartTime":catalog::stamp(nanos)?});
        let mut r = Resource::child("engagement", "", id, arn, doc);
        r.region = contact.region.clone();
        let seq = self.next()?;
        self.run_due(&mut r, state, now)?;
        self.insert(CONTACTS, &r, seq)?;
        Ok(r.arn)
    }

    // Include scheduled pages when computing capacity. Evict only ended
    // engagements, oldest first, and delete their historical pages together.
    fn make_room(&self, region: &str, mut pages: i64, now: i64) -> Step<()> {
        let mut stmt=self.tx.prepare("SELECT id,json_extract(document,'$.StopTime') IS NOT NULL OR json_extract(document,'$.simulatorEnds')<=?,
            json_extract(document,'$.simulatorLeft')+(SELECT count(*) FROM aws_catalog_resources p WHERE p.service=e.service AND p.region=e.region AND p.kind='page' AND p.parent=e.id)
            FROM aws_catalog_resources e WHERE service=? AND region=? AND kind='engagement' ORDER BY seq")?;
        let held = stmt
            .query_map(params![now, CONTACTS, region], |r| {
                Ok((
                    r.get::<_, String>(0)?,
                    r.get::<_, bool>(1)?,
                    r.get::<_, i64>(2)?,
                ))
            })?
            .collect::<rusqlite::Result<Vec<_>>>()?;
        let mut count = held.len();
        for (_, _, n) in &held {
            pages = pages.checked_add(*n).ok_or(Fault::Storage)?;
        }
        for (id, ended, n) in held {
            if count < 200 && pages <= 2000 {
                return Ok(());
            }
            if !ended {
                continue;
            }
            let r = self
                .rows(
                    "service=? AND region=? AND kind='engagement' AND parent='' AND id=?",
                    [CONTACTS, region, &id],
                )?
                .pop()
                .ok_or(Fault::Storage)?;
            self.tx.execute("DELETE FROM aws_catalog_resources WHERE service=? AND region=? AND kind='page' AND parent=?",[CONTACTS,region,&id])?;
            if self.tx.execute("DELETE FROM aws_catalog_resources WHERE service=? AND arn=? AND seq=? AND generation=?",params![CONTACTS,r.arn,r.seq,r.generation])?!=1{return Err(Fault::Storage);}
            count -= 1;
            pages = pages.checked_sub(n).ok_or(Fault::Storage)?;
        }
        if count >= 200 || pages > 2000 {
            return refused(
                "The simulator keeps 200 engagements with 2000 pages per Region, and too few of them have ended; stop one first.",
            );
        }
        Ok(())
    }

    fn settle(&self, region: &str, now: i64) -> Step<()> {
        for mut r in self.rows("service=? AND region=? AND kind='engagement' AND json_extract(document,'$.simulatorDue')<=?",params![CONTACTS,region,now])?{
            let state=serde_json::from_str(text(&r.doc["simulatorProgress"])).map_err(|_|Fault::Storage)?;
            self.run_due(&mut r,state,now)?;
            self.update(CONTACTS,&r)?;
        }
        Ok(())
    }

    fn run_due(&self, r: &mut Resource, mut state: State, now: i64) -> Step<()> {
        let mut due = Vec::new();
        for t in state.tracks.iter_mut().flatten() {
            for page in std::mem::take(&mut t.steps) {
                if page.at <= now {
                    due.push((page, t.contact.clone(), t.stage));
                } else {
                    t.steps.push(page);
                }
            }
        }
        due.sort_by_key(|(page, _, _)| page.at);
        for (page, contact, stage) in due {
            let Some(channel) = self
                .find(CONTACTS, &page.channel)?
                .filter(|c| c.doc["ActivationStatus"] == "ACTIVATED")
            else {
                continue;
            };
            let id = self.id()?;
            let arn = format!(
                "arn:aws:ssm-contacts:{}:000000000000:page/{}/{id}",
                r.region, channel.parent
            );
            let mut bytes = [0; 6];
            self.host.random(&mut bytes).map_err(|_| Fault::Storage)?;
            let code: String = bytes.iter().map(|b| char::from(b'0' + b % 10)).collect();
            let doc = json!({"PageArn":arn,"EngagementArn":r.arn,"ContactArn":contact,"simulatorAt":millis(page.at)?,
                "simulatorChannel":channel.arn,"simulatorStage":stage,"simulatorCode":code,
                "simulatorType":channel.doc["Type"],"simulatorAddress":channel.doc["DeliveryAddress"]});
            let mut row = Resource::child("page", &r.id, id, arn, doc);
            row.region = r.region.clone();
            self.insert(CONTACTS, &row, self.next()?)?;
        }
        state.save(&mut r.doc, now)
    }
}
