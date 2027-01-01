use super::*;
use std::collections::BTreeSet;
pub(super) struct Product {
    pub id: String,
    view: String,
    name: String,
    document: Document,
    pub tags: Vec<Value>,
    created: i64,
}
const COLUMNS: &str = "id,view_id,name,document,tags,created_ms";
// Preserve the field order of the existing Go SQLite document as well
// as its omission of empty optional values.
#[derive(serde::Serialize, serde::Deserialize, Default)]
#[serde(rename_all = "PascalCase")]
struct Document {
    owner: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    description: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    distributor: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    support_description: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    support_email: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    support_url: String,
}
impl Product {
    fn load(r: &rusqlite::Row<'_>) -> Result<Self> {
        let document = serde_json::from_str(&r.get::<_, String>(3)?)?;
        let tags = serde_json::from_str(&r.get::<_, String>(4)?)?;
        Ok(Self {
            id: r.get(0)?,
            view: r.get(1)?,
            name: r.get(2)?,
            document,
            tags,
            created: r.get(5)?,
        })
    }
    pub fn detail(&self, q: &Request<'_>) -> Value {
        let mut summary = json!(&self.document);
        if let Some(desc) = summary
            .as_object_mut()
            .and_then(|m| m.remove("Description"))
        {
            summary["ShortDescription"] = desc
        }
        summary["ProductId"] = json!(self.id);
        summary["Id"] = json!(self.view);
        summary["Name"] = json!(self.name);
        summary["Type"] = json!(TYPE);
        json!({"ProductViewSummary":summary,"ProductARN":q.arn("product",&self.id),"Status":"AVAILABLE","CreatedTime":timestamp(self.created)})
    }
    fn edit(&mut self, input: &Value, new: bool) -> Result<()> {
        if new || input.get("Name").is_some() {
            self.name = plain(text(input, "Name")?)?.to_owned()
        }
        let d = &mut self.document;
        for (key, field) in [
            ("Owner", &mut d.owner),
            ("Description", &mut d.description),
            ("Distributor", &mut d.distributor),
            ("SupportDescription", &mut d.support_description),
            ("SupportEmail", &mut d.support_email),
            ("SupportUrl", &mut d.support_url),
        ] {
            if (new && key == "Owner") || input.get(key).is_some() {
                *field = plain(text(input, key)?)?.to_owned();
            }
        }
        if let Some(remove) = input.get("RemoveTags") {
            let keys = remove.as_array().ok_or(INVALID)?;
            self.tags.retain(|t| !keys.contains(&t["Key"]));
        }
        let mut seen = BTreeSet::new();
        if let Some(add) = input.get(if new { "Tags" } else { "AddTags" }) {
            for tag in add.as_array().ok_or(INVALID)? {
                let key = text(tag, "Key")?;
                let value = text(tag, "Value")?;
                if key.to_ascii_lowercase().starts_with("aws:") || !seen.insert(key) {
                    return Err(INVALID);
                }
                let next = json!({"Key":key,"Value":value});
                if let Some(old) = self.tags.iter_mut().find(|t| t["Key"] == key) {
                    *old = next
                } else {
                    self.tags.push(next)
                }
            }
        }
        if self.tags.len() > 20 {
            return Err(INVALID);
        }
        Ok(())
    }
}
impl Request<'_> {
    pub(super) fn by_id(&self, tx: &Transaction<'_>, id: &str) -> Result<Product> {
        let mut stmt = tx.prepare(&format!(
            "SELECT {COLUMNS} FROM aws_sc_products WHERE region=? AND id=?"
        ))?;
        let mut rows = stmt.query([self.region, id])?;
        Product::load(rows.next()?.ok_or(MISSING)?)
    }
    pub(super) fn resolve(
        &self,
        tx: &Transaction<'_>,
        op: &str,
        input: &Value,
        id: &str,
        name: &str,
    ) -> Result<Product> {
        match (input.get(id), input.get(name)) {
            (Some(_), None) => {
                let chosen = text(input, id)?;
                self.authorize(op, &self.arn("product", chosen))?;
                self.by_id(tx, chosen)
            }
            (None, Some(_)) => {
                let ids=tx.prepare(
"SELECT id FROM aws_sc_products WHERE region=? AND name=? ORDER BY seq LIMIT
                     2"
)?.query_map([self.region,text(input,name)?],|row|row.get::<_,String>(0))?.collect::<rusqlite::Result<Vec<_>>>()?;
                let selected = match ids.as_slice() {
                    [] => "*",
                    [id] => id,
                    _ => return Err(INVALID),
                };
                self.authorize(op, &self.arn("product", selected))?;
                self.by_id(tx, ids.first().ok_or(MISSING)?)
            }
            _ => Err(INVALID),
        }
    }
    pub(super) fn insert_product(
        &mut self,
        tx: &Transaction<'_>,
        id: &str,
        input: &Value,
    ) -> Result<()> {
        let mut product = Product {
            id: id.into(),
            view: self.id("prodview-")?,
            name: String::new(),
            tags: Vec::new(),
            document: Document::default(),
            created: self.now_ms,
        };
        product.edit(input, true)?;
        let count: i64 = tx.query_row(
            "SELECT count(*) FROM aws_sc_products WHERE region=?",
            [self.region],
            |r| r.get(0),
        )?;
        if count >= 350 {
            return Err(Error::LimitExceededException);
        }
        one(tx.execute(
            "INSERT INTO aws_sc_products(region,id,view_id,name,document,tags,created_ms)
             VALUES(?,?,?,?,?,?,?)",
            params![
                self.region,
                id,
                product.view,
                product.name,
                encode(&product.document)?,
                encode(&product.tags)?,
                self.now_ms
            ],
        )?)
    }
    pub(super) fn product(&self, tx: &Transaction<'_>, op: &str, input: &Value) -> Result<Value> {
        if op == "DescribeProductAsAdmin" {
            let p = self.resolve(tx, op, input, "Id", "Name")?;
            let summaries = self
                .versions(tx, &p.id)?
                .iter()
                .map(|a| a.summary())
                .collect::<Vec<_>>();
            return Ok(
                json!({"ProductViewDetail":p.detail(self),"Tags":p.tags,"ProvisioningArtifactSummaries":summaries,"TagOptions":[],"Budgets":[]}),
            );
        }
        let id = text(input, "Id")?;
        self.authorize(op, &self.arn("product", id))?;
        let mut p = self.by_id(tx, id)?;
        if op == "DeleteProduct" {
            let linked: bool = tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM aws_sc_portfolio_products WHERE region=? AND
                 product=?)",
                [self.region, id],
                |r| r.get(0),
            )?;
            if linked {
                return Err(Error::ResourceInUseException);
            }
            one(tx.execute(
                "DELETE FROM aws_sc_products WHERE region=? AND id=?",
                [self.region, id],
            )?)?;
            return Ok(json!({}));
        }
        p.edit(input, false)?;
        one(tx.execute(
            "UPDATE aws_sc_products SET name=?,document=?,tags=? WHERE region=? AND id=?",
            params![
                p.name,
                encode(&p.document)?,
                encode(&p.tags)?,
                self.region,
                id
            ],
        )?)?;
        Ok(json!({"ProductViewDetail":p.detail(self),"Tags":p.tags}))
    }
    pub(super) fn search(&self, tx: &Transaction<'_>, op: &str, input: &Value) -> Result<Value> {
        if ["Filters", "SortBy", "SortOrder"]
            .iter()
            .any(|k| input.get(k).is_some())
        {
            return Err(INVALID);
        }
        self.authorize(op, "*")?;
        let id = input["PortfolioId"].as_str().unwrap_or_default();
        let page = Page::new(op, self.region, id, input)?;
        let arn = if id.is_empty() {
            String::new()
        } else {
            self.portfolio(tx, id)?.0
        };
        let mut stmt = tx.prepare(&format!(
            "SELECT {COLUMNS},seq FROM aws_sc_products p WHERE region=? AND seq>? AND
             (?='' OR EXISTS(SELECT 1 FROM aws_sc_portfolio_products a WHERE
             a.portfolio=? AND a.product=p.id AND a.region=p.region)) ORDER BY seq LIMIT
             ?"
        ))?;
        let mut rows = stmt.query(params![
            self.region,
            page.after,
            arn,
            arn,
            (page.limit + 1) as i64
        ])?;
        let mut out = Vec::new();
        while let Some(r) = rows.next()? {
            out.push((r.get(6)?, Product::load(r)?.detail(self)))
        }
        Ok(page.output("ProductViewDetails", out))
    }
}
