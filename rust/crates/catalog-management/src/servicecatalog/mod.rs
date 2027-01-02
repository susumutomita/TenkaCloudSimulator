//! Native administration of local products, their versions and portfolio links.
//! The catalog supplies validated model input and trusted per-request context.
//! Generic portfolio CRUD (except guarded deletion) stays in the catalog.
mod access;
mod artifact;
mod history;
mod portfolio;
mod product;
pub(crate) mod serve;
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    InvalidParametersException,
    ResourceNotFoundException,
    AccessDeniedException,
    LimitExceededException,
    ResourceInUseException,
    UnknownOperationException,
    Internal,
    /// A refused template or language, with the reason.
    Refused(String),
}
type Result<T> = std::result::Result<T, Error>;
const INVALID: Error = Error::InvalidParametersException;
const MISSING: Error = Error::ResourceNotFoundException;
const TYPE: &str = "CLOUD_FORMATION_TEMPLATE";
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::Internal
    }
}
impl From<serde_json::Error> for Error {
    fn from(_: serde_json::Error) -> Self {
        Self::Internal
    }
}

/// The adapter must read only from the local bucket in this transaction.
/// Validation uses the existing local template parser, never a stack operation.
pub trait LocalTemplates {
    fn object(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        limit: usize,
    ) -> Result<String>;
    fn validate(&self, body: &str) -> Result<()>;
}
pub struct Request<'a> {
    pub region: &'a str,
    pub account: &'a str,
    /// Selected by the host, never taken from an API argument.
    pub principal: &'a str,
    pub busy: &'a dyn Fn(&str, &str) -> bool,
    pub now_ms: i64,
    pub random: &'a mut dyn FnMut() -> Result<[u8; 13]>,
    pub allowed: &'a dyn Fn(&str, &str) -> bool,
    pub templates: &'a dyn LocalTemplates,
}
fn one(n: usize) -> Result<()> {
    if n == 1 { Ok(()) } else { Err(Error::Internal) }
}
fn text<'a>(v: &'a Value, k: &str) -> Result<&'a str> {
    v[k].as_str().ok_or(INVALID)
}
fn plain(s: &str) -> Result<&str> {
    if s.bytes()
        .any(|b| (b < 32 && !matches!(b, 9 | 10 | 13)) || b == 127)
    {
        return Err(INVALID);
    }
    Ok(s)
}
fn check_text(input: &Value, members: &[&str], invalid: fn(&str) -> Error) -> Result<()> {
    for member in members {
        if let Some(value) = input[*member].as_str() {
            plain(value)
                .map_err(|_| invalid(&format!("{member} contains a control character.")))?;
        }
    }
    Ok(())
}
fn encode(v: &impl serde::Serialize) -> Result<String> {
    Ok(serde_json::to_string(v)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029"))
}
fn hash(s: &str, n: usize) -> String {
    use std::fmt::Write;
    let mut out = String::with_capacity(n * 2);
    for b in &Sha256::digest(s.as_bytes())[..n] {
        write!(out, "{b:02x}").expect("writing to String");
    }
    out
}
fn timestamp(ms: i64) -> Value {
    json!(ms as f64 / 1000.)
}
struct Page {
    prefix: String,
    limit: usize,
    after: i64,
}
impl Page {
    fn new(op: &str, region: &str, scope: &str, input: &Value) -> Result<Self> {
        let prefix = hash(&format!("{op}\0{region}\0{scope}"), 8);
        let limit = match input.get("PageSize").map(Value::as_u64) {
            None | Some(Some(0)) => 20,
            Some(Some(n @ 1..=20)) => n as usize,
            _ => return Err(INVALID),
        };
        let mut after = 0;
        if let Some(s) = input.get("PageToken")
            && s != ""
        {
            let offset = s
                .as_str()
                .and_then(|s| s.strip_prefix(&prefix))
                .ok_or(INVALID)?;
            after = i64::from_str_radix(offset, 16).map_err(|_| INVALID)?;
            if after < 0 || offset != format!("{after:016x}") {
                return Err(INVALID);
            }
        }
        Ok(Self {
            prefix,
            limit,
            after,
        })
    }
    fn output(&self, field: &str, mut rows: Vec<(i64, Value)>) -> Value {
        let mut out = json!({});
        if rows.len() > self.limit {
            rows.truncate(self.limit);
            out["NextPageToken"] = json!(format!("{}{:016x}", self.prefix, rows[self.limit - 1].0));
        }
        out[field] = Value::Array(rows.into_iter().map(|(_, v)| v).collect());
        out
    }
}
impl Request<'_> {
    fn id(&mut self, prefix: &str) -> Result<String> {
        let mut id = prefix.to_owned();
        for byte in (self.random)()? {
            id.push(b"0123456789abcdefghijklmnopqrstuvwxyz"[usize::from(byte) % 36] as char)
        }
        Ok(id)
    }
    fn arn(&self, kind: &str, id: &str) -> String {
        format!(
            "arn:aws:catalog:{}:{}:{kind}/{id}",
            self.region, self.account
        )
    }
    fn authorize(&self, op: &str, resource: &str) -> Result<()> {
        if self.principal.is_empty() || !(self.allowed)(&format!("servicecatalog:{op}"), resource) {
            return Err(Error::AccessDeniedException);
        }
        Ok(())
    }
    /// Everything that it reads and writes is in the transaction of the caller.
    pub fn run(&mut self, tx: &Transaction<'_>, op: &str, input: &Value) -> Result<Value> {
        self.dispatch(tx, op, input, |_| INVALID)
    }

    // The direct storage API returns the error category. The HTTP adapter
    // also needs the reason from the point where the request was refused.
    fn dispatch(
        &mut self,
        tx: &Transaction<'_>,
        op: &str,
        input: &Value,
        invalid: fn(&str) -> Error,
    ) -> Result<Value> {
        if !input.is_object() || input.get("AcceptLanguage").is_some_and(|s| s != "en") {
            return Err(INVALID);
        }
        // Product text and type take precedence over source and artifact errors.
        if op == "CreateProduct" {
            check_text(
                input,
                &[
                    "Name",
                    "Owner",
                    "Description",
                    "Distributor",
                    "SupportDescription",
                    "SupportEmail",
                    "SupportUrl",
                ],
                invalid,
            )?;
            if input["ProductType"] != TYPE {
                return Err(invalid(
                    "Only products of ProductType CLOUD_FORMATION_TEMPLATE are supported.",
                ));
            }
        }
        if input.get("SourceConnection").is_some() || input.get("SourcePortfolioId").is_some() {
            return Err(INVALID);
        }
        match op {
            "AssociatePrincipalWithPortfolio"
            | "DisassociatePrincipalFromPortfolio"
            | "ListPrincipalsForPortfolio" => self.principals(tx, op, input),
            "DescribeProduct" | "ListLaunchPaths" => self.visible(tx, op, input),
            "DescribeProvisionedProduct" | "ScanProvisionedProducts" | "DescribeRecord" => {
                self.history(tx, op, input)
            }
            "CreateProduct" | "CreateProvisioningArtifact" => self.create(tx, op, input, invalid),
            "SearchProductsAsAdmin" => self.search(tx, op, input),
            "DescribeProductAsAdmin" | "UpdateProduct" | "DeleteProduct" => {
                self.product(tx, op, input)
            }
            "ListProvisioningArtifacts"
            | "DescribeProvisioningArtifact"
            | "UpdateProvisioningArtifact"
            | "DeleteProvisioningArtifact" => self.artifact(tx, op, input),
            "DeletePortfolio"
            | "AssociateProductWithPortfolio"
            | "DisassociateProductFromPortfolio"
            | "ListPortfoliosForProduct" => self.portfolios(tx, op, input),
            _ => Err(Error::UnknownOperationException),
        }
    }
}
