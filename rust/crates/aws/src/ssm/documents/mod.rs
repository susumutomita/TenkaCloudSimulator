//! Native SSM document operations. The only effect of a definition is storage.
use crate::parameters::{Principal, wire::encode};
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, NO_PAD},
};
use http::{Request, Response};
use rusqlite::{Connection, TransactionBehavior};
use serde::Serialize;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use tenka_sim_core::{
    Host,
    policy::{ADMINISTRATOR, Decision, Identities},
};
use tenka_sim_rules::{
    aws::ACCOUNT,
    documents::{self as rules, Input, Operation},
    parameters::{self as rules_result, Failure},
};

mod state;
pub(crate) mod strict;

pub fn ssm_capabilities(types: &[&str]) -> Value {
    let documents = [
        "CreateDocument",
        "GetDocument",
        "DescribeDocument",
        "ListDocuments",
        "ListDocumentVersions",
        "UpdateDocument",
        "DeleteDocument",
    ];
    let mut operations = vec![
        "PutParameter",
        "GetParameter",
        "GetParameters",
        "GetParametersByPath",
        "DescribeParameters",
        "DeleteParameter",
        "DeleteParameters",
    ];
    operations.extend(documents);
    let mut caps = json!({
        "types": types, "tier": "Standard", "parameterLimit": 1000,
        "operations": operations,
        "documentManagement": {
            "contentBytes": 65536, "defaultVersion": "1; not editable",
            "definitionOnly": true, "documentFormat": "JSON", "documentLimit": rules::LIMIT,
            "documentType": "Command", "execution": false, "operations": documents,
            "requestBytes": rules::REQUEST_LIMIT, "schemaVersion": "2.2", "storedContentBytes": 8388608,
            "unsupported": [
                "execution of stored document definitions", "inventory", "sessions through document management",
                "YAML", "TEXT", "attachments", "tags", "sharing", "associations",
                "parameters/interpolation", "CloudFormation", "console"
            ],
            "versionsPerDocument": rules::VERSION_LIMIT
        }
    });
    let runtime: serde_json::Map<String, Value> = serde_json::from_str(include_str!(concat!(
        env!("OUT_DIR"),
        "/ssm_standalone.json"
    )))
    .expect("build-validated standalone SSM features");
    caps.as_object_mut().unwrap().extend(runtime);
    caps
}

pub fn owns(target: &str) -> bool {
    Operation::from_target(target).is_some()
}

#[derive(Debug)]
struct Error(Failure);
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self(Failure::internal())
    }
}
impl From<Failure> for Error {
    fn from(f: Failure) -> Self {
        Self(f)
    }
}
type DbResult<T> = Result<T, Error>;

fn hash(data: &[u8]) -> String {
    use std::fmt::Write;
    let mut output = String::with_capacity(64);
    for b in Sha256::digest(data) {
        write!(output, "{b:02x}").unwrap()
    }
    output
}

struct Store<'a> {
    db: &'a Connection,
    region: &'a str,
    principal: &'a str,
    input: &'a Input,
}

impl Store<'_> {
    fn page(
        &self,
        snapshot: &impl Serialize,
        count: usize,
    ) -> DbResult<(std::ops::Range<usize>, Option<String>)> {
        const TOKEN: GeneralPurpose = GeneralPurpose::new(
            &alphabet::URL_SAFE,
            NO_PAD.with_decode_allow_trailing_bits(true),
        );
        let mut current = rules::Cursor {
            region: self.region.into(),
            principal: self.principal.into(),
            fingerprint: hash(encode(snapshot).as_bytes()),
            size: self.input.size(),
            offset: 0,
        };
        let token = &self.input.next_token;
        let prior = if token.is_empty() {
            None
        } else {
            if token.len() > 2048 {
                return Err(rules::bad_token().into());
            }
            let raw = TOKEN
                .decode(token.replace(['\n', '\r'], ""))
                .map_err(|_| rules::bad_token())?;
            Some(strict::cursor(&raw).ok_or_else(rules::bad_token)?)
        };
        let range = current.window(prior, count)?;
        current.offset = range.end;
        let next = (range.end < count).then(|| TOKEN.encode(encode(&current)));
        Ok((range, next))
    }

    fn execute(&self, host: &dyn Host, op: Operation) -> DbResult<String> {
        use Operation::*;
        let output = match op {
            Create | Update => {
                encode(&json!({"DocumentDescription":self.save(host)?.description()}))
            }
            Describe => encode(&json!({"Document":self.get()?.description()})),
            Get => {
                let doc = self.get()?;
                encode(
                    &json!({"Name":doc.name,"Content":doc.content,"DocumentVersion":doc.document_version,
                    "DocumentType":"Command","DocumentFormat":"JSON","Status":"Active","CreatedDate":doc.created_date}),
                )
            }
            Delete => {
                self.delete()?;
                return Ok(String::new());
            }
            List => {
                let docs = self.documents()?;
                let (range, next) = self.page(&docs, docs.len())?;
                let items: Vec<_> = docs[range]
                    .iter()
                    .map(state::Document::identifier)
                    .collect();
                let mut result = json!({"DocumentIdentifiers":items});
                if let Some(token) = next {
                    result["NextToken"] = json!(token)
                }
                encode(&result)
            }
            Versions => {
                // Struct field order is part of the Go cursor fingerprint.
                #[derive(Serialize)]
                #[serde(rename_all = "PascalCase")]
                struct Snapshot<'a> {
                    operation: &'static str,
                    versions: &'a [state::Version<'a>],
                }
                #[derive(Serialize)]
                #[serde(rename_all = "PascalCase")]
                struct Page<'a> {
                    document_versions: &'a [state::Version<'a>],
                    #[serde(skip_serializing_if = "Option::is_none")]
                    next_token: Option<String>,
                }
                let versions = self.versions()?;
                let (range, next_token) = self.page(
                    &Snapshot {
                        operation: "ListDocumentVersions",
                        versions: &versions,
                    },
                    versions.len(),
                )?;
                encode(&Page {
                    document_versions: &versions[range],
                    next_token,
                })
            }
        };
        Ok(output + "\n")
    }
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: Principal<'_>,
    request: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let header = |name: &str| {
        request.headers().get(name).map_or("", |value| {
            std::str::from_utf8(value.as_bytes()).unwrap_or("\u{fffd}")
        })
    };
    let mut decision = None;
    let mut overflow = false;
    let result = (|| -> DbResult<String> {
        if request.method() != "POST"
            || request.uri().path() != "/"
            || request.uri().query().is_some_and(|q| !q.is_empty())
        {
            return Err(Failure::invalid(
                "Use the regional root POST endpoint without query parameters.",
            )
            .into());
        }
        let region = rules_result::region(
            header("x-simulator-region"),
            header("authorization"),
            !header("x-amz-security-token").is_empty(),
        )?;
        let (name, scope) = match principal {
            Principal::Local(name) => (name, None),
            Principal::Live(session, scope) => (session.name(), scope),
            Principal::Role { scope, .. } => (header("x-simulator-principal"), scope),
        };
        if scope.is_some() {
            return Err(Failure::denied("Request outside console session scope.").into());
        }
        let op = Operation::from_target(header("x-amz-target")).ok_or_else(|| {
            Failure::new(
                "UnknownOperationException",
                "Document management is unavailable.",
            )
        })?;
        overflow = request.body().len() > rules::REQUEST_LIMIT;
        let input = strict::input(request.body(), op)?;
        let name = if name.is_empty() { ADMINISTRATOR } else { name };
        let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
        let snapshot;
        let (admin, policy) = match principal {
            Principal::Local(_) => {
                snapshot = Identities::snapshot_in(&tx, name).map_err(|_| Failure::internal())?;
                (name == ADMINISTRATOR, snapshot.policy())
            }
            Principal::Live(session, _) => {
                snapshot = session
                    .snapshot(&tx)
                    .filter(|_| session.expires() > host.unix_millis())
                    .ok_or_else(Failure::internal)?;
                (false, snapshot.policy())
            }
            Principal::Role { policy, .. } => (false, Some(policy)),
        };
        let verdict = op.authorize(region, &input.name, admin, policy.map(|p| &**p));
        decision = Some(verdict);
        if verdict != Decision::Allowed {
            return Err(Failure::denied("Document operation denied.").into());
        }
        let body = Store {
            db: &tx,
            region,
            principal: name,
            input: &input,
        }
        .execute(host, op)?;
        tx.commit()?;
        Ok(body)
    })();
    let (status, body) = match result {
        Ok(body) => (200, body),
        Err(Error(f)) => (
            match f.code {
                "AccessDeniedException" => 403,
                "UnknownOperationException" => 501,
                "InternalServerError" => 500,
                _ => 400,
            },
            encode(&json!({"__type":f.code,"message":f.message})) + "\n",
        ),
    };
    let mut builder = Response::builder()
        .status(status)
        .header("Content-Type", "application/x-amz-json-1.1");
    if let Some(d) = decision {
        builder = builder.header("X-Simulator-IAM-Decision", d.as_str())
    }
    if overflow && request.version() == http::Version::HTTP_11 {
        builder = builder.header("connection", "close")
    }
    builder
        .body(body.into_bytes())
        .expect("constant document headers")
}

#[cfg(test)]
mod tests;
