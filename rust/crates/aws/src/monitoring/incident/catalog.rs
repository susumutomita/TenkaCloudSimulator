//! Catalog rows written alongside the triggering CloudWatch transaction.
use super::*;
use rusqlite::{Params, params};
use std::collections::BTreeMap;

pub(super) fn stamp(nanos: i128) -> Step<String> {
    use time::{OffsetDateTime, format_description::well_known::Rfc3339};
    OffsetDateTime::from_unix_timestamp_nanos(nanos)
        .map_err(|_| Fault::Storage)?
        .format(&Rfc3339)
        .map_err(|_| Fault::Storage)
}

#[derive(Default)]
pub(super) struct Resource {
    pub region: String,
    pub kind: String,
    pub parent: String,
    pub id: String,
    pub name: String,
    pub arn: String,
    pub doc: Value,
    pub tags: BTreeMap<String, String>,
    pub seq: i64,
    pub generation: i64,
}
impl Resource {
    pub fn child(kind: &str, parent: &str, id: String, arn: String, doc: Value) -> Self {
        Self {
            region: GLOBAL.into(),
            kind: kind.into(),
            parent: parent.into(),
            name: id.clone(),
            id,
            arn,
            doc,
            ..Self::default()
        }
    }

    fn encode(&self) -> Step<String> {
        let text = encode(&self.doc);
        if text.len() > 64 << 10 {
            return refused(
                "The resource description exceeds the simulator's 64 KiB metadata limit.",
            );
        }
        Ok(text)
    }
}

fn exactly_one(r: rusqlite::Result<usize>) -> Step<()> {
    match r {
        Ok(1) => Ok(()),
        Err(e) if e.to_string().contains("UNIQUE") => {
            refused("A resource with this identity already exists.")
        }
        _ => Err(Fault::Storage),
    }
}
impl Context<'_, '_> {
    pub fn id(&self) -> Step<String> {
        crate::parameters::audit::uuid(self.host).map_err(|_| Fault::Storage)
    }
    pub fn now(&self) -> Step<String> {
        stamp(self.host.unix_nanos())
    }
    pub fn next(&self) -> Step<i64> {
        let seq: i64 = self.tx.query_row(
            "SELECT next FROM aws_catalog_sequence WHERE id=1",
            [],
            |r| r.get(0),
        )?;
        if self.tx.execute(
            "UPDATE aws_catalog_sequence SET next=? WHERE id=1 AND next=?",
            params![seq.wrapping_add(1), seq],
        )? != 1
        {
            return Err(Fault::Storage);
        }
        Ok(seq)
    }

    pub fn rows(&self, filter: &str, args: impl Params) -> Step<Vec<Resource>> {
        let mut stmt=self.tx.prepare(&format!("SELECT region,kind,parent,id,name,arn,document,tags,seq,generation FROM aws_catalog_resources WHERE {filter} ORDER BY seq"))?;
        let mut rows = stmt.query(args)?;
        let mut resources = Vec::new();
        while let Some(r) = rows.next()? {
            let doc: Value =
                serde_json::from_str(&r.get::<_, String>(6)?).map_err(|_| Fault::Storage)?;
            if !doc.is_object() {
                return Err(Fault::Storage);
            }
            let tags = serde_json::from_str(&r.get::<_, String>(7)?).map_err(|_| Fault::Storage)?;
            resources.push(Resource {
                region: r.get(0)?,
                kind: r.get(1)?,
                parent: r.get(2)?,
                id: r.get(3)?,
                name: r.get(4)?,
                arn: r.get(5)?,
                doc,
                tags,
                seq: r.get(8)?,
                generation: r.get(9)?,
            });
        }
        Ok(resources)
    }
    pub fn find(&self, service: &str, arn: &str) -> Step<Option<Resource>> {
        Ok(self.rows("service=? AND arn=?", [service, arn])?.pop())
    }
    pub fn insert(&self, service: &str, r: &Resource, seq: i64) -> Step<()> {
        exactly_one(self.tx.execute("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES(?,?,?,?,?,?,?,?,?,?,1)",
            params![service,r.region,r.kind,r.parent,r.id,r.name,r.arn,r.encode()?,encode(&r.tags),seq]))
    }
    pub fn update(&self, service: &str, r: &Resource) -> Step<()> {
        exactly_one(self.tx.execute("UPDATE aws_catalog_resources SET document=?,tags=?,generation=generation+1 WHERE service=? AND arn=? AND seq=? AND generation=?",
            params![r.encode()?,encode(&r.tags),service,r.arn,r.seq,r.generation]))
    }
    pub fn within_budget(&self) -> Step<()> {
        let bytes:i64=self.tx.query_row("SELECT (SELECT COALESCE(sum(length(document)+length(tags)),0) FROM aws_catalog_resources) +
        (SELECT COALESCE(sum(length(CAST(description AS BLOB))+200),0) FROM aws_ec2_prefix_list_entries)",[],|r|r.get(0))?;
        if bytes > 32 << 20 {
            return refused("The simulator catalog metadata budget is exhausted.");
        }
        Ok(())
    }

    // Attempts remain visible even when the budget has run out. The oldest
    // rows are retired per parent, independently of other incidents.
    pub fn keep(&self, kind: &str, parent: &str, prefix: &str, doc: Value) -> Step<()> {
        let id = self.id()?;
        let arn = format!("{prefix}{id}");
        self.insert(
            SERVICE,
            &Resource::child(kind, parent, id, arn, doc),
            self.next()?,
        )?;
        self.tx.execute("DELETE FROM aws_catalog_resources WHERE service=?1 AND region=?2 AND kind=?3 AND parent=?4 AND seq NOT IN
         (SELECT seq FROM aws_catalog_resources WHERE service=?1 AND region=?2 AND kind=?3 AND parent=?4 ORDER BY seq DESC LIMIT 100)",[SERVICE,GLOBAL,kind,parent])?;
        Ok(())
    }

    pub fn event(&self, record: &Resource, kind: &str, data: Value) -> Step<()> {
        let count:i64=self.tx.query_row("SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind='timelineEvent' AND parent=?",[SERVICE,GLOBAL,&record.id],|r|r.get(0))?;
        if count >= 1000 {
            return Ok(());
        }
        let id = self.id()?;
        let now = self.now()?;
        let arn = format!("{}/timeline-event/{id}", record.arn);
        let doc = json!({"eventId":id,"incidentRecordArn":record.arn,"eventData":encode(&data),"eventType":kind,
            "eventTime":now,"eventUpdatedTime":now,"eventReferences":[]});
        self.insert(
            SERVICE,
            &Resource::child("timelineEvent", &record.id, id, arn, doc),
            self.next()?,
        )
    }
}
