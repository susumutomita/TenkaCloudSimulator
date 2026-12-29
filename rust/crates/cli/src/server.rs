use anyhow::{Result, bail, ensure};
use http_body_util::{BodyExt, Full, Limited};
use hyper::{
    Request, Response,
    body::{Bytes, Incoming},
    server::conn::http1,
    service::service_fn,
};
use hyper_util::rt::{TokioIo, TokioTimer};
use std::{
    io::{Read, Write},
    path::Path,
    sync::Arc,
    time::Duration,
};
use tenka_simulator::{Host, NativeHost, Simulator, schema};
use tenkacloud_simulator::Options;
use tokio::{net::TcpListener, task::JoinSet};

#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "native CLI operator token file"
)]
fn operator_token(path: &Path, host: &dyn Host) -> Result<String> {
    use std::fs::OpenOptions;
    let mut create = OpenOptions::new();
    create.write(true).create_new(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        create.mode(0o600);
    }
    match create.open(path) {
        Ok(mut file) => {
            let mut bytes = [0; 32];
            host.random(&mut bytes).map_err(anyhow::Error::msg)?;
            let token = bytes.iter().map(|b| format!("{b:02x}")).collect::<String>();
            writeln!(file, "{token}")?;
            Ok(token)
        }
        Err(e) if e.kind() == std::io::ErrorKind::AlreadyExists => {
            const INVALID: &str =
                "token file must be a regular private file (0600) of at most 512 bytes";
            ensure!(path.symlink_metadata()?.is_file(), INVALID);
            let mut options = OpenOptions::new();
            options.read(true);
            #[cfg(unix)]
            {
                use std::os::unix::fs::OpenOptionsExt;
                options.custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK);
            }
            let file = options.open(path)?;
            let meta = file.metadata()?;
            ensure!(meta.is_file() && meta.len() <= 512, INVALID);
            #[cfg(unix)]
            {
                use std::os::unix::fs::PermissionsExt;
                ensure!(meta.permissions().mode() & 0o077 == 0, INVALID);
            }
            let mut text = String::new();
            file.take(513).read_to_string(&mut text)?;
            ensure!(text.len() <= 512, INVALID);
            let token = text.trim();
            ensure!(
                (32..=256).contains(&token.len()),
                "invalid operator token file length"
            );
            Ok(token.to_owned())
        }
        Err(e) => Err(e.into()),
    }
}

async fn dispatch(
    sim: Arc<Simulator<NativeHost>>,
    req: Request<Incoming>,
) -> Result<Response<Full<Bytes>>, std::convert::Infallible> {
    let (parts, body) = req.into_parts();
    let result =
        tokio::time::timeout(Duration::from_secs(30), Limited::new(body, 4096).collect()).await;
    let response = match result {
        Ok(Ok(body)) => sim.handle(Request::from_parts(parts, body.to_bytes().to_vec())),
        other => {
            let mut reply = Response::default();
            *reply.status_mut() = if other.is_err() {
                hyper::StatusCode::REQUEST_TIMEOUT
            } else {
                hyper::StatusCode::PAYLOAD_TOO_LARGE
            };
            reply
        }
    };
    Ok(response.map(|body| Full::new(Bytes::from(body))))
}

async fn shutdown() -> Result<()> {
    #[cfg(unix)]
    {
        use tokio::signal::unix::{SignalKind, signal};
        let mut term = signal(SignalKind::terminate())?;
        tokio::select! {r=tokio::signal::ctrl_c()=>r?,_=term.recv()=>{}}
    }
    #[cfg(not(unix))]
    tokio::signal::ctrl_c().await?;
    Ok(())
}

#[tokio::main]
pub async fn run(opts: Options) -> Result<()> {
    ensure!(
        opts.command().is_empty(),
        "unsupported command: {}",
        opts.command()
    );
    for name in opts.supplied_names() {
        if !matches!(name, "listen" | "token-file" | "state") {
            bail!("unsupported startup option: --{name}")
        }
    }
    let address = opts
        .get("listen")
        .unwrap()
        .parse::<std::net::SocketAddr>()?;
    ensure!(
        address.ip().to_canonical().is_loopback(),
        "non-loopback binding requires --allow-remote; use a trusted authenticated host proxy"
    );
    let listener = TcpListener::bind(address).await?;
    let addr = listener.local_addr()?;
    let state = schema::open(
        Path::new(opts.get("state").unwrap()),
        &schema::Options::default(),
    )
    .map_err(anyhow::Error::from_boxed)?;
    let host = NativeHost::default();
    let path = opts.get("token-file").unwrap();
    let token = operator_token(Path::new(path), &host)?;
    let sim = Arc::new(Simulator::new(host, &token, state).map_err(anyhow::Error::msg)?);
    writeln!(
        std::io::stdout(),
        "Operator token file: {path} (never share with participants)\nSign in using the operator token saved in that file.\nTenkaCloud Simulator · independent local simulation\nConsole http://{addr}/_simulator/console/\nAWS simulation endpoint http://{addr}"
    )?;
    let mut workers = JoinSet::new();
    let stop = shutdown();
    tokio::pin!(stop);
    let (close, _) = tokio::sync::watch::channel(false);
    loop {
        tokio::select! {
            result=&mut stop=>{result?;break}
            _=workers.join_next(),if !workers.is_empty()=>{}
            socket=listener.accept(),if workers.len()<1024=>{
                let (socket,_)=socket?;
                let sim=sim.clone();
                let mut closing=close.subscribe();
                workers.spawn(async move {
                    let mut server=http1::Builder::new();
                    server.timer(TokioTimer::new()).header_read_timeout(Duration::from_secs(5)).max_buf_size(32<<10);
                    let connection=server.serve_connection(TokioIo::new(socket),service_fn(move|req|dispatch(sim.clone(),req)));
                    tokio::pin!(connection);
                    tokio::select!{
                        _=&mut connection=>{}
                        _=closing.changed()=>{connection.as_mut().graceful_shutdown();let _=connection.await;}
                    }
                });
            }
        }
    }
    drop(listener);
    close.send_replace(true);
    let _ = tokio::time::timeout(Duration::from_secs(8), async {
        while workers.join_next().await.is_some() {}
    })
    .await;
    workers.shutdown().await;
    Ok(())
}
