//! Service Quotas after catalog model validation. Published defaults remain
//! available without an active profile binding. Requests never change limits.
use rusqlite::{Connection, Transaction};
use serde_json::{Map, Value, json};
#[path = "quota/page.rs"]
mod page;
#[path = "quota/requests.rs"]
mod requests;
const QUOTA: &str = "L-05F6A9EF";
const DEFAULT: i64 = 5;
type Fields = Map<String, Value>;
type Result<T> = std::result::Result<T, Error>;

#[derive(Debug, PartialEq)]
pub enum Error {
    Denied,
    Storage,
    Unsupported,
    Interrupted,
    Modeled(&'static str, &'static str),
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::Storage
    }
}
fn missing(message: &'static str) -> Error {
    Error::Modeled("NoSuchResourceException", message)
}
fn invalid(message: &'static str) -> Error {
    Error::Modeled("IllegalArgumentException", message)
}
fn token_error(message: &'static str) -> Error {
    Error::Modeled("InvalidPaginationTokenException", message)
}

/// The caller binds authorization and both mutation checks to the same
/// authenticated request. A refused commit must drop the transaction.
pub trait Host {
    fn authorize(&mut self, action: &str, resource: &str) -> Result<()>;
    fn begin<'a>(&mut self, db: &'a mut Connection) -> Result<Transaction<'a>>;
    fn request_id(&mut self) -> Result<String>;
    fn commit(&mut self, tx: Transaction<'_>) -> Result<()>;
}

pub struct History<'a> {
    pub region: &'a str,
    pub account: &'a str,
    pub principal: &'a str,
    pub now_ms: i64,
    /// Effective CreateProfile capacity from the service index, zero if absent.
    pub limit: i64,
    /// Random per-process key supplied by the catalog, never persisted.
    pub key: &'a [u8; 32],
}

impl History<'_> {
    fn arn(&self, service: &str, code: &str) -> String {
        format!(
            "arn:aws:servicequotas:{}:{}:{service}/{code}",
            self.region, self.account
        )
    }
    fn profile(&self, applied: bool) -> Option<Value> {
        if applied && self.limit == 0 {
            return None;
        }
        let mut fields = json!({
            "ServiceCode": "b2bi", "QuotaCode": QUOTA, "QuotaName": "Profiles",
            "Value": if applied { self.limit } else { DEFAULT },
            "GlobalQuota": false, "Adjustable": true
        });
        if applied {
            fields["QuotaAppliedAtLevel"] = "ACCOUNT".into();
            fields["QuotaArn"] = self.arn("b2bi", QUOTA).into();
        }
        Some(fields)
    }
    pub fn serve(
        &self,
        db: &mut Connection,
        host: &mut impl Host,
        name: &str,
        input: &Value,
    ) -> Result<Value> {
        let input = input.as_object().ok_or(Error::Storage)?;
        if self.limit < 0 {
            return Err(Error::Storage);
        }
        for (field, msg) in [
            ("MaxResults", "MaxResults must be a JSON number."),
            ("DesiredValue", "DesiredValue must be a JSON number."),
        ] {
            if input.get(field).is_some_and(|v| !v.is_number()) {
                return Err(invalid(msg));
            }
        }
        let service = input.get("ServiceCode").and_then(Value::as_str);
        let code = input.get("QuotaCode").and_then(Value::as_str);
        let resource = match name {
            "GetServiceQuota"
            | "RequestServiceQuotaIncrease"
            | "ListRequestedServiceQuotaChangeHistoryByQuota" => {
                self.arn(service.ok_or(Error::Storage)?, code.ok_or(Error::Storage)?)
            }
            "GetAWSDefaultServiceQuota"
            | "ListServices"
            | "ListServiceQuotas"
            | "ListAWSDefaultServiceQuotas"
            | "ListRequestedServiceQuotaChangeHistory"
            | "GetRequestedServiceQuotaChange" => "*".into(),
            _ => return Err(Error::Unsupported),
        };
        host.authorize(&format!("servicequotas:{name}"), &resource)?;
        let region = matches!(self.region, "us-east-1" | "us-west-2" | "eu-west-1");
        let supported = region && service == Some("b2bi");
        let exact = supported && code == Some(QUOTA);
        let unavailable =
            || missing("The requested service or quota is unavailable in this Region.");
        match name {
            "GetServiceQuota" | "GetAWSDefaultServiceQuota" => {
                if input.contains_key("ContextId") {
                    return Err(invalid(
                        "The supported quota applies at account level and does not accept a resource context.",
                    ));
                }
                if !exact {
                    return Err(unavailable());
                }
                Ok(json!({"Quota":self.profile(name=="GetServiceQuota").ok_or_else(unavailable)?}))
            }
            "ListServices" | "ListServiceQuotas" | "ListAWSDefaultServiceQuotas" => {
                if input.contains_key("NextToken") {
                    return Err(token_error(
                        "The pagination token is not valid for this list.",
                    ));
                }
                if name == "ListServices" {
                    return Ok(if region {
                        json!({"Services":[{"ServiceCode":"b2bi","ServiceName":"AWS B2B Data Interchange"}]})
                    } else {
                        json!({"Services":[]})
                    });
                }
                if !supported {
                    return Err(unavailable());
                }
                let mut items = Vec::new();
                if code.is_none_or(|v| v == QUOTA)
                    && input.get("QuotaAppliedAtLevel").and_then(Value::as_str) != Some("RESOURCE")
                {
                    items.extend(self.profile(name == "ListServiceQuotas"));
                }
                Ok(json!({"Quotas":items}))
            }
            _ => {
                if matches!(
                    name,
                    "RequestServiceQuotaIncrease" | "ListRequestedServiceQuotaChangeHistoryByQuota"
                ) && (!exact || self.limit == 0)
                {
                    return Err(missing(
                        "The requested quota is unavailable in this Region.",
                    ));
                }
                self.requests(db, host, name, input)
            }
        }
    }
}
