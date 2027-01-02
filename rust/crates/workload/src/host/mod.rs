//! One build: its container, its log and its service role. Every request to an
//! AWS service, from the container or for it, goes to the simulator's own
//! endpoint and is signed with a session of the role. The service that owns
//! the request then decides whether the role may make it.
mod files;
mod places;

use crate::{
    access::{Access, Credentials, Order},
    agent::{Agent, BUNDLE, File, SOURCE, frame::Environment},
    browser,
    builds::Setup,
    certificate,
    engine::WAIT,
    failure::{Failure, Result},
    front::Front,
    log::Log,
    names::{Names, Or},
    run,
    service::Target,
};
use serde_json::json;
use std::{
    collections::BTreeMap,
    io::Read,
    sync::{Arc, Mutex, OnceLock},
};
use tokio::task::AbortHandle;

/// Starts the Docker daemon of the image, as the images of CodeBuild do in
/// privileged mode. In a privileged container, the AppArmor profiles of the
/// engine's host apply to programs with the same path. The one of Ubuntu for
/// unix_chkpwd ignores the capabilities of root, so sudo would fail in an image
/// whose root may not read /etc/shadow without them, such as Amazon Linux.
const DOCKER: &str = r#"chmod u+r /etc/shadow 2> /dev/null
command -v dockerd > /dev/null || exit 3
log=${0%/*}/docker.log
dockerd > "$log" 2>&1 &
for second in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25 26 27 28 29 30; do
  docker version > /dev/null 2>&1 && exit 0
  sleep 1
done
tail -n 5 "$log" >&2
exit 1
"#;

pub struct Host {
    setup: Arc<Setup>,
    access: Arc<Access>,
    name: String,
    log: Log,
    agent: Arc<OnceLock<Agent>>,
    names: Arc<Names>,
    follow: Mutex<Option<AbortHandle>>,
    closed: tokio::sync::OnceCell<()>,
}

fn random() -> Result<String> {
    let mut secret = [0; 32];
    #[expect(clippy::disallowed_methods, reason = "token of one container")]
    getrandom::fill(&mut secret).map_err(|e| e.to_string())?;
    Ok(secret.iter().map(|byte| format!("{byte:02x}")).collect())
}

impl Host {
    pub fn new(setup: Arc<Setup>, front: Front, order: Order) -> Self {
        let name = format!("tenkacloud-build-{}", order.uuid());
        let logged = !order.group.is_empty();
        let access = Arc::new(Access::new(
            order,
            setup.routes.clone(),
            front,
            setup.desk.clone(),
        ));
        Self {
            log: Log::new(access.book.clone(), access.clone(), logged),
            setup,
            access,
            name,
            agent: Arc::default(),
            names: Arc::default(),
            follow: Mutex::default(),
            closed: tokio::sync::OnceCell::new(),
        }
    }

    fn agent(&self) -> Result<&Agent> {
        self.agent
            .get()
            .ok_or_else(|| "the build container does not run".into())
    }

    async fn open_log(&self) -> Result<()> {
        let Order {
            group,
            stream,
            role,
            ..
        } = &self.access.order;
        if group.is_empty() {
            return Ok(());
        }
        // The group may exist, and the role may be unable to create one.
        let input = json!({"logGroupName": group});
        let _ = self.access.call("logs", "CreateLogGroup", input).await;
        let input = json!({"logGroupName": group, "logStreamName": stream});
        let opened = self.access.call("logs", "CreateLogStream", input).await;
        opened.map(|_| ()).map_err(|error| Failure::denied(format!(
            "the service role {role} does not allow AWS CodeBuild to create Amazon CloudWatch Logs log streams: {error}"
        )))
    }

    /// Start the container and the log. Returns the environment that AWS
    /// clients in the container need.
    async fn start(&self) -> Result<Environment> {
        let (order, front) = (&self.access.order, &self.access.front);
        self.access.role().await?;
        self.open_log().await?;
        let token = random()?;
        self.access.hide(&token);
        let credentials = Arc::new(Credentials {
            access: self.access.clone(),
            token: token.clone(),
        });
        let mut ports = vec![front.port, 0];
        let mut targets = vec![
            Target::Address(front.address),
            Target::Service(credentials, None),
        ];
        let mut ca = front.ca.clone();
        let mut arguments: Vec<String> = ["run", "--interactive", "--rm", "--pull=never", "--name"]
            .map(String::from)
            .into();
        arguments.extend([
            self.name.clone(),
            "--network".into(),
            self.setup.network.clone(),
            "--user".into(),
            "0".into(),
        ]);
        let places = places::of(&self.setup, order, &self.names).await?;
        if order.privileged {
            arguments.extend(["--privileged", "--volume", "/var/lib/docker"].map(String::from));
        }
        if !places.services.is_empty() {
            let now = self.setup.desk.now().unix_timestamp_nanos();
            let (authority, tls) =
                certificate::create(&places.certified(), now).map_err(|e| e.to_string())?;
            ca += &authority;
            for (port, service) in &places.services {
                ports.push(*port);
                targets.push(Target::Service(service.clone(), Some(tls.clone())));
            }
            for name in &places.names {
                arguments.extend(["--add-host".into(), format!("{name}:127.0.0.1")]);
            }
        }
        let image = self.setup.image(&order.image).await?;
        arguments.extend(["--entrypoint".into(), "node".into(), image]);
        arguments.extend(["-e".into(), SOURCE.into()]);
        let command = self.setup.engine.command(arguments);
        let agent = Agent::start(command, Arc::new(self.log.clone()), targets)?;
        let _ = self.agent.set(agent);
        let agent = self.agent()?;
        let browser = openssl::base64::encode_block(&browser::trust(&ca)?);
        let open = agent.configure(&ports, &ca, browser).await?;
        if !places.zones.is_empty()
            && let Some(web) = ports.iter().position(|port| *port == 443)
        {
            self.follow(web);
        }
        if order.privileged {
            self.start_docker().await?;
        }
        let region = &order.region;
        let mut env: BTreeMap<String, String> = [
            ("AWS_REGION", region.clone()),
            ("AWS_DEFAULT_REGION", region.clone()),
            (
                "AWS_ENDPOINT_URL",
                format!("https://127.0.0.1:{}", front.port),
            ),
            (
                "AWS_CONTAINER_CREDENTIALS_FULL_URI",
                format!("http://127.0.0.1:{}/role", open[1]),
            ),
            ("AWS_CONTAINER_AUTHORIZATION_TOKEN", token),
            ("AWS_EC2_METADATA_DISABLED", "true".into()),
            ("AWS_PAGER", String::new()),
            // The simulator reads whole requests, without checksum trailers.
            ("AWS_REQUEST_CHECKSUM_CALCULATION", "when_required".into()),
            ("AWS_RESPONSE_CHECKSUM_VALIDATION", "when_required".into()),
        ]
        .map(|(name, value)| (name.to_owned(), value))
        .into();
        for name in [
            "AWS_CA_BUNDLE",
            "NODE_EXTRA_CA_CERTS",
            "SSL_CERT_FILE",
            "CURL_CA_BUNDLE",
            "REQUESTS_CA_BUNDLE",
            "GIT_SSL_CAINFO",
        ] {
            env.insert(name.into(), BUNDLE.into());
        }
        Ok(env)
    }

    /// Lead the addresses of the account to the service on port `web` as they
    /// appear.
    fn follow(&self, web: usize) {
        let (names, agent) = (self.names.clone(), self.agent.clone());
        let routes = self.setup.routes.clone();
        let task = tokio::spawn(async move {
            let learn = |new: Vec<String>| {
                let agent = agent.clone();
                async move {
                    if let Some(agent) = agent.get() {
                        agent.serve(&new, web).await;
                    }
                }
            };
            names.follow(&*routes, learn).await;
        });
        *crate::log::lock(&self.follow) = Some(task.abort_handle());
    }

    async fn start_docker(&self) -> Result<()> {
        let env = Environment::from([("SSL_CERT_FILE".into(), BUNDLE.into())]);
        let agent = self.agent()?;
        match agent.run("/bin/sh", DOCKER, Some(&env), false).await?.0 {
            0 => {}
            3 => {
                let text = "[Container] The local image has no Docker daemon";
                self.log.line(text).await;
            }
            _ => {
                return Err(Failure::client(
                    "the Docker daemon of the build image does not start",
                ));
            }
        }
        Ok(())
    }

    fn tell(&self, text: &str, done: bool) {
        let order = &self.access.order;
        let uuid = order.uuid();
        let short = uuid.get(..8).unwrap_or(uuid);
        let name = format!("Build {} {short}", order.project);
        self.setup.routes.progress(&name, text, done);
    }

    /// Serve the addresses of the account in front of the mapped hosts.
    fn in_front(names: &Arc<Names>, next: Arc<dyn crate::service::Handler>) -> Or {
        Or {
            names: names.clone(),
            next,
        }
    }
}

impl run::Host for Host {
    async fn open(&self) -> Result<Environment> {
        self.start().await
    }

    fn hide(&self, value: &str) {
        self.access.hide(value);
    }

    async fn object(&self, bucket: &str, key: &str) -> Result<Vec<u8>> {
        self.access.read(bucket, key).await
    }

    async fn store(
        &self,
        bucket: &str,
        key: &str,
        data: &[u8],
        metadata: &BTreeMap<&str, String>,
    ) -> Result<()> {
        self.access.store(bucket, key, data, metadata).await
    }

    async fn parameter(&self, name: &str) -> Result<String> {
        self.access.parameter(name).await
    }

    async fn secret(&self, id: &str, stage: &str, version: &str) -> Result<String> {
        self.access.secret(id, stage, version).await
    }

    async fn allows(&self, action: &str, resource: &str) -> Result<()> {
        self.access.allows(action, resource).await
    }

    async fn log(&self, line: &str) {
        self.log.line(line).await;
    }

    async fn place(&self, files: &[File]) -> Result<()> {
        self.agent()?.place(files).await
    }

    /// Run a script in the shell that the commands of the build share.
    async fn share(&self, shell: &str, script: &str, env: Option<&Environment>) -> Result<i32> {
        let code = self.agent()?.share(shell, script, env).await;
        self.log.flush().await;
        code
    }

    /// Run a script in a shell of its own and return what it prints.
    async fn run(&self, shell: &str, script: &str) -> Result<(i32, Vec<u8>)> {
        let answer = self.agent()?.run(shell, script, None, true).await;
        self.log.flush().await;
        answer
    }

    /// Read a directory of the container as a TAR archive whose names are
    /// relative to it.
    async fn files<T: Send + 'static>(
        &self,
        directory: &str,
        read: impl FnOnce(&mut dyn Read) -> Result<T> + Send + 'static,
    ) -> Result<T> {
        let source = format!("{}:{directory}/.", self.name);
        files::read(self.setup.engine.command(["cp", &source, "-"]), read).await
    }

    /// Remove the container. Returns when the engine has done so.
    async fn close(&self) {
        self.closed
            .get_or_init(|| async {
                if let Some(follow) = crate::log::lock(&self.follow).take() {
                    follow.abort();
                }
                if let Some(agent) = self.agent.get() {
                    agent.close();
                    let arguments = ["rm", "--force", "--volumes", &self.name];
                    let mut remove = self.setup.engine.command(arguments);
                    let removed = async {
                        let _ = remove.status().await;
                        agent.wait().await;
                    };
                    if tokio::time::timeout(WAIT, removed).await.is_err() {
                        agent.kill();
                    }
                }
                self.log.close().await;
            })
            .await;
    }

    fn reached(&self, phase: &str) {
        self.tell(&format!("phase {phase}"), false);
    }

    fn ended(&self, status: &str, message: &str) {
        let mut text = status.to_owned();
        if !message.is_empty() {
            let message = crate::log::lock(&self.access.book).mask(message);
            text = format!("{text}, because {message}");
        }
        self.tell(&text, true);
    }
}
