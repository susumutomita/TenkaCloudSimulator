use super::*;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};
impl Request<'_> {
    pub(super) fn portfolio(&self, tx: &Transaction<'_>, id: &str) -> Result<(String, i64, i64)> {
        tx.query_row(
            "SELECT arn,seq,generation FROM aws_catalog_resources WHERE
             service='servicecatalog' AND kind='portfolio' AND parent='' AND region=? AND
             id=?",
            [self.region, id],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )
        .optional()?
        .ok_or(MISSING)
    }
    pub(super) fn portfolios(
        &mut self,
        tx: &Transaction<'_>,
        op: &str,
        input: &Value,
    ) -> Result<Value> {
        if op == "DeletePortfolio" {
            let id = text(input, "Id")?;
            self.authorize(op, &self.arn("portfolio", id))?;
            let (arn, seq, generation) = self.portfolio(tx, id)?;
            let blocked: bool = tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM aws_sc_portfolio_products WHERE portfolio=?) OR
                 EXISTS(SELECT 1 FROM aws_sc_principals WHERE portfolio=?)",
                [&arn, &arn],
                |r| r.get(0),
            )?;
            if blocked {
                return Err(Error::ResourceInUseException);
            }
            one(tx.execute(
                "DELETE FROM aws_catalog_resources WHERE service='servicecatalog' AND
                 kind='portfolio' AND parent='' AND region=? AND id=? AND arn=? AND seq=? AND
                 generation=?",
                params![self.region, id, arn, seq, generation],
            )?)?;
            return Ok(json!({}));
        }
        let product = text(input, "ProductId")?;
        if op == "ListPortfoliosForProduct" {
            self.authorize(op, &self.arn("product", product))?;
            let page = Page::new(op, self.region, product, input)?;
            self.by_id(tx, product)?;
            let mut stmt = tx.prepare(
                "SELECT a.seq,c.document FROM aws_sc_portfolio_products a JOIN
                 aws_catalog_resources c ON c.arn=a.portfolio AND c.service='servicecatalog'
                 AND c.kind='portfolio' AND c.region=a.region WHERE a.region=? AND
                 a.product=? AND a.seq>? ORDER BY a.seq LIMIT ?",
            )?;
            let mut rows = stmt.query(params![
                self.region,
                product,
                page.after,
                (page.limit + 1) as i64
            ])?;
            let mut result = vec![];
            while let Some(r) = rows.next()? {
                let mut v: Value = serde_json::from_str(&r.get::<_, String>(1)?)?;
                v.as_object_mut().ok_or(Error::Internal)?.retain(|k, _| {
                    matches!(
                        k.as_str(),
                        "Id" | "ARN"
                            | "CreatedTime"
                            | "DisplayName"
                            | "Description"
                            | "ProviderName"
                    )
                });
                if let Some(raw) = v["CreatedTime"].as_str() {
                    let t = OffsetDateTime::parse(raw, &Rfc3339).map_err(|_| Error::Internal)?;
                    v["CreatedTime"] =
                        timestamp(t.unix_timestamp_nanos().div_euclid(1_000_000) as i64)
                }
                result.push((r.get(0)?, v));
            }
            return Ok(page.output("PortfolioDetails", result));
        }
        self.authorize(op, "*")?;
        let (arn, _, _) = self.portfolio(tx, text(input, "PortfolioId")?)?;
        self.by_id(tx, product)?;
        let exists: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_sc_portfolio_products WHERE portfolio=? AND
             product=?)",
            [&arn, product],
            |r| r.get(0),
        )?;
        if op == "DisassociateProductFromPortfolio" {
            if !exists {
                return Err(MISSING);
            }
            one(tx.execute(
                "DELETE FROM aws_sc_portfolio_products WHERE portfolio=? AND product=?",
                [&arn, product],
            )?)?;
        } else if !exists {
            let n: i64 = tx.query_row(
                "SELECT count(*) FROM aws_sc_portfolio_products WHERE portfolio=?",
                [&arn],
                |r| r.get(0),
            )?;
            if n >= 150 {
                return Err(Error::LimitExceededException);
            }
            let path = self.id("lpv3-")?;
            one(tx.execute(
                "INSERT INTO aws_sc_portfolio_products(region,portfolio,product,path_id)
                 VALUES(?,?,?,?)",
                params![self.region, arn, product, path],
            )?)?;
        }
        Ok(json!({}))
    }
}
