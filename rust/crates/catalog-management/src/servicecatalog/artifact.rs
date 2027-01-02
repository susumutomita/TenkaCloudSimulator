use super::*;
use regex::Regex;
use std::sync::LazyLock;
fn version_name(s: &str) -> Result<&str> {
    if s.bytes().any(|b| b.is_ascii_whitespace()) {
        return Err(INVALID);
    }
    plain(s)
}
/// Interpret an S3 locator only as local bucket and key names. No HTTP client.
fn location(url: &str, region: &str) -> Result<(String, String)> {
    static HOST: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^(?:([a-z0-9][a-z0-9.-]{1,61}[a-z0-9])\.)?s3(?:[.-]([a-z]{2}(?:-[a-z]+)+-[0-9]))?\.amazonaws\.com$").unwrap()
    });
    static BUCKET: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$").unwrap());
    let (host, path) = url
        .strip_prefix("https://")
        .and_then(|s| s.split_once('/'))
        .ok_or(INVALID)?;
    let host = host.to_ascii_lowercase();
    let m = HOST.captures(&host).ok_or(INVALID)?;
    if m.get(2).is_some_and(|s| s.as_str() != region)
        || path.contains(['?', '#'])
        || path.chars().any(char::is_control)
    {
        return Err(INVALID);
    }
    for (i, _) in path.match_indices('%') {
        if !path
            .as_bytes()
            .get(i + 1..i + 3)
            .is_some_and(|s| s.iter().all(u8::is_ascii_hexdigit))
        {
            return Err(INVALID);
        }
    }
    let path = percent_encoding::percent_decode_str(path)
        .decode_utf8()
        .map_err(|_| INVALID)?;
    let (bucket, key) = match m.get(1) {
        Some(bucket) => (bucket.as_str(), path.as_ref()),
        None => path.split_once('/').ok_or(INVALID)?,
    };
    if !BUCKET.is_match(bucket) || key.is_empty() {
        return Err(INVALID);
    }
    Ok((bucket.into(), key.into()))
}
pub(super) struct Version {
    id: String,
    name: String,
    description: String,
    url: String,
    active: bool,
    guidance: String,
    created: i64,
}
impl Version {
    pub(super) fn visible(&self) -> Option<Value> {
        self.active.then(|| {
            let mut value = self.summary();
            value["Guidance"] = json!(self.guidance);
            value
        })
    }
    pub fn summary(&self) -> Value {
        let mut v = json!({"Id":self.id,"CreatedTime":timestamp(self.created)});
        if !self.name.is_empty() {
            v["Name"] = json!(self.name)
        }
        if !self.description.is_empty() {
            v["Description"] = json!(self.description)
        }
        v
    }
    fn detail(&self) -> Value {
        let mut v = self.summary();
        v["Type"] = json!(TYPE);
        v["Active"] = json!(self.active);
        v["Guidance"] = json!(self.guidance);
        v
    }
    fn response(&self, verbose: bool) -> Value {
        let mut v = json!({"ProvisioningArtifactDetail":self.detail(),"Status":"AVAILABLE"});
        if verbose {
            v["Info"] = json!({"TemplateUrl":self.url})
        }
        v
    }
}
impl Request<'_> {
    pub(super) fn versions(&self, tx: &Transaction<'_>, product: &str) -> Result<Vec<Version>> {
        let mut stmt = tx.prepare(
            "SELECT id,name,description,template_url,active,guidance,created_ms FROM
             aws_sc_artifacts WHERE region=? AND product=? ORDER BY seq",
        )?;
        Ok(stmt
            .query_map([self.region, product], |r| {
                Ok(Version {
                    id: r.get(0)?,
                    name: r.get(1)?,
                    description: r.get(2)?,
                    url: r.get(3)?,
                    active: r.get(4)?,
                    guidance: r.get(5)?,
                    created: r.get(6)?,
                })
            })?
            .collect::<rusqlite::Result<Vec<_>>>()?)
    }
    pub(super) fn create(
        &mut self,
        tx: &Transaction<'_>,
        op: &str,
        input: &Value,
        invalid: fn(&'static str) -> Error,
    ) -> Result<Value> {
        let new = op == "CreateProduct";
        let data = if new {
            if input["ProductType"] != TYPE {
                return Err(invalid(
                    "Only products of ProductType CLOUD_FORMATION_TEMPLATE are supported.",
                ));
            }
            input.get("ProvisioningArtifactParameters").ok_or_else(|| {
                invalid("ProvisioningArtifactParameters is required for a CLOUD_FORMATION_TEMPLATE product.")
            })?
        } else {
            &input["Parameters"]
        };
        if data.get("Type").is_some_and(|v| v != TYPE) {
            return Err(invalid(
                "Only provisioning artifacts of Type CLOUD_FORMATION_TEMPLATE are supported.",
            ));
        }
        if data["Info"].get("ImportFromPhysicalId").is_some() {
            return Err(invalid(
                "ImportFromPhysicalId is not supported; use LoadTemplateFromURL with a local S3 object.",
            ));
        }
        if data["Info"].as_object().is_none_or(|m| m.len() != 1)
            || data["Info"]["LoadTemplateFromURL"]
                .as_str()
                .is_none_or(str::is_empty)
        {
            return Err(invalid(
                "Info must hold exactly one key, LoadTemplateFromURL.",
            ));
        }
        let name = version_name(data["Name"].as_str().unwrap_or_default())?;
        let description = plain(data["Description"].as_str().unwrap_or_default())?;
        let url = text(&data["Info"], "LoadTemplateFromURL")?;
        let (bucket, key) = location(url, self.region)?;
        let mut product = if new {
            self.id("prod-")?
        } else {
            text(input, "ProductId")?.to_owned()
        };
        self.authorize(op, &self.arn("product", &product))?;
        if !new {
            self.by_id(tx, &product)?;
        }
        let token = text(input, "IdempotencyToken")?;
        let mut fields = input.as_object().ok_or(INVALID)?.clone();
        fields.remove("IdempotencyToken");
        let fp = hash(&encode(&fields)?, 32);
        let saved = tx
            .query_row(
                "SELECT product,artifact,fingerprint FROM aws_sc_tokens WHERE region=? AND
             operation=? AND token=?",
                [self.region, op, token],
                |r| {
                    Ok((
                        r.get::<_, String>(0)?,
                        r.get::<_, String>(1)?,
                        r.get::<_, String>(2)?,
                    ))
                },
            )
            .optional()?;
        let artifact = if let Some((prior, id, fingerprint)) = saved {
            if fp != fingerprint || (!new && product != prior) {
                return Err(invalid(
                    "The idempotency token was used with a different request.",
                ));
            }
            product = prior;
            id
        } else {
            if new {
                self.insert_product(tx, &product, input)?;
            }
            let body = self
                .templates
                .object(tx, self.region, &bucket, &key, 51200)?;
            if body.len() > 51200 {
                return Err(INVALID);
            }
            if data["DisableTemplateValidation"] != true {
                self.templates.validate(&body)?;
            }
            let count: i64 = tx.query_row(
                "SELECT count(*) FROM aws_sc_artifacts WHERE region=? AND product=?",
                [self.region, &product],
                |r| r.get(0),
            )?;
            if count >= 100 {
                return Err(Error::LimitExceededException);
            }
            let id = self.id("pa-")?;
            one(tx.execute(
"INSERT INTO
                 aws_sc_artifacts(region,product,id,name,description,template_url,template,active,guidance,created_ms)
                 VALUES(?,?,?,?,?,?,?,1,'DEFAULT',?)"
,params![self.region,product,id,name,description,url,body,self.now_ms])?)?;
            one(tx.execute(
                "INSERT INTO aws_sc_tokens VALUES(?,?,?,?,?,?)",
                [self.region, op, token, &fp, &product, &id],
            )?)?;
            id
        };
        let version = self
            .versions(tx, &product)?
            .into_iter()
            .find(|a| a.id == artifact)
            .ok_or(MISSING)?;
        if !new {
            return Ok(version.response(true));
        }
        let p = self.by_id(tx, &product)?;
        Ok(
            json!({"ProductViewDetail":p.detail(self),"Tags":p.tags,"ProvisioningArtifactDetail":version.detail()}),
        )
    }
    pub(super) fn artifact(&self, tx: &Transaction<'_>, op: &str, input: &Value) -> Result<Value> {
        if input["IncludeProvisioningArtifactParameters"] == true {
            return Err(INVALID);
        }
        let product = if op == "DescribeProvisioningArtifact" {
            self.resolve(tx, op, input, "ProductId", "ProductName")?.id
        } else {
            let id = text(input, "ProductId")?;
            self.authorize(op, &self.arn("product", id))?;
            self.by_id(tx, id)?.id
        };
        let mut items = self.versions(tx, &product)?;
        if op == "ListProvisioningArtifacts" {
            return Ok(
                json!({"ProvisioningArtifactDetails":items.iter().map(Version::detail).collect::<Vec<_>>()}),
            );
        }
        let last = items.len() <= 1;
        let id = input.get("ProvisioningArtifactId");
        let name = input.get("ProvisioningArtifactName");
        if id.is_some() == name.is_some() || (id.is_none() && op != "DescribeProvisioningArtifact")
        {
            return Err(INVALID);
        }
        let mut matches = items
            .iter_mut()
            .filter(|v| id.is_some_and(|s| s == &v.id) || name.is_some_and(|s| s == &v.name));
        let a = matches.next().ok_or(MISSING)?;
        if matches.next().is_some() {
            return Err(INVALID);
        }
        if op == "DescribeProvisioningArtifact" {
            return Ok(a.response(input["Verbose"] == true));
        }
        if op == "DeleteProvisioningArtifact" {
            if last {
                return Err(INVALID);
            }
            tx.execute(
                "DELETE FROM aws_sc_tokens WHERE region=? AND product=? AND artifact=?",
                [self.region, &product, &a.id],
            )?;
            one(tx.execute(
                "DELETE FROM aws_sc_artifacts WHERE region=? AND product=? AND id=?",
                [self.region, &product, &a.id],
            )?)?;
            return Ok(json!({}));
        }
        if let Some(n) = input["Name"].as_str() {
            a.name = version_name(n)?.into()
        }
        if let Some(d) = input["Description"].as_str() {
            a.description = plain(d)?.into()
        }
        if let Some(active) = input["Active"].as_bool() {
            a.active = active
        }
        if let Some(guidance) = input["Guidance"].as_str() {
            if !matches!(guidance, "DEFAULT" | "DEPRECATED") {
                return Err(INVALID);
            }
            a.guidance = guidance.into()
        }
        one(tx.execute(
            "UPDATE aws_sc_artifacts SET name=?,description=?,active=?,guidance=? WHERE
             region=? AND product=? AND id=?",
            params![
                a.name,
                a.description,
                a.active,
                a.guidance,
                self.region,
                product,
                a.id
            ],
        )?)?;
        Ok(a.response(true))
    }
}
