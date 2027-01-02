//! Resource and ACL identities must refer to the same region. Stage and
//! balancer associations have distinct cascading deletion behavior.
use super::*;

pub(super) const ASSOCIATIONS: &str = "(SELECT region,resource_arn,acl_id,'API_GATEWAY' AS kind FROM aws_wafv2_associations
    UNION ALL SELECT region,resource_arn,acl_id,'APPLICATION_LOAD_BALANCER' FROM aws_wafv2_balancer_associations)";

pub(crate) struct Resource<'a> {
    pub arn: &'a str,
    pub api: &'a str,
    pub stage: &'a str,
}

impl Resource<'_> {
    pub(crate) fn balancer(&self) -> bool {
        self.api.is_empty()
    }
    fn table(&self) -> &'static str {
        if self.balancer() {
            "aws_wafv2_balancer_associations"
        } else {
            "aws_wafv2_associations"
        }
    }
    pub(crate) fn permits(
        &self,
        change: &str,
        authorize: &mut dyn FnMut(&str, &str) -> bool,
    ) -> bool {
        if !self.balancer() {
            return authorize("apigateway:SetWebACL", self.arn);
        }
        authorize(
            &format!("elasticloadbalancing:{change}WebACLAssociation"),
            self.arn,
        ) || authorize("elasticloadbalancing:SetWebACL", self.arn)
    }
    fn exists(&self, db: &Connection, region: &str) -> Result<()> {
        let n: i64 = if self.balancer() {
            db.query_row(
                "SELECT count(*) FROM aws_elb_load_balancers WHERE region=? AND arn=?",
                [region, self.arn],
                |r| r.get(0),
            )?
        } else {
            db.query_row(
                "SELECT count(*) FROM aws_apigateway_stages WHERE region=? AND api_id=? AND name=?",
                [region, self.api, self.stage],
                |r| r.get(0),
            )?
        };
        if n == 0 {
            return Err(Error(
                "WAFNonexistentItemException",
                "The resource does not exist.".into(),
            ));
        }
        Ok(())
    }
}

pub(crate) fn resource_of<'a>(region: &str, arn: &'a str) -> Result<Resource<'a>> {
    let valid = !region.is_empty()
        && region
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-');
    if valid
        && region.len() <= 32
        && let Some((name, id)) = arn
            .strip_prefix(&format!(
                "arn:aws:elasticloadbalancing:{region}:000000000000:loadbalancer/app/"
            ))
            .and_then(|s| s.split_once('/'))
        && (1..=32).contains(&name.len())
        && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
        && id.len() == 16
        && id
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
    {
        return Ok(Resource {
            arn,
            api: "",
            stage: "",
        });
    }
    if valid
        && let Some((api, stage)) = arn
            .strip_prefix(&format!("arn:aws:apigateway:{region}::/restapis/"))
            .and_then(|s| s.split_once("/stages/"))
        && api.len() == 10
        && api
            .bytes()
            .all(|b| b.is_ascii_digit() || b.is_ascii_lowercase())
        && tenka_sim_rules::apigateway::stage_name(stage)
    {
        return Ok(Resource { arn, api, stage });
    }
    Err(invalid(
        "Only same-region ARNs of an API Gateway REST stage or an Application Load Balancer are supported.",
    ))
}

pub(crate) fn acl_parts<'a>(region: &str, arn: &'a str) -> Result<(&'a str, &'a str)> {
    let prefix = format!("arn:aws:wafv2:{region}:000000000000:regional/webacl/");
    if let Some((name, id)) = arn.strip_prefix(&prefix).and_then(|s| s.split_once('/'))
        && waf::name(name)
        && waf::uuid(id)
    {
        return Ok((id, name));
    }
    Err(invalid("Invalid regional Web ACL ARN."))
}

pub(crate) fn associate(
    tx: &Transaction<'_>,
    region: &str,
    resource: &str,
    arn: &str,
) -> Result<()> {
    let target = resource_of(region, resource)?;
    let (id, name) = acl_parts(region, arn)?;
    get(tx, region, id, name)?;
    target.exists(tx, region)?;
    if target.balancer() {
        tx.execute(
            "INSERT INTO aws_wafv2_balancer_associations(region,resource_arn,acl_id) VALUES(?,?,?)
            ON CONFLICT(region,resource_arn) DO UPDATE SET acl_id=excluded.acl_id",
            [region, resource, id],
        )?;
    } else {
        tx.execute("INSERT INTO aws_wafv2_associations(region,resource_arn,acl_id,api_id,stage_name)
            VALUES(?,?,?,?,?) ON CONFLICT(region,resource_arn) DO UPDATE SET acl_id=excluded.acl_id",[region,resource,id,target.api,target.stage])?;
    }
    Ok(())
}

pub(crate) fn disassociate(tx: &Transaction<'_>, region: &str, resource: &str) -> Result<()> {
    let table = resource_of(region, resource)?.table();
    tx.execute(
        &format!("DELETE FROM {table} WHERE region=? AND resource_arn=?"),
        [region, resource],
    )?;
    Ok(())
}

pub(crate) fn protecting(
    tx: &Transaction<'_>,
    region: &str,
    resource: &str,
) -> Result<Option<(WebAcl, String)>> {
    let table = resource_of(region, resource)?.table();
    let query = format!(
        "SELECT a.id,a.name FROM {table} b JOIN aws_wafv2_acls a
        ON a.region=b.region AND a.id=b.acl_id WHERE b.region=? AND b.resource_arn=?"
    );
    let pair: Option<(String, String)> = tx
        .query_row(&query, [region, resource], |r| Ok((r.get(0)?, r.get(1)?)))
        .optional()?;
    pair.map(|(id, name)| get(tx, region, &id, &name))
        .transpose()
}

fn denied(message: &str) -> Error {
    Error("AccessDeniedException", message.into())
}

/// The ACL used to authorize a change must be the one actually changed.
/// Callers roll back on any error, including a final resource lookup failure.
pub(crate) fn resource_operation(
    tx: &Transaction<'_>,
    region: &str,
    resource: &str,
    remove: bool,
    authorize: &mut dyn FnMut(&str, &str) -> bool,
) -> Result<Option<WebAcl>> {
    let target = resource_of(region, resource)?;
    let acl = protecting(tx, region, resource)?.map(|(acl, _)| acl);
    let arn = acl.as_ref().map_or("*", |a| a.arn.as_str());
    let operation = if remove {
        "wafv2:DisassociateWebACL"
    } else {
        "wafv2:GetWebACLForResource"
    };
    let regional;
    let checked = if !remove && target.balancer() {
        regional = waf::arn(region, "*", "*");
        regional.as_str()
    } else {
        arn
    };
    if !authorize(operation, checked) {
        return Err(denied("WAF action is not allowed."));
    }
    if remove {
        if !target.permits("Delete", authorize) {
            return Err(denied(
                "Changing the Web ACL of the resource is not allowed.",
            ));
        }
        disassociate(tx, region, resource)?;
    } else if target.balancer()
        && !authorize("elasticloadbalancing:GetLoadBalancerWebACL", resource)
    {
        return Err(denied(
            "Reading the Web ACL of the load balancer is not allowed.",
        ));
    } else if (acl.is_some() || !target.balancer()) && !authorize("wafv2:GetWebACL", arn) {
        return Err(denied("Web ACL read is not allowed."));
    }
    target.exists(tx, region)?;
    Ok(acl)
}
pub(crate) fn resources(
    db: &Connection,
    region: &str,
    arn: &str,
    kind: &str,
) -> Result<Vec<String>> {
    let (id, name) = acl_parts(region, arn)?;
    get(db, region, id, name)?;
    let mut query = db.prepare(&format!(
        "SELECT resource_arn FROM {ASSOCIATIONS}
        WHERE region=? AND acl_id=? AND kind=? ORDER BY resource_arn"
    ))?;
    let rows = query.query_map([region, id, kind], |r| r.get(0))?;
    Ok(rows.collect::<rusqlite::Result<_>>()?)
}
