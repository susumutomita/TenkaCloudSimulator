//! Publishes the layers that the emulator lacks.
#![expect(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "the operator names zip files of the host"
)]
use super::{Preparation, told};
use crate::{clock::Ctx, form::Form, provision};
use anyhow::{Context, Result, anyhow, bail, ensure};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::Method;
use regex::Regex;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::{
    collections::{BTreeMap, BTreeSet},
    fs::{self, File},
    io::Read,
    path::{Path, PathBuf},
    sync::LazyLock,
};

/// Lambda's limit for a direct upload.
const ARCHIVE: usize = 50 << 20;

static VERSION: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        "^arn:aws:lambda:[a-z0-9-]{1,32}:[0-9]{12}:layer:([A-Za-z0-9_-]{1,140}):[1-9][0-9]{0,9}$",
    )
    .expect("the pattern is valid")
});

/// Reads the assignments of zip files to layer versions.
pub fn assigned(layers: &[String]) -> Result<BTreeMap<String, PathBuf>> {
    let mut archives = BTreeMap::new();
    for layer in layers {
        let (arn, path) = layer
            .split_once('=')
            .filter(|(arn, _)| VERSION.is_match(arn) && !archives.contains_key(*arn))
            .context(
                "expected distinct --aws-lambda-layer <layer version ARN>=<zip file> assignments",
            )?;
        read_archive(Path::new(path))?;
        archives.insert(arn.to_owned(), path.into());
    }
    Ok(archives)
}

fn read_archive(path: &Path) -> Result<Vec<u8>> {
    let name = path.display();
    // A pipe would wait for its writer, so nothing else is even opened. The path can
    // name another file at any time, so the open file is asked, too.
    let regular = |file: fs::Metadata| {
        ensure!(
            file.is_file(),
            "layer archive {name} must be a regular file"
        );
        Ok(())
    };
    regular(fs::metadata(path).context("layer archive")?)?;
    let file = File::open(path).context("layer archive")?;
    regular(file.metadata().context("layer archive")?)?;
    // The limit applies to what is read, because the file can grow.
    let mut data = Vec::new();
    file.take(ARCHIVE as u64 + 1)
        .read_to_end(&mut data)
        .context("layer archive")?;
    ensure!(data.len() <= ARCHIVE, "layer archive {name} exceeds 50 MiB");
    ensure!(
        provision::is_archive(&data),
        "layer archive {name} is not a zip file"
    );
    Ok(data)
}

/// The ARN and the SHA-256 of a layer version in an answer of Lambda.
fn version(answer: &[u8]) -> Option<(String, Vec<u8>)> {
    let answer: Value = serde_json::from_slice(answer).ok()?;
    let arn = answer["LayerVersionArn"].as_str()?.to_owned();
    let digest = STANDARD.decode(answer["Content"]["CodeSha256"].as_str()?);
    Some((arn, digest.ok()?))
}

impl Preparation {
    /// The local ARN for content that the emulator lacks, or nothing if the emulator has
    /// it. Each call reads the present content on both sides, so a long-running process
    /// decides like a new one.
    pub(super) fn supply(&self, ctx: &Ctx, region: &str, arn: &str) -> Result<Option<String>> {
        let _place = self.supplying.write(ctx)?;
        if let Some(archive) = provision::compat_layer(arn).map_err(told)? {
            return self.publish(ctx, region, arn, arn, &archive).map(Some);
        }
        if arn.starts_with("arn:aws:iam::") {
            return self.supply_policy(ctx, region, arn);
        }
        let Some(name) = VERSION.captures(arn) else {
            return Ok(None); // Not a layer version. The emulator owns the error.
        };
        if self.digest(ctx, region, arn)?.is_some() {
            return Ok(None);
        }
        let archive = self.content(ctx, arn)?;
        let archive = provision::portable_layer(&archive).map_err(told)?;
        ensure!(
            archive.len() <= ARCHIVE,
            "the archive of the layer {arn} exceeds 50 MiB after its native module was replaced"
        );
        self.publish(ctx, region, &name[1], arn, &archive).map(Some)
    }

    /// The SHA-256 of a layer version, or nothing if the emulator does not have it.
    /// Lambda also refuses a layer of an account that it does not know. A refusal for
    /// the own account says nothing about the layer.
    fn digest(&self, ctx: &Ctx, region: &str, arn: &str) -> Result<Option<Vec<u8>>> {
        let query = Form::of([("find", "LayerVersion"), ("Arn", arn)]);
        let path = "/2018-10-31/layers";
        let (data, status) =
            self.emulator
                .rest(ctx, region, "lambda", Method::GET, path, query, None)?;
        match status {
            404 => return Ok(None),
            200 => {
                let found =
                    version(&data).filter(|(found, digest)| found == arn && digest.len() == 32);
                if let Some((_, digest)) = found {
                    return Ok(Some(digest));
                }
            }
            400 | 403 => {
                let account = self.emulator.account(ctx, region)?;
                if arn.split(':').nth(4) != Some(&account) {
                    return Ok(None);
                }
            }
            _ => {}
        }
        bail!("cannot look up {arn} in the AWS Emulator (HTTP {status})")
    }

    /// The zip file of a layer version that the AWS Emulator lacks. The file that the
    /// operator names comes first.
    fn content(&self, ctx: &Ctx, arn: &str) -> Result<Vec<u8>> {
        if let Some(path) = self.archives.get(arn) {
            return read_archive(path);
        }
        let missing = format!("the AWS Emulator does not have the layer {arn}");
        let Some(public) = &self.parts.layers else {
            bail!(
                "{missing}. Supply its zip file with --aws-lambda-layer, or let the simulator prepare public layers with --aws-support-dir"
            );
        };
        match public.archive(ctx, arn) {
            Ok(Some(archive)) => Ok(archive),
            Ok(None) => {
                let others = match public.similar(arn).join(" and ") {
                    others if others.is_empty() => others,
                    others => format!(", only {others} of the same layer"),
                };
                bail!(
                    "{missing}, and the simulator cannot prepare this layer version{others}. Supply its zip file with --aws-lambda-layer"
                )
            }
            Err(error) => bail!("{missing}, and {error:#}"),
        }
    }

    /// The version of a layer that holds `archive`, a local copy of `source`. It reuses a
    /// version from an earlier call or start, and publishes only after it has read every
    /// version that could be the same.
    fn publish(
        &self,
        ctx: &Ctx,
        region: &str,
        name: &str,
        source: &str,
        archive: &[u8],
    ) -> Result<String> {
        let account = self.emulator.account(ctx, region)?;
        let prefix = format!("arn:aws:lambda:{region}:{account}:layer:{name}:");
        let own = |arn: &str| VERSION.is_match(arn) && arn.starts_with(&prefix);
        let digest = Sha256::digest(archive);
        let short: String = digest[..8].iter().map(|b| format!("{b:02x}")).collect();
        let description = format!("Local copy of {source} sha256:{short}");
        let path = format!("/2018-10-31/layers/{name}/versions");
        let ask = |method: Method, query: Form, body: Option<Vec<u8>>| {
            self.emulator
                .rest(ctx, region, "lambda", method, &path, query, body)
        };
        let (mut marker, mut read) = (Form::default(), BTreeSet::new());
        loop {
            let (data, status) = ask(Method::GET, marker.clone(), None)?;
            let page: Value = serde_json::from_slice(&data).unwrap_or_default();
            // A layer without a version, or an unknown one, has an empty list.
            let versions = page["LayerVersions"]
                .as_array()
                .filter(|_| status == 200)
                .ok_or_else(|| {
                    anyhow!("cannot list the versions of the layer {name} in the AWS Emulator (HTTP {status})")
                })?;
            for version in versions {
                let arn = version["LayerVersionArn"].as_str().unwrap_or_default();
                ensure!(
                    own(arn),
                    "the AWS Emulator lists {arn:?} as a version of the layer {name}"
                );
                // Anyone who may publish layers can copy the description. The version can
                // also have been deleted since the list was read.
                if version["Description"] == *description
                    && self.digest(ctx, region, arn)?.as_deref() == Some(digest.as_slice())
                {
                    return Ok(arn.to_owned());
                }
            }
            let more = page["NextMarker"].as_str().unwrap_or_default();
            if more.is_empty() {
                break;
            }
            ensure!(
                read.insert(more.to_owned()),
                "the versions of the layer {name} in the AWS Emulator have no last page"
            );
            marker.set("Marker", more);
        }
        let body = json!({"Description": description,
            "Content": {"ZipFile": STANDARD.encode(archive)}});
        let (data, status) = ask(
            Method::POST,
            Form::default(),
            Some(body.to_string().into_bytes()),
        )?;
        ensure!(
            status != 413,
            "the AWS Emulator refused the archive of the layer {source} because it is too large ({} bytes)",
            archive.len()
        );
        version(&data)
            .filter(|(arn, content)| status == 201 && own(arn) && *content == digest.as_slice())
            .map(|(arn, _)| arn)
            .ok_or_else(|| {
                anyhow!("cannot publish the layer {source} to the AWS Emulator (HTTP {status})")
            })
    }
}
