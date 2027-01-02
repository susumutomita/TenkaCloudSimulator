//! What the emulator knows about a function with a container image, and what its
//! stand-in asks for.
use super::fault::Fault;
use crate::{
    Input,
    clock::Ctx,
    emulator::Emulator,
    form::Form,
    ports::Principal,
    provision::{ImageConfig, parse_stand_in, zip::Archive},
    sign::Signer,
};
use anyhow::{Context, Result, anyhow, bail, ensure};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::Method;
use serde::{Deserialize, Deserializer, Serialize};
use serde_json::value::RawValue;
use sha2::{Digest, Sha256};
use std::{collections::BTreeMap, time::Duration};
use tokio::time::Instant;

/// The code of a stand-in is a small file.
const CODE: usize = 1 << 20;
const UNREADABLE: &str = "has code that the simulator cannot read";

/// Something that a program left out is the same as null or nothing.
fn stated<'de, D: Deserializer<'de>, T: Default + Deserialize<'de>>(
    from: D,
) -> Result<T, D::Error> {
    Ok(Option::deserialize(from)?.unwrap_or_default())
}

fn raw<'de, D: Deserializer<'de>>(from: D) -> Result<String, D::Error> {
    Ok(Box::<RawValue>::deserialize(from)?.get().into())
}

/// The credentials of a function, which only its container gets.
#[derive(Clone, Default, Deserialize)]
#[serde(default)]
pub struct Credentials {
    #[serde(deserialize_with = "stated")]
    pub key: String,
    #[serde(deserialize_with = "stated")]
    pub secret: String,
    #[serde(deserialize_with = "stated")]
    pub token: String,
}

/// What a stand-in sends for one event.
#[derive(Clone, Default, Deserialize)]
#[serde(default)]
pub struct Invocation {
    #[serde(deserialize_with = "stated")]
    pub id: String,
    /// The event as the stand-in wrote it. Likewise `client` and `identity`.
    #[serde(deserialize_with = "raw")]
    pub event: String,
    /// In milliseconds since 1970.
    #[serde(deserialize_with = "stated")]
    pub deadline: i64,
    #[serde(deserialize_with = "stated")]
    pub arn: String,
    #[serde(deserialize_with = "stated")]
    pub trace: String,
    #[serde(deserialize_with = "raw")]
    pub client: String,
    #[serde(deserialize_with = "raw")]
    pub identity: String,
    #[serde(deserialize_with = "stated")]
    pub group: String,
    #[serde(deserialize_with = "stated")]
    pub stream: String,
    #[serde(deserialize_with = "stated")]
    pub credentials: Credentials,
}

impl Invocation {
    pub fn signer(&self) -> Signer {
        let own = self.credentials.clone();
        Signer {
            key: own.key,
            secret: own.secret,
            token: own.token,
        }
    }
}

/// The answer to a stand-in.
#[derive(Clone, Debug, Default, Serialize)]
pub struct Told {
    /// The stand-in asks again with /wait.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub running: bool,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub expired: bool,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub log: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub payload: Option<Box<RawValue>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error: Option<Fault>,
}

impl Told {
    /// The answer of the function goes through as it wrote it. A JSON value between would
    /// sort its members and round its large numbers.
    pub fn to_body(&self) -> Vec<u8> {
        serde_json::to_vec(self).expect("texts and JSON are always written")
    }
}

#[test]
fn the_answer_of_a_function_stays_as_written() {
    let written = r#"{"statusCode":200,"body":"x","at":12345678901234567890123,"half":1.50}"#;
    let told = Told {
        payload: Some(RawValue::from_string(written.into()).unwrap()),
        ..Told::default()
    };
    let body = String::from_utf8(told.to_body()).unwrap();
    assert_eq!(body, format!("{{\"payload\":{written}}}"));
}

/// The names of a function in its container.
#[derive(Clone, Debug, Default)]
pub struct About {
    pub name: String,
    pub version: String,
    pub account: String,
}

/// A function in the emulator.
#[derive(Clone, Debug)]
pub struct Hosted {
    pub about: About,
    pub region: String,
    pub arn: String,
    pub architecture: String,
    pub image: String,
    pub config: ImageConfig,
    /// In MiB, like `storage`.
    pub memory: u64,
    pub storage: u64,
    pub timeout: Duration,
    pub variables: BTreeMap<String, String>,
    /// Changes with every update.
    pub key: String,
    pub read: Instant,
}

/// What the code of a function says about its image.
#[derive(Clone, Debug)]
pub struct StandIn {
    pub image: String,
    pub config: ImageConfig,
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Storage {
    #[serde(deserialize_with = "stated")]
    size: u64,
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Environment {
    #[serde(deserialize_with = "stated")]
    variables: BTreeMap<String, String>,
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Configuration {
    #[serde(deserialize_with = "stated")]
    function_name: String,
    #[serde(deserialize_with = "stated")]
    function_arn: String,
    #[serde(deserialize_with = "stated")]
    role: String,
    #[serde(deserialize_with = "stated")]
    version: String,
    #[serde(deserialize_with = "stated")]
    revision_id: String,
    #[serde(deserialize_with = "stated")]
    code_sha256: String,
    #[serde(deserialize_with = "stated")]
    memory_size: u64,
    #[serde(deserialize_with = "stated")]
    timeout: u64,
    #[serde(deserialize_with = "stated")]
    pub architectures: Vec<String>,
    #[serde(deserialize_with = "stated")]
    ephemeral_storage: Storage,
    #[serde(deserialize_with = "stated")]
    environment: Environment,
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Code {
    #[serde(deserialize_with = "stated")]
    location: String,
}

/// The answer to GetFunction.
#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Description {
    #[serde(deserialize_with = "stated")]
    pub configuration: Configuration,
    #[serde(deserialize_with = "stated")]
    code: Code,
}

impl Description {
    /// The key and the ARN of the function if it can be the stand-in of this caller.
    /// The name of a session is free, so the function must also have its role.
    pub fn of_caller(&self, caller: &Principal) -> Option<(String, &str)> {
        let f = &self.configuration;
        let fits = f.role == caller.arn
            && f.architectures.len() == 1
            && f.memory_size > 0
            && f.timeout > 0;
        let key = [&*f.function_arn, &f.revision_id, &f.code_sha256].join(" ");
        fits.then_some((key, &f.function_arn))
    }

    pub fn hosted(
        self,
        region: &str,
        account: &str,
        key: String,
        code: StandIn,
        read: Instant,
    ) -> Hosted {
        let mut f = self.configuration;
        Hosted {
            about: About {
                name: f.function_name,
                version: f.version,
                account: account.into(),
            },
            region: region.into(),
            arn: f.function_arn,
            architecture: f.architectures.pop().unwrap_or_default(),
            image: code.image,
            config: code.config,
            memory: f.memory_size,
            storage: f.ephemeral_storage.size.max(512),
            timeout: Duration::from_secs(f.timeout),
            variables: f.environment.variables,
            key,
            read,
        }
    }
}

/// The image that a zip file of code names. `digest` is the one that Lambda told.
fn of_archive(data: &[u8], digest: &str) -> Result<StandIn> {
    ensure!(
        STANDARD.encode(Sha256::digest(data)) == digest,
        "changed while the simulator read it"
    );
    let archive = Archive::new(data).map_err(|_| anyhow!(UNREADABLE))?;
    let file = archive.files.iter().find(|file| file.name == b"index.js");
    let code = file.and_then(|file| archive.read(file, CODE as u64).ok().flatten());
    let (image, config) = parse_stand_in(&String::from_utf8_lossy(&code.unwrap_or_default()))
        .context("is not the stand-in of a container image")?;
    Ok(StandIn { image, config })
}

impl Emulator {
    /// Describes a function, whose name is a plain word. Nothing if the emulator does
    /// not, and the status of its answer.
    pub(super) fn function(
        &self,
        ctx: &Ctx,
        region: &str,
        name: &str,
    ) -> Result<(Option<Description>, u16)> {
        let path = format!("/2015-03-31/functions/{name}");
        let (data, status) = self.rest(
            ctx,
            region,
            "lambda",
            Method::GET,
            &path,
            Form::default(),
            None,
        )?;
        let described = (status == 200)
            .then(|| serde_json::from_slice(&data).ok())
            .flatten();
        Ok((described, status))
    }

    /// Reads the image from the code of a function, whose place is a signed address
    /// in the emulator. Another server could otherwise say which image runs.
    pub(super) fn stand_in(&self, ctx: &Ctx, description: &Description) -> Result<StandIn> {
        let location = &description.code.location;
        let own = location
            .strip_prefix(&self.origin())
            .is_some_and(|rest| rest.starts_with(['/', '?']));
        let uri = location.parse::<http::Uri>().ok().filter(|_| own);
        // Only a proxy gets the whole address in the first line of a request.
        let parts = uri.map(http::Uri::into_parts);
        let Some((host, target)) = parts.and_then(|uri| uri.authority.zip(uri.path_and_query))
        else {
            bail!(UNREADABLE);
        };
        let mut request = Input::new(Vec::new());
        *request.uri_mut() = target.into();
        let host = http::HeaderValue::from_str(host.as_str())?;
        request.headers_mut().insert("host", host);
        let data = match self.send(ctx, request, CODE) {
            Ok(reply) if reply.status() == 200 => reply.into_body(),
            _ => bail!(UNREADABLE),
        };
        of_archive(&data, &description.configuration.code_sha256)
    }
}
