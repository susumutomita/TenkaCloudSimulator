//! Regional B2BI Profile quotas. Default limits are published even in a
//! build without B2BI. Applied limits come from the bound create operation.
use crate::{
    dispatch::Fields,
    lookup::Lookup,
    raw::{Fault, Raw},
    references::Result,
    store::Row,
    value::Failure,
};
mod page;
mod requests;
const QUOTA: &str = "L-05F6A9EF";
const DEFAULT: i64 = 5;
type Call<'a, 'b, 'c, 'd> = Lookup<'a, 'b, 'c, 'd>;

fn region(q: &Call<'_, '_, '_, '_>) -> bool {
    matches!(
        q.call.region.as_str(),
        "us-east-1" | "us-west-2" | "eu-west-1"
    )
}
fn value(s: &str) -> Raw {
    Raw::String(s.to_owned())
}
fn arn(q: &Call<'_, '_, '_, '_>) -> String {
    format!(
        "arn:aws:servicequotas:{}:{}:b2bi/{QUOTA}",
        q.call.region, q.env.account
    )
}
fn requested_arn(q: &Call<'_, '_, '_, '_>) -> String {
    let quota = &q.call.service.definition().resources[0];
    q.env.arn(
        crate::members::text(quota, "ARN"),
        &Row::default(),
        None,
        q.input,
    )
}
fn matches_quota(q: &Call<'_, '_, '_, '_>) -> bool {
    region(q)
        && q.input.get("ServiceCode") == Some(&value("b2bi"))
        && q.input.get("QuotaCode") == Some(&value(QUOTA))
}
fn available(q: &Call<'_, '_, '_, '_>, limit: i64) -> bool {
    limit > 0 && matches_quota(q)
}
fn missing() -> Failure {
    Fault {
        kind: "notfound".into(),
        message: "The requested service or quota is unavailable in this Region.".into(),
    }
    .into()
}
fn profile(q: &Call<'_, '_, '_, '_>, limit: i64, applied: bool) -> Option<Raw> {
    if applied && limit == 0 {
        return None;
    }
    let mut fields = Fields::from([
        ("ServiceCode".into(), value("b2bi")),
        ("QuotaCode".into(), value(QUOTA)),
        ("QuotaName".into(), value("Profiles")),
        (
            "Value".into(),
            Raw::Number(if applied { limit } else { DEFAULT }.to_string()),
        ),
        ("GlobalQuota".into(), Raw::Bool(false)),
        ("Adjustable".into(), Raw::Bool(true)),
    ]);
    if applied {
        fields.insert("QuotaAppliedAtLevel".into(), value("ACCOUNT"));
        fields.insert("QuotaArn".into(), Raw::String(arn(q)));
    }
    Some(Raw::Object(fields))
}
pub(crate) fn run(q: &mut Call<'_, '_, '_, '_>, limit: i64, key: &[u8; 32]) -> Result<Fields> {
    let name = q.call.name;
    match name {
        "GetServiceQuota" | "GetAWSDefaultServiceQuota" => {
            let applied = name == "GetServiceQuota";
            let resource = if applied {
                requested_arn(q)
            } else {
                "*".into()
            };
            q.auth.authorize(&resource)?;
            if q.input.contains_key("ContextId") {
                return Err(Failure::from(Fault::invalid("The supported quota applies at account level and does not accept a resource context.")).into());
            }
            if !matches_quota(q) {
                return Err(missing().into());
            }
            Ok(Fields::from([(
                "Quota".into(),
                profile(q, limit, applied).ok_or_else(missing)?,
            )]))
        }
        "ListServices" | "ListServiceQuotas" | "ListAWSDefaultServiceQuotas" => {
            q.auth.authorize("*")?;
            if q.input.contains_key("NextToken") {
                return Err(Failure {
                    fault: Fault {
                        kind: "token".into(),
                        message: "The pagination token is not valid for this list.".into(),
                    },
                    code: Some("InvalidPaginationTokenException".into()),
                    fields: Fields::new(),
                }
                .into());
            }
            let mut items = Vec::new();
            if name == "ListServices" {
                if region(q) {
                    items.push(Raw::Object(Fields::from([
                        ("ServiceCode".into(), value("b2bi")),
                        ("ServiceName".into(), value("AWS B2B Data Interchange")),
                    ])));
                }
                return Ok(Fields::from([("Services".into(), Raw::Array(items))]));
            }
            if !region(q) || q.input.get("ServiceCode") != Some(&value("b2bi")) {
                return Err(missing().into());
            }
            if q.input
                .get("QuotaCode")
                .is_none_or(|code| code == &value(QUOTA))
                && q.input.get("QuotaAppliedAtLevel") != Some(&value("RESOURCE"))
            {
                items.extend(profile(q, limit, name == "ListServiceQuotas"));
            }
            Ok(Fields::from([("Quotas".into(), Raw::Array(items))]))
        }
        _ => requests::run(q, limit, key),
    }
}

pub struct History {
    limit: i64,
    key: [u8; 32],
}
impl History {
    pub fn new(index: &crate::route::Index, key: [u8; 32]) -> Self {
        let limit = index
            .services()
            .iter()
            .find(|s| s.definition().model == "b2bi" && crate::table::supported(s, "CreateProfile"))
            .and_then(|s| {
                s.definition()
                    .resources
                    .iter()
                    .find(|r| r["Kind"] == "profile")
            })
            .map_or(0, crate::admit::live_limit);
        Self { limit, key }
    }
    pub(crate) fn serve(&self, q: &mut Call<'_, '_, '_, '_>) -> Result<Fields> {
        run(q, self.limit, &self.key)
    }
}
