//! One caller-owned transaction contains the policy, head and all version rows.
use super::*;
use rusqlite::{OptionalExtension, params};
use serde_json::Number;

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Document {
    pub name: String,
    pub document_version: String,
    pub default_version: &'static str,
    pub latest_version: String,
    pub content: String,
    pub created_date: Number,
    pub hash: String,
}

fn date(value: f64) -> DbResult<Number> {
    if value.fract() == 0.0 && value.abs() < i64::MAX as f64 {
        return Ok(Number::from(value as i64));
    }
    Ok(Number::from_f64(value).ok_or_else(Failure::internal)?)
}
impl Document {
    fn new(
        name: String,
        version: i64,
        latest: i64,
        content: String,
        created: f64,
    ) -> DbResult<Self> {
        Ok(Self {
            name,
            document_version: version.to_string(),
            default_version: "1",
            latest_version: latest.to_string(),
            hash: hash(content.as_bytes()),
            content,
            created_date: date(created)?,
        })
    }
    pub fn identifier(&self) -> Value {
        json!({"Name":self.name,"DocumentVersion":self.document_version,"DocumentType":"Command","DocumentFormat":"JSON",
        "SchemaVersion":"2.2","Owner":ACCOUNT,"PlatformTypes":["Linux"]})
    }
    pub fn description(&self) -> Value {
        let mut result = self.identifier();
        result["DefaultVersion"] = json!(self.default_version);
        result["LatestVersion"] = json!(self.latest_version);
        result["CreatedDate"] = json!(self.created_date);
        result["Hash"] = json!(self.hash);
        result["HashType"] = json!("Sha256");
        result["Status"] = json!("Active");
        result
    }
}

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Version<'a> {
    name: &'a str,
    document_version: String,
    created_date: Number,
    document_format: &'static str,
    is_default_version: bool,
    status: &'static str,
}

impl Store<'_> {
    fn latest(&self) -> rusqlite::Result<Option<i64>> {
        self.db
            .query_row(
                "SELECT latest FROM aws_ssm_documents WHERE region=? AND name=?",
                [self.region, &self.input.name],
                |row| row.get(0),
            )
            .optional()
    }
    pub fn get(&self) -> DbResult<Document> {
        let latest = self.latest()?.ok_or_else(rules::missing)?;
        let version = rules::select(&self.input.document_version, latest)?;
        let name = &self.input.name;
        let (content,date)=self.db.query_row("SELECT content,created FROM aws_ssm_document_versions WHERE region=? AND name=? AND version=?",
            params![self.region,name,version],|row|Ok((row.get(0)?,row.get(1)?))).optional()?.ok_or_else(||rules::version_error("Version does not exist."))?;
        Document::new(name.clone(), version, latest, content, date)
    }
    pub fn save(&self, host: &dyn Host) -> DbResult<Document> {
        let i = self.input;
        let name = &i.name;
        rules::content_length(i.content.len())?;
        strict::definition(i.content.as_bytes())?.validate()?;
        let latest = self.latest()?;
        let version = rules::append(&i.document_version, latest)?;
        if let Some(v) = latest {
            let prior:String=self.db.query_row("SELECT content FROM aws_ssm_document_versions WHERE region=? AND name=? AND version=?",
                params![self.region,name,v],|row|row.get(0))?;
            rules::changed(&prior, &i.content)?;
        }
        let count = self
            .db
            .query_row("SELECT count(*) FROM aws_ssm_documents", [], |row| {
                row.get(0)
            })?;
        let total = self.db.query_row(
            "SELECT COALESCE(sum(length(CAST(content AS BLOB))),0) FROM aws_ssm_document_versions",
            [],
            |row| row.get(0),
        )?;
        rules::capacity(latest.is_none(), count, total, i.content.len())?;
        if latest.is_some() {
            self.db.execute(
                "UPDATE aws_ssm_documents SET latest=? WHERE region=? AND name=?",
                params![version, self.region, name],
            )?;
        } else {
            self.db.execute(
                "INSERT INTO aws_ssm_documents(region,name,latest) VALUES(?,?,?)",
                params![self.region, name, version],
            )?;
        }
        let created = host.unix_millis() as f64 / 1000.0;
        let changed=self.db.execute("INSERT INTO aws_ssm_document_versions(region,name,version,content,created) VALUES(?,?,?,?,?)",
            params![self.region,name,version,i.content,created])?;
        // An ignored write or a trigger changing the head must roll back both rows.
        let persisted:bool=self.db.query_row("SELECT EXISTS(SELECT 1 FROM aws_ssm_documents d JOIN aws_ssm_document_versions v USING(region,name)
            WHERE d.region=?1 AND d.name=?2 AND d.latest=?3 AND v.version=?3 AND v.content=?4)",params![self.region,name,version,i.content],|r|r.get(0))?;
        if changed != 1 || !persisted {
            return Err(Failure::internal().into());
        }
        Document::new(name.clone(), version, version, i.content.clone(), created)
    }
    pub fn delete(&self) -> DbResult<()> {
        let key = [self.region, &self.input.name];
        if self.db.execute(
            "DELETE FROM aws_ssm_documents WHERE region=? AND name=?",
            key,
        )? != 1
        {
            return Err(rules::missing().into());
        }
        let remains: bool = self.db.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_ssm_documents WHERE region=?1 AND name=?2)
            OR EXISTS(SELECT 1 FROM aws_ssm_document_versions WHERE region=?1 AND name=?2)",
            key,
            |row| row.get(0),
        )?;
        if remains {
            return Err(Failure::internal().into());
        }
        Ok(())
    }
    pub fn documents(&self) -> DbResult<Vec<Document>> {
        let mut stmt=self.db.prepare("SELECT d.name,d.latest,v.content,v.created FROM aws_ssm_documents d JOIN aws_ssm_document_versions v USING(region,name)
            WHERE d.region=? AND v.version=1 ORDER BY d.name")?;
        let mut rows = stmt.query([self.region])?;
        let mut docs = Vec::new();
        while let Some(row) = rows.next()? {
            if docs.len() >= rules::LIMIT {
                return Err(Failure::internal().into());
            }
            docs.push(Document::new(
                row.get(0)?,
                1,
                row.get(1)?,
                row.get(2)?,
                row.get(3)?,
            )?);
        }
        Ok(docs)
    }
    pub fn versions(&self) -> DbResult<Vec<Version<'_>>> {
        // This permission never reads the definitions, even for the cursor.
        let mut stmt=self.db.prepare("SELECT d.latest,v.version,v.created FROM aws_ssm_documents d LEFT JOIN aws_ssm_document_versions v USING(region,name)
            WHERE d.region=? AND d.name=? ORDER BY v.version LIMIT ?")?;
        let name = &self.input.name;
        let mut rows = stmt.query(params![self.region, name, rules::VERSION_LIMIT + 1])?;
        let mut items = Vec::new();
        let mut latest = 0;
        while let Some(row) = rows.next()? {
            latest = row.get::<_, i64>(0)?;
            let v: i64 = row.get(1)?;
            if latest > rules::VERSION_LIMIT || v != items.len() as i64 + 1 || v > latest {
                return Err(Failure::internal().into());
            }
            items.push(Version {
                name,
                document_version: v.to_string(),
                created_date: date(row.get(2)?)?,
                document_format: "JSON",
                is_default_version: v == 1,
                status: "Active",
            });
        }
        if items.is_empty() {
            return Err(rules::missing().into());
        }
        if latest != items.len() as i64 {
            return Err(Failure::internal().into());
        }
        Ok(items)
    }
}
