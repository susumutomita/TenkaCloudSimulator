//! The containers of this process: what the operator configured, and the build
//! that each one runs.
use crate::{
    access::Desk,
    engine::{Engine, network},
    failure::{Failure, Result},
    front::Front,
    images::{Later, Progress, TARGETS, build},
    proxy::{Hosts, Proxy},
    routes::Routes,
    service::{Handler, trust},
};
use std::{
    collections::BTreeMap,
    net::{Ipv4Addr, SocketAddr},
    path::{Path, PathBuf},
    sync::{Arc, OnceLock},
};
use tenka_sim_catalog_compute::codebuild::container::pattern::image_option;
use tenka_sim_rules::policy::quoted_key;

/// The operator's choice to run CodeBuild builds in local containers.
#[derive(Clone, Default)]
pub struct Options {
    /// The absolute path of a Docker-compatible command. Empty runs no build.
    pub engine: String,
    /// The directory with the engine's own settings, if it does not find them.
    pub settings: Option<PathBuf>,
    /// `<CodeBuild image name>=<local image>`.
    pub images: Vec<String>,
    /// The container network, none unless the operator names one.
    pub network: String,
    /// `<host name>=https://127.0.0.1:<port>,<CA file>`.
    pub hosts: Vec<String>,
    /// Gives the container of a project in privileged mode control over the
    /// host of the engine.
    pub privileged: bool,
    /// How the simulator prepares images when the operator names none.
    pub prepare: Option<(Prepare, Progress)>,
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Prepare {
    /// Before the simulator starts.
    Now,
    /// While it already serves.
    Later,
}

enum Image {
    Id(String),
    Later(Arc<Later>),
}

/// A local service. Without a CA it is the local Entra directory.
enum Place {
    Local(SocketAddr, PathBuf),
    Entra(Arc<dyn Handler>),
}

/// The checked options of the operator, with every image that they need.
pub struct Checked {
    engine: Engine,
    network: String,
    privileged: bool,
    images: BTreeMap<String, Image>,
    hosts: BTreeMap<String, Place>,
}

/// Everything that the containers of all builds share.
pub struct Setup {
    pub engine: Engine,
    pub network: String,
    pub privileged: bool,
    pub routes: Arc<dyn Routes>,
    pub desk: Arc<dyn Desk>,
    images: BTreeMap<String, Image>,
    hosts: BTreeMap<String, Place>,
    front: OnceLock<Front>,
}

const ENTRA: [&str; 2] = ["graph.microsoft.com", "login.microsoftonline.com"];

fn host_name(name: &str) -> bool {
    let label = |part: &str| {
        (1..=63).contains(&part.len())
            && !part.starts_with('-')
            && !part.ends_with('-')
            && part
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
    };
    name.rsplit_once('.').is_some_and(|(rest, top)| {
        (2..=63).contains(&top.len())
            && top.bytes().all(|b| b.is_ascii_lowercase())
            && rest.split('.').all(label)
    })
}

fn host(option: &str) -> Result<(String, SocketAddr, PathBuf), &'static str> {
    const SHAPE: &str = "--build-host must be <host name>=https://127.0.0.1:<port>,<absolute path of a CA file>, once for each name";
    let (name, rest) = option.split_once('=').unwrap_or((option, ""));
    let (location, ca) = rest.split_once(',').unwrap_or((rest, ""));
    let address = location.strip_prefix("https://").ok_or(SHAPE)?;
    let shaped = !address.contains(['/', '?', '#', '@', '%', '\\', ' '])
        && address
            .rsplit_once(':')
            .is_none_or(|(_, port)| port.bytes().all(|b| b.is_ascii_digit()));
    if !host_name(name) || !Path::new(ca).is_absolute() || !shaped {
        return Err(SHAPE);
    }
    let address = address.parse::<SocketAddr>().ok();
    let local = address.filter(|a| a.ip() == Ipv4Addr::LOCALHOST && a.port() != 0);
    let address = local.ok_or("--build-host must lead to a service on 127.0.0.1")?;
    Ok((name.into(), address, ca.into()))
}

impl Options {
    /// Check the options and that every image is present. Nothing without an
    /// engine. `usable` tells that the AWS Emulator owns IAM, STS and the role
    /// sessions, and this simulator the builds.
    pub async fn check(self, usable: bool) -> Result<Option<Checked>, String> {
        let options = self;
        if options.engine.is_empty() {
            let idle = options.images.is_empty()
                && options.hosts.is_empty()
                && options.network.is_empty()
                && !options.privileged;
            return if idle {
                Ok(None)
            } else {
                Err("--build-image, --build-network, --build-host and --build-privileged require --build-engine".into())
            };
        }
        let engine = Engine::new(&options.engine)
            .ok_or("--build-engine must be the absolute path of a Docker-compatible command")?
            .with_settings(options.settings.clone());
        if !usable {
            return Err("--build-engine requires CodeBuild builds in tenka, and IAM, STS and role sessions in the same AWS Emulator".into());
        }
        if !options.network.is_empty() && !network(&options.network) {
            return Err(
                "--build-network must name a network of the container engine other than host"
                    .into(),
            );
        }
        let mut hosts = BTreeMap::new();
        for option in &options.hosts {
            let (name, address, ca) = host(option)?;
            if hosts.contains_key(&name) {
                return Err("--build-host must be <host name>=https://127.0.0.1:<port>,<absolute path of a CA file>, once for each name".into());
            }
            hosts.insert(name, Place::Local(address, ca));
        }
        let images = images(&engine, &options).await?;
        Ok(Some(Checked {
            engine,
            network: match options.network {
                name if name.is_empty() => "none".into(),
                name => name,
            },
            privileged: options.privileged,
            images,
            hosts,
        }))
    }
}

impl Setup {
    /// `routes` give a build its service role.
    pub fn new(checked: Checked, routes: Arc<dyn Routes>, desk: Arc<dyn Desk>) -> Self {
        let Checked {
            engine,
            network,
            privileged,
            images,
            mut hosts,
        } = checked;
        if let Some(entra) = routes.entra() {
            for name in ENTRA {
                hosts
                    .entry(name.into())
                    .or_insert_with(|| Place::Entra(entra.clone()));
            }
        }
        Self {
            engine,
            network,
            privileged,
            routes,
            desk,
            images,
            hosts,
            front: OnceLock::new(),
        }
    }

    /// Name the endpoint that the containers use: the simulator's own HTTPS
    /// listener and the CA that certifies it.
    pub fn attach(&self, address: &str, ca: &str) -> Result<(), String> {
        self.serve(Front::new(address, ca)?)
    }

    pub(crate) fn serve(&self, front: Front) -> Result<(), String> {
        self.front
            .set(front)
            .map_err(|_| "the containers already have an endpoint".into())
    }

    pub fn front(&self) -> Result<&Front> {
        self.front
            .get()
            .ok_or_else(|| "containers require the HTTPS endpoint of --aws-sdk-dir".into())
    }

    /// The names of the CodeBuild images that a build can have.
    pub fn image_names(&self) -> Vec<String> {
        self.images.keys().cloned().collect()
    }

    /// The local image for a CodeBuild image that was admitted.
    pub async fn image(&self, name: &str) -> Result<String> {
        let option = image_option(self.images.keys().map(String::as_str), name);
        match option.and_then(|option| self.images.get(option)) {
            Some(Image::Id(id)) => Ok(id.clone()),
            Some(Image::Later(image)) => Ok(image.wait().await?),
            None => Err(format!("{} has no local image", quoted_key(name)).into()),
        }
    }

    pub fn host_names(&self) -> Vec<String> {
        self.hosts.keys().cloned().collect()
    }

    /// Send each mapped name to its HTTPS service on this machine. The CA of a
    /// service can change between two builds.
    #[expect(clippy::disallowed_methods, reason = "CA file of the operator")]
    pub fn proxy(&self) -> Result<Hosts> {
        let mut proxies: BTreeMap<String, Arc<dyn Handler>> = BTreeMap::new();
        for (name, place) in &self.hosts {
            let proxy: Arc<dyn Handler> = match place {
                Place::Entra(entra) => entra.clone(),
                Place::Local(address, ca) => {
                    let tls = std::fs::read(ca).ok().and_then(|pem| trust(&pem));
                    let Some(tls) = tls else {
                        return Err(Failure::client(format!(
                            "the CA file of the build host {name} is not available"
                        )));
                    };
                    Arc::new(Proxy::new(*address, tls))
                }
            };
            proxies.insert(name.clone(), proxy);
        }
        Ok(Hosts(proxies))
    }
}

async fn images(engine: &Engine, options: &Options) -> Result<BTreeMap<String, Image>, String> {
    let mut images = BTreeMap::new();
    let mut named = options.images.clone();
    if let (true, Some((prepare, progress))) = (named.is_empty(), &options.prepare) {
        for (name, target) in TARGETS {
            if *prepare == Prepare::Later {
                let image = Later::start(engine.clone(), target, progress.clone());
                images.insert(name.to_owned(), Image::Later(image));
            } else {
                named.push(format!("{name}={}", build(engine, target, progress).await?));
            }
        }
    }
    if named.is_empty() && images.is_empty() {
        return Err("--build-engine requires at least one --build-image, or --aws-support-dir to build an image".into());
    }
    for option in &named {
        let (name, image) = option.split_once('=').unwrap_or((option, ""));
        if name.is_empty()
            || image.is_empty()
            || image.starts_with('-')
            || images.contains_key(name)
        {
            return Err(
                "--build-image must be <CodeBuild image name>=<local image>, once for each name"
                    .into(),
            );
        }
        let id = engine.local_image(image).await?;
        images.insert(name.into(), Image::Id(id));
    }
    Ok(images)
}
