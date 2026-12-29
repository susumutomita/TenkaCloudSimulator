//! SSM Parameter Store adapter for the local AWS gateway.
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, NO_PAD},
};
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, TransactionBehavior, params};
use serde::Serialize;
use serde_json::json;
use tenka_sim_core::{
    Host,
    policy::{ADMINISTRATOR, Decision, Policy},
};
use tenka_sim_rules::{
    aws::ACCOUNT,
    handoff::Scope,
    parameters::{self as rules, Access, Failure, Operation},
};
use wire::{Input, Output, Parameter};

pub(crate) mod audit;
mod secure;
pub(crate) mod wire;
pub use secure::check_key;

pub enum Principal<'a> {
    Local(&'a str),
    Live(&'a crate::sdk::Session, Option<&'a Scope>),
    Role {
        policy: &'a Policy,
        user_id: &'a str,
        scope: Option<&'a Scope>,
    },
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
type Result<T> = rules::Result<T>;
type DbResult<T> = std::result::Result<T, Error>;

fn header<'a>(req: &'a Request<Vec<u8>>, name: &str) -> &'a str {
    req.headers().get(name).map_or("", |v| {
        std::str::from_utf8(v.as_bytes()).unwrap_or("\u{fffd}")
    })
}
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    key: Option<&[u8; 32]>,
    principal: Principal<'_>,
    req: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let mut read_overflow = false;
    let mut decision = None;
    let mut id = None;
    let result = (|| {
        if req.method() != "POST"
            || req.uri().path() != "/"
            || req.uri().query().is_some_and(|q| !q.is_empty())
        {
            return Err(Failure::invalid(
                "Use the regional root POST endpoint without query parameters.",
            ));
        }
        let region = rules::region(
            header(req, "x-simulator-region"),
            header(req, "authorization"),
            !header(req, "x-amz-security-token").is_empty(),
        )?;
        let action = header(req, "x-amz-target")
            .strip_prefix("AmazonSSM.")
            .unwrap_or_default();
        let op = Operation::parse(action)?;
        read_overflow = req.body().len() > 48 << 10;
        let input = Input::parse(op, req.body())?;
        let (name, scope) = match principal {
            Principal::Local(n) => (n, None),
            Principal::Live(session, scope) => (session.name(), scope),
            Principal::Role { scope, .. } => (header(req, "x-simulator-principal"), scope),
        };
        let name = if name.is_empty() { ADMINISTRATOR } else { name };
        let mut known = false;
        let mut run = || -> DbResult<Output> {
            let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
            if op == Operation::Put {
                known = exists(&tx, region, &input.name)?
            }
            op.check(region, &input.name, scope)?;
            let stored;
            let current;
            let access = match principal {
                Principal::Live(session, _) => {
                    current = session
                        .snapshot(&tx)
                        .filter(|_| session.expires() > host.unix_millis())
                        .ok_or_else(Failure::internal)?;
                    Access {
                        admin: false,
                        policy: current.policy().map(|p| &**p),
                        user_id: session.user_id(),
                    }
                }
                Principal::Role {
                    policy, user_id, ..
                } => Access {
                    admin: false,
                    policy: Some(policy),
                    user_id,
                },
                Principal::Local(_) => {
                    let admin = name == ADMINISTRATOR;
                    stored = if admin {
                        None
                    } else {
                        let doc = tx
                            .query_row(
                                "SELECT document FROM identity_policies WHERE name=?",
                                [name],
                                |row| row.get::<_, String>(0),
                            )
                            .optional()?;
                        doc.map(|d| Policy::parse_role(d.as_bytes()))
                            .transpose()
                            .map_err(|_| Failure::internal())?
                    };
                    Access {
                        admin,
                        policy: stored.as_deref(),
                        user_id: "",
                    }
                }
            };
            let result = Call {
                db: &tx,
                host,
                key,
                region,
                action,
                op,
                input: &input,
                access,
                decision: &mut decision,
            }
            .execute()?;
            tx.commit()?;
            Ok(result)
        };
        let result = run().map_err(|e| e.0);
        if op == Operation::Put
            && !result
                .as_ref()
                .is_err_and(|e| e.code == "InternalServerError")
        {
            id = audit::Event {
                request: req,
                region,
                principal: name,
                input: &input,
                known: known || result.is_ok(),
                error: result.as_ref().err().map(|e| e.code),
            }
            .record(db, host);
        }
        result
    })();
    let mut response = wire::response(result, decision, id);
    if read_overflow && req.version() == http::Version::HTTP_11 {
        response.headers_mut().insert(
            http::header::CONNECTION,
            http::HeaderValue::from_static("close"),
        );
    }
    response
}

fn exists(db: &Connection, region: &str, name: &str) -> rusqlite::Result<bool> {
    db.prepare("SELECT 1 FROM aws_ssm_parameters WHERE region=? AND name=?")?
        .exists([region, name])
}

struct Call<'a> {
    db: &'a Connection,
    host: &'a dyn Host,
    key: Option<&'a [u8; 32]>,
    region: &'a str,
    action: &'a str,
    op: Operation,
    input: &'a Input,
    access: Access<'a>,
    decision: &'a mut Option<Decision>,
}
impl Call<'_> {
    fn authorize(&mut self, name: &str) -> Result<()> {
        let resource = self.op.resource(self.region, name, &self.input.path);
        let decision = self.access.authorize(self.op, self.action, &resource);
        *self.decision = Some(decision);
        if decision != Decision::Allowed {
            return Err(Failure::denied(format!(
                "IAM evaluation: {}",
                decision.as_str()
            )));
        }
        Ok(())
    }
    fn key_allowed(&mut self, encrypt: bool) -> Result<()> {
        if !self.access.key_allowed(self.region, encrypt) {
            *self.decision = Some(Decision::ExplicitDeny);
            return Err(Failure::denied("Access to the default SSM key is denied."));
        }
        Ok(())
    }
    fn reveal(&mut self, p: &mut Parameter) -> Result<()> {
        if self.input.with_decryption && p.kind == "SecureString" {
            self.key_allowed(false)?;
            p.value = secure::open(self.key, self.region, &p.name, p.version, &p.value)
                .ok_or_else(Failure::internal)?;
        }
        Ok(())
    }
    fn execute(&mut self) -> DbResult<Output> {
        use Operation::*;
        let input = self.input;
        if matches!(self.op, Many | Batch) {
            rules::count(&input.names)?;
            for name in &input.names {
                if !rules::valid(name) {
                    return Err(Failure::invalid("Invalid parameter name.").into());
                }
                self.authorize(name)?;
            }
        } else {
            self.authorize(&input.name)?
        }
        match self.op {
            Put => self.put(),
            Get => {
                let mut parameter = self.get(&input.name)?.ok_or_else(Failure::missing)?;
                self.reveal(&mut parameter)?;
                Ok(Output::Get { parameter })
            }
            Many => {
                let mut parameters = Vec::new();
                let mut invalid_parameters = Vec::new();
                for name in &input.names {
                    if let Some(mut p) = self.get(name)? {
                        self.reveal(&mut p)?;
                        parameters.push(p);
                    } else {
                        invalid_parameters.push(name.clone())
                    }
                }
                Ok(Output::Many {
                    parameters,
                    invalid_parameters,
                })
            }
            Delete => {
                if self.delete(&input.name)? == 0 {
                    return Err(Failure::missing().into());
                }
                Ok(Output::Delete {})
            }
            Batch => self.batch(),
            Path | Describe => self.list(),
        }
    }
    fn get(&self, name: &str) -> rusqlite::Result<Option<Parameter>> {
        self.db.query_row("SELECT name,type,value,description,version,modified FROM aws_ssm_parameters WHERE region=? AND name=?",[self.region,name],|row|self.row(row)).optional()
    }
    fn row(&self, row: &rusqlite::Row<'_>) -> rusqlite::Result<Parameter> {
        let name: String = row.get(0)?;
        let date: f64 = row.get(5)?;
        let last_modified_date = if date.fract() == 0.0 && date.abs() < i64::MAX as f64 {
            serde_json::Number::from(date as i64)
        } else {
            serde_json::Number::from_f64(date).ok_or(rusqlite::Error::InvalidQuery)?
        };
        Ok(Parameter {
            arn: rules::arn(self.region, &name),
            name,
            kind: row.get(1)?,
            value: row.get(2)?,
            description: row.get(3)?,
            version: row.get(4)?,
            last_modified_date,
            data_type: "text",
        })
    }
    fn put(&mut self) -> DbResult<Output> {
        let i = self.input;
        let prior = self.get(&i.name)?;
        let kind = rules::put_kind(
            self.region,
            &i.kind,
            i.overwrite,
            prior.as_ref().map(|p| p.kind.as_str()),
            self.key.is_some(),
            i.key_id.as_deref(),
        )?;
        if kind == "SecureString" {
            self.key_allowed(true)?
        }
        rules::validate_value(
            kind,
            &i.tier,
            &i.data_type,
            &i.value,
            i.description.as_deref().unwrap_or_default(),
        )?;
        let total = if prior.is_none() {
            self.db
                .query_row("SELECT count(*) FROM aws_ssm_parameters", [], |r| r.get(0))?
        } else {
            0
        };
        let version = rules::version(
            prior.as_ref().map(|p| (p.kind.as_str(), p.version)),
            i.overwrite,
            kind,
            total,
        )?;
        let modified = self.host.unix_millis() as f64 / 1000.0;
        let stored;
        let value = if kind == "SecureString" {
            stored = secure::seal(self.host, self.key, self.region, &i.name, version, &i.value)?;
            &stored
        } else {
            &i.value
        };
        self.db.execute("INSERT INTO aws_ssm_parameters VALUES(?1,?2,?3,?4,COALESCE(?5,''),?6,?7)
            ON CONFLICT(region,name) DO UPDATE SET type=excluded.type,value=excluded.value,
            description=COALESCE(?5,aws_ssm_parameters.description),version=excluded.version,modified=excluded.modified",
            params![self.region,i.name,kind,value,i.description,version,modified])?;
        Ok(Output::Put {
            tier: "Standard",
            version,
        })
    }
    fn delete(&self, name: &str) -> rusqlite::Result<usize> {
        self.db.execute(
            "DELETE FROM aws_ssm_parameters WHERE region=? AND name=?",
            [self.region, name],
        )
    }
    fn batch(&self) -> DbResult<Output> {
        let mut deleted_parameters = Vec::new();
        let mut invalid_parameters = Vec::new();
        for name in &self.input.names {
            if exists(self.db, self.region, name)? {
                deleted_parameters.push(name.clone())
            } else {
                invalid_parameters.push(name.clone())
            }
        }
        for name in &deleted_parameters {
            if self.delete(name)? != 1 {
                return Err(Failure::internal().into());
            }
        }
        for name in &deleted_parameters {
            if exists(self.db, self.region, name)? {
                return Err(Failure::internal().into());
            }
        }
        Ok(Output::Batch {
            deleted_parameters,
            invalid_parameters,
        })
    }
    fn list(&mut self) -> DbResult<Output> {
        const TOKEN: GeneralPurpose = GeneralPurpose::new(
            &alphabet::URL_SAFE,
            NO_PAD.with_decode_allow_trailing_bits(true),
        );
        let i = self.input;
        let page = rules::Listing::new(self.region, self.op, &i.path, i.recursive, i.max_results)?;
        let decoded;
        let cursor = if i.next_token.is_empty() {
            &[][..]
        } else {
            decoded = TOKEN
                .decode(i.next_token.replace(['\r', '\n'], ""))
                .map_err(|_| Failure::invalid(rules::TOKEN))?;
            decoded
                .strip_prefix(page.prefix.as_bytes())
                .ok_or_else(|| Failure::invalid(rules::TOKEN))?
        };
        let mut stmt=self.db.prepare("SELECT name,type,value,description,version,modified FROM aws_ssm_parameters WHERE region=? ORDER BY name")?;
        let mut parameters = Vec::new();
        for item in stmt.query_map([self.region], |row| self.row(row))? {
            let p = item?;
            if page.matches(&p.name, cursor) {
                parameters.push(p)
            }
        }
        let mut next_token = String::new();
        if parameters.len() > page.limit {
            parameters.truncate(page.limit);
            next_token = TOKEN.encode(format!(
                "{}{}",
                page.prefix,
                parameters[page.limit - 1].name
            ));
        }
        if self.op == Operation::Describe {
            Ok(Output::Describe {
                next_token,
                parameters: parameters.into_iter().map(Parameter::metadata).collect(),
            })
        } else {
            for p in &mut parameters {
                self.reveal(p)?
            }
            Ok(Output::Page {
                next_token,
                parameters,
            })
        }
    }
}

#[cfg(test)]
mod tests;
