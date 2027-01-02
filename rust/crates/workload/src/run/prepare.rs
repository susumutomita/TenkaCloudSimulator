//! What a build needs before its first command: the source, the buildspec and
//! the environment.
use super::{
    Host, Run,
    script::{self, DIRECTORY, SOURCE},
    source::{self, Reference},
};
use crate::{
    agent::{File, frame::Environment},
    failure::{Failure, Result},
};
use serde_json::{Map, Value};
use std::collections::BTreeMap;
use tenka_sim_catalog_compute::codebuild::container::{
    settle::{Variable, initiator},
    spec,
};
use tenka_sim_rules::aws::codebuild::{quoted, source::spec_file};

/// A reference `<secret-id>:<json-key>:<version-stage>:<version-id>`.
#[derive(Debug, PartialEq)]
struct Secret {
    id: String,
    /// Key, stage and version. Each one can be empty.
    options: [String; 3],
}

fn secret(reference: &str) -> Option<Secret> {
    let parts: Vec<&str> = reference.split(':').collect();
    let id = if parts[0] == "arn" { 7 } else { 1 };
    if parts.len() < id || parts.len() > id + 3 || parts[0].is_empty() {
        return None;
    }
    let option = |i: usize| {
        parts
            .get(id + i)
            .map(ToString::to_string)
            .unwrap_or_default()
    };
    Some(Secret {
        id: parts[..id].join(":"),
        options: [option(0), option(1), option(2)],
    })
}

/// The value of one member of a secret that is a JSON document.
fn member(text: &str, key: &str) -> Option<String> {
    let fields = serde_json::from_str::<Map<String, Value>>(text).ok()?;
    match fields.get(key)? {
        Value::Null => None,
        Value::String(text) => Some(text.clone()),
        value => Some(value.to_string()),
    }
}

fn join(directory: &str, path: &str) -> String {
    format!("{directory}/{path}")
}

impl<H: Host> Run<H> {
    /// Download the source, read its buildspec, resolve the variables and give
    /// the shell its first environment.
    pub(super) async fn prepare(&mut self) -> Result<()> {
        let directory = |path: &str| File {
            path: path.into(),
            mode: 0o755,
            directory: true,
            ..File::default()
        };
        let mut files = vec![directory(SOURCE), directory(DIRECTORY)];
        if let Some((bucket, key)) = self.job.source.clone() {
            let data = self.host.object(&bucket, &key).await?;
            let reference = self.job.pipeline.as_ref().and(source::reference(&data));
            let (source, text) = match reference {
                Some(reference) => self.clone_repository(reference).await?,
                None => {
                    let buildspec = self.job.buildspec.clone();
                    tokio::task::spawn_blocking(move || source::unpack(&data, &buildspec))
                        .await
                        .map_err(|e| e.to_string())??
                }
            };
            let spec = spec::parse(&text);
            self.job.spec = Some(spec.map_err(|e| Failure::coded("YAML_FILE_ERROR", e))?);
            files.extend(source);
        }
        let links: String = files
            .iter()
            .filter(|file| !file.link.is_empty())
            .map(|file| format!("ln -s -- {} {}\n", quoted(&file.link), quoted(&file.path)))
            .collect();
        files.retain(|file| file.link.is_empty());
        self.host.place(&files).await?;
        if !links.is_empty() {
            let made = self.host.run("/bin/sh", &format!("set -e\n{links}")).await;
            if !made.is_ok_and(|(code, _)| code == 0) {
                return Err(Failure::client(
                    "the symbolic links of the source cannot be made",
                ));
            }
        }
        let env = self.variables().await?;
        let spec = self.spec()?;
        for notice in self.job.notices.iter().chain(&spec.notices) {
            self.log(notice).await;
        }
        let code = self
            .host
            .share(&spec.shell, &script::start(), Some(&env))
            .await?;
        if code != 0 {
            return Err(Failure::client(format!(
                "the shell {} of the image {} does not work",
                spec.shell, self.job.image
            )));
        }
        Ok(())
    }

    /// Read the repository of a reference as the service role of the build.
    async fn clone_repository(&self, reference: Reference) -> Result<(Vec<File>, String)> {
        let Some(repositories) = self.repositories.clone() else {
            return Err("the simulator was started without --code-connection".into());
        };
        let Reference {
            connection,
            repository,
            commit,
        } = reference;
        let older = "codestar-connections:UseConnection";
        let actions = if connection.starts_with("arn:aws:codestar-connections:") {
            vec![older]
        } else {
            vec!["codeconnections:UseConnection", older]
        };
        let mut refusal = Ok(());
        for action in actions {
            refusal = self.host.allows(action, &connection).await;
            if refusal.is_ok() {
                break;
            }
        }
        refusal?;
        let name = self.ledger.connection(&connection).await?;
        let clone = move || repositories.clone_at(&name, &repository, &commit);
        let mut files = tokio::task::spawn_blocking(clone)
            .await
            .map_err(|e| e.to_string())??;
        let mut spec = self.job.buildspec.clone();
        if let Some(name) = spec_file(&spec) {
            let file = files
                .iter()
                .find(|f| f.path == name && !f.directory && f.link.is_empty());
            let Some(file) = file else {
                return Err(Failure::coded(
                    "YAML_FILE_ERROR",
                    format!("the source has no buildspec {name}"),
                ));
            };
            spec = String::from_utf8_lossy(&file.data).into_owned();
        }
        for file in &mut files {
            file.path = join(SOURCE, &file.path);
        }
        Ok((files, spec))
    }

    /// Join the environment in the documented order of precedence: the
    /// request, then the project, then the buildspec.
    async fn variables(&self) -> Result<Environment> {
        let (spec, job, build) = (self.spec()?, &self.job, &self.build);
        let mut effective: BTreeMap<&str, (&str, &str)> = BTreeMap::new();
        for (kind, values) in [
            ("PLAINTEXT", &spec.variables),
            ("PARAMETER_STORE", &spec.parameters),
            ("SECRETS_MANAGER", &spec.secrets),
        ] {
            let values = values.iter();
            effective.extend(values.map(|(name, value)| (name.as_str(), (value.as_str(), kind))));
        }
        for Variable { name, value, kind } in &job.variables {
            effective.insert(name, (value, kind));
        }
        let mut env = self.env.clone();
        if let Some(pipeline) = &job.pipeline {
            env.insert("CODEBUILD_INITIATOR".into(), initiator(pipeline));
            if !pipeline.revision.is_empty() {
                let name = "CODEBUILD_RESOLVED_SOURCE_VERSION";
                env.insert(name.into(), pipeline.revision.clone());
            }
        }
        let secret = |kind: &str| matches!(kind, "PARAMETER_STORE" | "SECRETS_MANAGER");
        // A value that another one overrides is not read, so it cannot fail.
        for (name, (value, kind)) in &effective {
            let value = match *kind {
                "" | "PLAINTEXT" => (*value).to_owned(),
                "PARAMETER_STORE" => self.host.parameter(value).await?,
                "SECRETS_MANAGER" => self.secret(value).await?,
                _ => {
                    return Err(Failure::client(format!(
                        "the variable {name} has the unknown type {kind}"
                    )));
                }
            };
            if secret(kind) {
                self.host.hide(&value);
            }
            env.insert((*name).into(), value);
        }
        for name in &spec.exported {
            if effective
                .get(name.as_str())
                .is_some_and(|(_, kind)| secret(kind))
            {
                return Err(Failure::client(format!(
                    "env/exported-variables cannot export the secret {name}"
                )));
            }
        }
        let key = tenka_sim_aws_catalog::attach::text(&build.snapshot, "encryptionKey");
        for (name, value) in [
            ("CODEBUILD_BUILD_ID", build.id.clone()),
            ("CODEBUILD_BUILD_ARN", self.arn.clone()),
            ("CODEBUILD_BUILD_NUMBER", build.number.to_string()),
            ("CODEBUILD_BUILD_IMAGE", job.image.clone()),
            ("CODEBUILD_PROJECT_ARN", self.project_arn.clone()),
            ("CODEBUILD_LOG_PATH", self.stream.clone()),
            ("CODEBUILD_START_TIME", build.start.to_string()),
            ("CODEBUILD_SRC_DIR", SOURCE.into()),
            ("CODEBUILD_KMS_KEY_ID", key.into()),
            ("CODEBUILD_BUILD_SUCCEEDING", "1".into()),
            ("CI", "true".into()),
        ] {
            if !value.is_empty() {
                env.insert(name.into(), value);
            }
        }
        Ok(env)
    }

    async fn secret(&self, reference: &str) -> Result<String> {
        let Some(Secret { id, options }) = secret(reference) else {
            return Err(Failure::client(
                "the Secrets Manager reference must be <secret-id>:<json-key>:<version-stage>:<version-id>",
            ));
        };
        let [key, stage, version] = &options;
        let text = self.host.secret(&id, stage, version).await?;
        if key.is_empty() {
            return Ok(text);
        }
        member(&text, key)
            .ok_or_else(|| Failure::client(format!("the secret {id} has no JSON key {key}")))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_secret_reference_names_a_key_and_a_version() {
        let arn = "arn:aws:secretsmanager:us-east-1:000000000000:secret:tide-AbCdEf";
        let parsed = |text: &str| secret(text).map(|s| (s.id, s.options.join("|")));
        assert_eq!(parsed("tide"), Some(("tide".into(), "||".into())));
        assert_eq!(
            parsed(&format!("{arn}:user:AWSPREVIOUS:v1")),
            Some((arn.into(), "user|AWSPREVIOUS|v1".into()))
        );
        for bad in ["", ":key", "tide:a:b:c:d", "arn:aws:secretsmanager"] {
            assert_eq!(parsed(bad), None, "{bad}");
        }
        let text = r#"{"user":"sea","port":5432,"none":null}"#;
        assert_eq!(member(text, "user").as_deref(), Some("sea"));
        assert_eq!(member(text, "port").as_deref(), Some("5432"));
        assert_eq!((member(text, "none"), member("sea", "user")), (None, None));
    }
}
