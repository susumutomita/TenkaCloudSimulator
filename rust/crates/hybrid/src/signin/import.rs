//! How the user of a first sign-in gets into the pool. AdminCreateUser would also run a
//! PreSignUp trigger, with a source that Cognito never uses for a federated user. An
//! import runs no trigger, but it takes seconds and accepts a user without a required
//! attribute.
use super::{
    Service, Unfinished,
    binding::Pool,
    import_role,
    pools::{Owner, Pools, PoolsReserved, REGION, code, nullable, part, refuse},
    random,
    users::{Attempt, Attribute, Attributes, Identity, Mark, SHORT, is_replaced},
};
use crate::{clock::Ctx, emulator::OBJECT_LIMIT, failure::EmulatorFailure};
use anyhow::{Context as _, Result, anyhow, bail};
use http::{Method, Request, header::HOST};
use serde::Deserialize;
use serde_json::{Value, json};
use std::{fmt, time::Duration};

/// The attribute that carries a random value from an import to the user that it makes.
/// An import cannot choose the sub, and no answer about its job names it. The attribute
/// gets its own value before the user can sign in.
pub const MARK: &str = "zoneinfo";
const PAUSE: Duration = Duration::from_millis(200);

fn unaccepted() -> anyhow::Error {
    refuse(
        "The user pool did not accept the federated user. Check its required attributes, the provider's attribute mapping and the PreSignUp trigger.",
    )
}

/// The failure of an import whose job may still run.
#[derive(Clone, Debug)]
struct Uncertain {
    job: String,
}

impl fmt::Display for Uncertain {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "the user import {} did not finish", self.job)
    }
}

impl std::error::Error for Uncertain {}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Job {
    job_id: String,
    user_pool_id: String,
    #[serde(deserialize_with = "nullable")]
    pre_signed_url: String,
    #[serde(deserialize_with = "nullable")]
    status: String,
    imported_users: Option<i64>,
    skipped_users: Option<i64>,
    failed_users: Option<i64>,
}

impl Job {
    /// Whether the one user was made, if this describes the final state of the job.
    /// Every end is read here, so that a late one counts as much as one in time.
    fn added(&self, pool: &str, job: &str) -> Option<Result<bool>> {
        let ended = ["Succeeded", "Failed", "Stopped", "Expired"].contains(&self.status.as_str());
        if !ended || self.user_pool_id != pool || self.job_id != job {
            return None;
        }
        let counts = (
            self.imported_users?,
            self.skipped_users?,
            self.failed_users?,
        );
        Some(match counts {
            (1, 0, 0) => Ok(true),
            (0, skipped, _) if skipped != 0 => Err(EmulatorFailure {
                operation: "CreateUserImportJob".into(),
                code: "UsernameExistsException".into(),
                message: "the user pool already has this user".into(),
                status: 400,
            }
            .into()),
            (0, ..) if matches!(self.status.as_str(), "Succeeded" | "Failed") => Ok(false),
            (imported, ..) => Err(anyhow!(
                "the import job ended as {} with {imported} users",
                self.status
            )),
        })
    }
}

/// The refusals that Cognito documents for the start of a job. After any other failure,
/// also one without a name, the job can run.
fn never_started(error: &anyhow::Error) -> bool {
    error.downcast_ref::<PoolsReserved>().is_some()
        || [
            "InvalidParameterException",
            "NotAuthorizedException",
            "PreconditionNotMetException",
            "ResourceNotFoundException",
            "TooManyRequestsException",
        ]
        .contains(&code(error))
}

/// One record of a file with comma-separated values.
fn record<'a>(fields: impl Iterator<Item = &'a String>) -> String {
    let quoted = |field: &String| {
        let plain = !field.contains([',', '"', '\r', '\n'])
            && !field.starts_with(char::is_whitespace)
            && field != "\\.";
        if plain {
            field.clone()
        } else {
            format!("\"{}\"", field.replace('"', "\"\""))
        }
    };
    fields.map(quoted).collect::<Vec<_>>().join(",") + "\n"
}

impl Owner {
    fn import(&self, ctx: &Ctx, pool: &str, file: Vec<u8>) -> Result<bool> {
        let role = import_role::ready(ctx, &self.0)?;
        let create = json!({
            "UserPoolId": pool,
            "JobName": "tenka-first-sign-in",
            "CloudWatchLogsRoleArn": role,
        });
        let job: Job = part(
            self.call(ctx, "CreateUserImportJob", create)?,
            "UserImportJob",
        )?;
        if job.job_id.is_empty() || job.user_pool_id != pool {
            bail!("the AWS Emulator did not name an import job of the user pool");
        }
        self.upload(ctx, &job.pre_signed_url, file)?;
        let named = json!({"UserPoolId": pool, "JobId": job.job_id});
        // A browser that leaves must not make it uncertain whether the job runs.
        match self.call(&Ctx::lasting(SHORT), "StartUserImportJob", named) {
            Err(error) if never_started(&error) => return Err(error),
            Err(_) => {}
            Ok(_) => {
                if let Ok(added) = self.ended(ctx, pool, &job.job_id) {
                    return added;
                }
            }
        }
        // Nobody would wait for the user of a job that goes on.
        self.end_import(&Ctx::lasting(SHORT), pool, &job.job_id)
    }

    /// Stops a job and tells whether it has made its user. A start without an answer can
    /// still arrive, and a job that has not started cannot be stopped. A job starts only
    /// once, so another start settles it.
    fn end_import(&self, ctx: &Ctx, pool: &str, job: &str) -> Result<bool> {
        let named = json!({"UserPoolId": pool, "JobId": job});
        let _ = self.call(ctx, "StartUserImportJob", named.clone()); // Refused if it has started.
        let _ = self.call(ctx, "StopUserImportJob", named); // Refused if it has ended.
        match self.ended(ctx, pool, job) {
            Ok(added) => added,
            // Somebody has deleted the pool and its jobs.
            Err(error) if code(&error) == "ResourceNotFoundException" => Err(error),
            Err(error) => Err(error.context(Uncertain { job: job.into() })),
        }
    }

    /// Waits for the end of a job. The inner result is what the job did.
    fn ended(&self, ctx: &Ctx, pool: &str, job: &str) -> Result<Result<bool>> {
        loop {
            let named = json!({"UserPoolId": pool, "JobId": job});
            let answer = self.call(ctx, "DescribeUserImportJob", named)?;
            let found: Job = part(answer, "UserImportJob")?;
            if let Some(added) = found.added(pool, job) {
                return Ok(added);
            }
            ctx.pause(PAUSE)?;
        }
    }

    /// Stores a file at an address that the emulator has signed.
    fn upload(&self, ctx: &Ctx, address: &str, file: Vec<u8>) -> Result<()> {
        let target = address
            .strip_prefix(&self.0.origin())
            .filter(|target| target.starts_with('/'))
            .context("the AWS Emulator named another host for an import")?;
        let request = Request::builder()
            .method(Method::PUT)
            .uri(target)
            .header(HOST, &self.0.host)
            .header("x-amz-server-side-encryption", "aws:kms") // The address covers it.
            .body(file)?;
        let reply = self.0.send(ctx, request, OBJECT_LIMIT)?;
        if reply.status() != 200 {
            bail!(
                "the AWS Emulator did not store an import (HTTP {})",
                reply.status().as_u16()
            );
        }
        Ok(())
    }
}

impl Service {
    /// Adds the user and returns the proof that a user is this one: the sub in the
    /// answer, or the mark of the import. A user that is there after a lost answer has
    /// neither, and can be somebody else's. They stay, and the next sign-in reports them.
    pub(super) fn create(
        &self,
        ctx: &Ctx,
        pool: &Pool,
        imports: bool,
        attempt: &Attempt,
        who: &Identity,
    ) -> Result<Mark> {
        if !imports {
            return self.create_directly(pool, attempt, &who.attributes);
        }
        let missing = |name: &str| who.attributes.get(name).is_none_or(String::is_empty);
        // The pool itself gives a user the attribute sub.
        let mut schema = pool.schema_attributes.iter();
        if schema.any(|a| a.required && a.name != "sub" && missing(&a.name)) {
            bail!(unaccepted());
        }
        let mark = Mark {
            name: MARK.into(),
            value: random()?,
        };
        let mut row = who.attributes.clone();
        row.insert("cognito:username".into(), attempt.user.clone());
        row.insert("cognito:mfa_enabled".into(), "false".into());
        row.insert(mark.name.clone(), mark.value.clone());
        let file = record(row.keys()) + &record(row.values());
        match self.owner.import(ctx, &pool.id, file.into_bytes()) {
            Ok(true) => Ok(mark),
            Ok(false) => Err(unaccepted()),
            Err(error) => {
                let job = error.downcast_ref::<Uncertain>().map(|u| u.job.clone());
                Err(match job {
                    None => error,
                    job => error.context(Unfinished {
                        attempt: attempt.clone(),
                        mark,
                        job,
                    }),
                })
            }
        }
    }

    fn create_directly(
        &self,
        pool: &Pool,
        attempt: &Attempt,
        attributes: &Attributes,
    ) -> Result<Mark> {
        #[derive(Default, Deserialize)]
        #[serde(default, rename_all = "PascalCase")]
        struct Created {
            attributes: Vec<Attribute>,
        }
        let set = attributes.iter().filter(|(_, value)| !value.is_empty());
        let set: Vec<Value> = set.map(|(n, v)| json!({"Name": n, "Value": v})).collect();
        let create = json!({
            "UserPoolId": pool.id,
            "Username": attempt.user,
            "MessageAction": "SUPPRESS",
            "UserAttributes": set,
        });
        // The proof must not get lost because the browser leaves.
        let answer = match self
            .owner
            .call(&Ctx::lasting(SHORT), "AdminCreateUser", create)
        {
            Err(error) if code(&error) == "InvalidParameterException" => bail!(unaccepted()),
            answer => answer?,
        };
        let created: Created = part(answer, "User")?;
        let sub = created.attributes.into_iter().find(|a| a.name == "sub");
        let sub = sub.context("the user pool did not identify the user that it created")?;
        Ok(Mark {
            name: sub.name,
            value: sub.value,
        })
    }

    /// Removes what an unfinished first sign-in has left.
    pub(super) fn remove(&self, ctx: &Ctx, open: &Unfinished) -> Result<()> {
        if let Some(job) = &open.job {
            // Until the job has ended, the user can still appear.
            let ended = self.owner.end_import(ctx, &open.attempt.pool, job);
            if let Err(error) = ended
                && error.downcast_ref::<Uncertain>().is_some()
            {
                return Err(error);
            }
        }
        match self.discard(ctx, &open.attempt, &open.mark) {
            Err(error) if is_replaced(&error) => Ok(()),
            removed => removed,
        }
    }
}

/// The region of the role and its policies.
pub const ROLE_REGION: &str = REGION;

#[test]
fn a_record_quotes_what_a_reader_would_split() {
    let fields = ["a", "b,c", "d\"e", " f", "", "g\nh"].map(String::from);
    assert_eq!(
        record(fields.iter()),
        "a,\"b,c\",\"d\"\"e\",\" f\",,\"g\nh\"\n"
    );
}
