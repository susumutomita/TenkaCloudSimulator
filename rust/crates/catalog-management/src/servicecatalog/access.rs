use super::*;
use regex::Regex;
use std::sync::LazyLock;

fn valid(arn: &str, kind: &str) -> bool {
    static FULL: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^arn:aws:iam::[0-9]{12}:(user|role|group)/[!-~]+$").unwrap());
    static PATTERN: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^arn:aws:iam:::(user|role|group)/[!-~]+$").unwrap());
    match kind {
        "IAM" => FULL.is_match(arn),
        "IAM_PATTERN" => PATTERN.is_match(arn),
        _ => false,
    }
}

impl Request<'_> {
    pub(super) fn principals(
        &self,
        tx: &Transaction<'_>,
        op: &str,
        input: &Value,
    ) -> Result<Value> {
        let id = text(input, "PortfolioId")?;
        let list = op == "ListPrincipalsForPortfolio";
        let associate = op == "AssociatePrincipalWithPortfolio";
        let binding = if list {
            None
        } else {
            let arn = text(input, "PrincipalARN")?;
            let kind = if !associate && input.get("PrincipalType").is_none() {
                "IAM"
            } else {
                text(input, "PrincipalType")?
            };
            if !valid(arn, kind) {
                return Err(INVALID);
            }
            Some((arn, kind))
        };
        self.authorize(op, &self.arn("portfolio", id))?;
        let Some((arn, kind)) = binding else {
            let page = Page::new(op, self.region, id, input)?;
            let (portfolio, _, _) = self.portfolio(tx, id)?;
            let mut stmt = tx.prepare(
                "SELECT seq,principal_arn,principal_type FROM aws_sc_principals
              WHERE portfolio=? AND seq>? ORDER BY seq LIMIT ?",
            )?;
            let rows=stmt.query_map(params![portfolio,page.after,page.limit as i64 + 1],|r|{
                Ok((r.get(0)?,json!({"PrincipalARN":r.get::<_,String>(1)?,"PrincipalType":r.get::<_,String>(2)?})))
            })?.collect::<rusqlite::Result<Vec<_>>>()?;
            return Ok(page.output("Principals", rows));
        };
        let (portfolio, _, _) = self.portfolio(tx, id)?;
        if !associate {
            if tx.execute(
                "DELETE FROM aws_sc_principals WHERE portfolio=? AND principal_arn=?",
                [&portfolio, arn],
            )? == 0
            {
                return Err(MISSING);
            }
            return Ok(json!({}));
        }
        let (count, patterns, found): (i64, i64, bool) = tx.query_row(
            "SELECT count(*),count(*) FILTER(WHERE principal_type='IAM_PATTERN'),
             count(*) FILTER(WHERE principal_arn=?) FROM aws_sc_principals WHERE portfolio=?",
            [arn, &portfolio],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )?;
        if !found {
            if count >= 100 || (kind == "IAM_PATTERN" && patterns >= 10) {
                return Err(Error::LimitExceededException);
            }
            one(tx.execute("INSERT INTO aws_sc_principals(portfolio,principal_arn,principal_type) VALUES(?,?,?)",[&portfolio,arn,kind])?)?;
        }
        Ok(json!({}))
    }

    fn matches(&self, arn: &str, kind: &str) -> Result<bool> {
        if !valid(arn, kind) {
            return Err(Error::Internal);
        }
        let names = [
            format!("user/{}", self.principal),
            format!("role/{}", self.principal),
        ];
        if kind == "IAM" {
            let prefix = format!("arn:aws:iam::{}:", self.account);
            return Ok(names
                .iter()
                .any(|n| arn.strip_prefix(&prefix) == Some(n.as_str())));
        }
        // Service Catalog defines '?' as zero or one character, including across paths.
        let resource = arn.strip_prefix("arn:aws:iam:::").ok_or(Error::Internal)?;
        let pattern = regex::escape(resource)
            .replace(r"\*", ".*")
            .replace(r"\?", ".?");
        let re = Regex::new(&format!("^{pattern}$")).map_err(|_| Error::Internal)?;
        Ok(names.iter().any(|n| re.is_match(n)))
    }

    fn paths(&self, tx: &Transaction<'_>, product: &str) -> Result<Vec<(i64, Value)>> {
        let mut stmt=tx.prepare("SELECT a.seq,a.path_id,r.name,r.arn FROM aws_sc_portfolio_products a
          JOIN aws_catalog_resources r ON r.arn=a.portfolio WHERE a.region=? AND a.product=? ORDER BY a.seq")?;
        let mut grants = tx.prepare(
            "SELECT principal_arn,principal_type FROM aws_sc_principals WHERE portfolio=?",
        )?;
        let mut rows = stmt.query([self.region, product])?;
        let mut out = Vec::new();
        while let Some(row) = rows.next()? {
            let mut granted = self.principal == "simulator-admin";
            if !granted {
                let mut bindings = grants.query([row.get::<_, String>(3)?])?;
                while let Some(b) = bindings.next()? {
                    if self.matches(&b.get::<_, String>(0)?, &b.get::<_, String>(1)?)? {
                        granted = true;
                        break;
                    }
                }
            }
            if granted {
                out.push((
                    row.get(0)?,
                    json!({"Id":row.get::<_,String>(1)?,"Name":row.get::<_,String>(2)?}),
                ))
            }
        }
        Ok(out)
    }

    pub(super) fn visible(&self, tx: &Transaction<'_>, op: &str, input: &Value) -> Result<Value> {
        if op == "ListLaunchPaths" {
            let id = text(input, "ProductId")?;
            self.authorize(op, &self.arn("product", id))?;
            let page = Page::new(op, self.region, id, input)?;
            self.by_id(tx, id)?;
            let mut paths = self.paths(tx, id)?;
            paths.retain(|(seq, _)| *seq > page.after);
            for (_, p) in &mut paths {
                p["ConstraintSummaries"] = json!([]);
                p["Tags"] = json!([]);
            }
            return Ok(page.output("LaunchPathSummaries", paths));
        }
        let product = self.resolve(tx, op, input, "Id", "Name")?;
        let paths: Vec<_> = self
            .paths(tx, &product.id)?
            .into_iter()
            .map(|(_, v)| v)
            .collect();
        if paths.is_empty() {
            return Err(MISSING);
        }
        let mut summary = product.detail(self)["ProductViewSummary"].take();
        summary["HasDefaultPath"] = json!(paths.len() == 1);
        let versions: Vec<_> = self
            .versions(tx, &product.id)?
            .iter()
            .filter_map(|v| v.visible())
            .collect();
        Ok(
            json!({"ProductViewSummary":summary,"ProvisioningArtifacts":versions,"Budgets":[],"LaunchPaths":paths}),
        )
    }
}
