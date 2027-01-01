//! The container images of functions in the registries of the emulator.
use super::{
    Line, Registries, body::Body, collect, get, layers::digest_of, path::ImageName,
    translate::MANIFEST_LIMIT,
};
use crate::{
    clock::Ctx,
    failure::unanswered,
    ports::{Image, Images},
};
use anyhow::{Context, Result, anyhow, bail, ensure};
use http::{
    Response, StatusCode,
    header::{ACCEPT, AUTHORIZATION},
};
use http_body_util::BodyExt;
use serde::{Deserialize, de::DeserializeOwned};
use serde_json::json;
use sha2::{Digest, Sha256};
use std::{
    collections::HashSet,
    io::ErrorKind,
    path::Path,
    process::Stdio,
    sync::{Arc, LazyLock},
};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    process::{ChildStderr, ChildStdin, Command},
};

const CONFIG_LIMIT: usize = 8 << 20;
/// The media types of single images and of lists of images.
const TYPES: &str = "application/vnd.docker.distribution.manifest.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.index.v1+json";
const DAMAGED: &str = "its manifest is damaged";
/// What the operator sees of the engine's reason.
const REASON: usize = 1024;

static SUM: LazyLock<regex::Regex> =
    LazyLock::new(|| regex::Regex::new("^sha256:[0-9a-f]{64}$").expect("the pattern is valid"));

#[derive(Clone, Default, Deserialize)]
#[serde(default)]
struct Part {
    digest: String,
    size: i64,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Platform {
    architecture: String,
    os: String,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Variant {
    digest: String,
    platform: Option<Platform>,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Manifest {
    config: Option<Part>,
    layers: Option<Vec<Part>>,
    manifests: Option<Vec<Variant>>,
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Start {
    entrypoint: Option<Vec<String>>,
    cmd: Option<Vec<String>>,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Settings {
    architecture: String,
    config: Option<Start>,
}

/// Reads a repository of the emulator.
struct Repository {
    line: Arc<Line>,
    host: String,
    name: String,
    token: String,
}

struct Found {
    repository: Repository,
    runtime: tokio::runtime::Handle,
    pinned: String,
    digest: String,
    architecture: &'static str,
    config: Part,
    layers: Vec<Part>,
    /// The content of `config`.
    settings: Vec<u8>,
    start: Start,
}

fn hexadecimal(part: &Part) -> &str {
    part.digest.strip_prefix("sha256:").unwrap_or(&part.digest)
}

fn read_json<T: DeserializeOwned>(data: &[u8], failure: &'static str) -> Result<T> {
    serde_json::from_slice(data).map_err(|_| anyhow!(failure))
}

impl Repository {
    async fn get(&self, path: &str) -> Result<Response<Body>> {
        let mut request = get(&self.host, &format!("/v2/{}/{path}", self.name))?;
        let headers = request.headers_mut();
        headers.insert(AUTHORIZATION, format!("Basic {}", self.token).parse()?);
        headers.insert(ACCEPT, TYPES.parse()?);
        let answer = self.line.send(request).await;
        let answer = answer.map_err(|_| anyhow!("the AWS Emulator does not answer"))?;
        match answer.status() {
            StatusCode::OK => Ok(answer),
            StatusCode::NOT_FOUND => bail!("the registry does not have it"),
            status => bail!(
                "the registry of the AWS Emulator refuses it (HTTP {})",
                status.as_u16()
            ),
        }
    }

    async fn read(&self, path: &str, limit: usize) -> Result<Vec<u8>> {
        let content = collect(self.get(path).await?.into_body(), limit).await;
        Ok(content.context("a part of it cannot be read")?.into())
    }

    /// A manifest and its own digest.
    async fn manifest(&self, reference: &str) -> Result<(Manifest, String)> {
        let path = format!("manifests/{reference}");
        let data = self.read(&path, MANIFEST_LIMIT).await?;
        ensure!(
            !reference.starts_with("sha256:") || self.line.layers.means(reference, &data),
            DAMAGED
        );
        Ok((read_json(&data, DAMAGED)?, digest_of(&data)))
    }

    async fn find(
        self,
        runtime: tokio::runtime::Handle,
        image: &ImageName,
        architecture: &str,
    ) -> Result<Found> {
        // Lambda and container registries name architectures in different ways.
        let own = match architecture {
            "x86_64" => "amd64",
            "arm64" => "arm64",
            _ => "",
        };
        let (mut manifest, mut digest) = self.manifest(&image.reference).await?;
        let pinned = format!("{}@{digest}", image.untagged);
        if let Some(list) = manifest.manifests.take().filter(|list| !list.is_empty()) {
            let fits = |one: &&Variant| {
                one.platform
                    .as_ref()
                    .is_some_and(|platform| platform.os == "linux" && platform.architecture == own)
                    && SUM.is_match(&one.digest)
            };
            let Some(one) = list.iter().find(fits) else {
                bail!("it has no variant for the architecture {architecture} of the function");
            };
            (manifest, digest) = self.manifest(&one.digest).await?;
        }
        let config = manifest.config.unwrap_or_default();
        let layers = manifest.layers.unwrap_or_default();
        let sound = |part: &Part| SUM.is_match(&part.digest) && part.size >= 0;
        ensure!(sound(&config) && layers.iter().all(sound), DAMAGED);
        let path = format!("blobs/{}", config.digest);
        let settings = self.read(&path, CONFIG_LIMIT).await?;
        const WRONG: &str = "its configuration is damaged";
        ensure!(digest_of(&settings) == config.digest, WRONG);
        let about: Settings = read_json(&settings, WRONG)?;
        ensure!(
            about.architecture == own,
            "it is for the architecture {}, and the function is for {architecture}",
            about.architecture
        );
        Ok(Found {
            repository: self,
            runtime,
            pinned,
            digest,
            architecture: own,
            config,
            layers,
            settings,
            start: about.config.unwrap_or_default(),
        })
    }
}

impl Images for Registries {
    fn find(
        &self,
        ctx: &Ctx,
        uri: &str,
        account: &str,
        architecture: &str,
    ) -> Result<Arc<dyn Image>> {
        const TOKEN: &str = "GetAuthorizationToken";
        let image = ImageName::parse(uri)
            .filter(|image| image.account == account)
            .context("it is not in an Amazon ECR repository of this account")?;
        let answer = (self.ask)(ctx, &image.region, TOKEN, &json!({}))?;
        let access = answer["authorizationData"].as_array().map(Vec::as_slice);
        let Some([access]) = access else {
            bail!("the AWS Emulator gives no access to its container registry");
        };
        let token = access["authorizationToken"].as_str();
        let token = token.ok_or_else(|| unanswered(TOKEN, "", 200))?;
        let repository = Repository {
            line: self.line.clone(),
            host: self.host.clone(),
            name: image.repository.clone(),
            token: token.into(),
        };
        let runtime = self.runtime.clone();
        self.runtime.block_on(async {
            tokio::select! {
                found = repository.find(runtime, &image, architecture) => {
                    Ok(Arc::new(found?) as Arc<dyn Image>)
                }
                ended = ctx.end() => Err(ended.into()),
            }
        })
    }
}

/// The engine closed its input.
#[derive(Debug)]
struct Closed;

impl std::fmt::Display for Closed {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("the container engine does not read the whole image")
    }
}

impl std::error::Error for Closed {}

async fn put(out: &mut ChildStdin, data: &[u8]) -> Result<()> {
    out.write_all(data)
        .await
        .map_err(|error| match error.kind() {
            ErrorKind::BrokenPipe => anyhow!(Closed),
            _ => error.into(),
        })
}

async fn head(out: &mut ChildStdin, name: &str, size: u64) -> Result<()> {
    let mut header = tar::Header::new_ustar();
    header.set_path(name)?;
    header.set_mode(0o644);
    header.set_size(size);
    header.set_cksum();
    put(out, header.as_bytes()).await
}

/// Fills the last block of a file.
async fn fill(out: &mut ChildStdin, size: u64) -> Result<()> {
    const BLOCK: usize = 512;
    let rest = usize::try_from(size % BLOCK as u64)?;
    put(out, &[0; BLOCK][..(BLOCK - rest) % BLOCK]).await
}

impl Found {
    async fn file(&self, out: &mut ChildStdin, name: &str, data: &[u8]) -> Result<()> {
        head(out, name, data.len() as u64).await?;
        put(out, data).await?;
        fill(out, data.len() as u64).await
    }

    async fn layer(&self, out: &mut ChildStdin, layer: &Part) -> Result<()> {
        let path = format!("blobs/{}", layer.digest);
        let mut content = self.repository.get(&path).await?.into_body();
        let size = u64::try_from(layer.size)?;
        head(out, &format!("{}.tar", hexadecimal(layer)), size).await?;
        let (mut sum, mut left) = (Sha256::new(), size);
        while let Some(frame) = content.frame().await {
            let frame = frame.map_err(|error| anyhow!("a layer of it cannot be copied: {error}"));
            let Ok(data) = frame?.into_data() else {
                continue;
            };
            left = left
                .checked_sub(data.len() as u64)
                .context("a layer of it cannot be copied: it is too long")?;
            sum.update(&data);
            put(out, &data).await?;
        }
        let digest = format!("sha256:{}", crate::sign::hex(&sum.finalize()));
        ensure!(
            left == 0 && digest == layer.digest,
            "a layer of it is damaged"
        );
        fill(out, size).await
    }

    /// Writes the image in the format of `docker save`.
    async fn archive(&self, out: &mut ChildStdin) -> Result<()> {
        let layers = self.layers.iter().map(hexadecimal);
        let layers = layers.map(|name| format!("{name}.tar")).collect::<Vec<_>>();
        let config = format!("{}.json", hexadecimal(&self.config));
        let index = json!([{"Config": config, "RepoTags": [self.name()], "Layers": layers}]);
        let index = index.to_string();
        self.file(out, "manifest.json", index.as_bytes()).await?;
        self.file(out, &config, &self.settings).await?;
        let mut written = HashSet::new();
        for layer in &self.layers {
            if written.insert(&layer.digest) {
                self.layer(out, layer).await?;
            }
        }
        put(out, &[0; 1024]).await?;
        Ok(out.flush().await?)
    }

    async fn copy(&self, engine: &Path) -> Result<()> {
        let mut process = Command::new(engine)
            .args(["load", "--quiet"])
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .stderr(Stdio::piped())
            .kill_on_drop(true)
            .spawn()
            .map_err(|_| anyhow!("the container engine does not start"))?;
        let (input, output) = (process.stdin.take(), process.stderr.take());
        let (mut input, output) = input.zip(output).context("the engine has no input")?;
        let work = async {
            let copied = self.archive(&mut input).await;
            if copied.as_ref().is_err_and(|error| !error.is::<Closed>()) {
                // A half image must not look like a whole one, so the engine ends before
                // its input does. An engine that closed its input sees no end, and may
                // not have said why yet.
                let _ = process.start_kill();
            }
            drop(input);
            (copied, process.wait().await)
        };
        let ((copied, ended), reason) = tokio::join!(work, tail(output));
        let failed = !ended.is_ok_and(|status| status.success());
        if failed && (copied.is_ok() || !reason.is_empty()) {
            bail!("the container engine cannot load it: {reason}");
        }
        copied
    }
}

/// The end of what the engine says.
async fn tail(mut output: ChildStderr) -> String {
    let (mut kept, mut buffer) = (Vec::new(), [0; 4096]);
    while let Ok(count @ 1..) = output.read(&mut buffer).await {
        kept.extend_from_slice(&buffer[..count]);
        kept.drain(..kept.len().saturating_sub(REASON));
    }
    String::from_utf8_lossy(&kept).trim().to_owned()
}

impl Image for Found {
    fn pinned(&self) -> &str {
        &self.pinned
    }

    fn digest(&self) -> &str {
        &self.digest
    }

    fn architecture(&self) -> &str {
        self.architecture
    }

    fn entrypoint(&self) -> &[String] {
        self.start.entrypoint.as_deref().unwrap_or_default()
    }

    fn command(&self) -> &[String] {
        self.start.cmd.as_deref().unwrap_or_default()
    }

    fn load(&self, ctx: &Ctx, engine: &Path) -> Result<()> {
        self.runtime.block_on(async {
            tokio::select! {
                copied = self.copy(engine) => copied,
                ended = ctx.end() => Err(ended.into()),
            }
        })
    }
}
