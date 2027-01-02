//! Per-listener SDK files and HTTPS identity for standalone loopback use.
//! Keep the private keys in memory. Only the public CA is written to disk.
use anyhow::{Result, ensure};
#[cfg(unix)]
use std::os::unix::fs::{DirBuilderExt, OpenOptionsExt};
use std::{
    fs,
    io::{self, Write},
    net::{Ipv4Addr, SocketAddr},
    path::{Path, PathBuf},
};

use openssl::ssl::{Ssl, SslAcceptor as TlsAcceptor, SslMethod, SslVersion};
use std::{pin::Pin, time::Duration};
use tenka_simulator::NativeHost;
use tokio::io::{AsyncRead, AsyncWrite};
use tokio_openssl::SslStream;

pub(crate) struct Profile<Guest> {
    pub(crate) acceptor: TlsAcceptor,
    /// It goes before `files`, which remove the directory.
    guest: Guest,
    files: Files,
}

impl<Guest> Profile<Guest> {
    /// `prepare` runs in the new directory before its own files appear. Its result
    /// removes what it put there when it is dropped, also when the start fails.
    pub(crate) fn create(
        path: &Path,
        addr: SocketAddr,
        token: &str,
        identity: &Identity,
        prepare: impl FnOnce(&Path) -> Result<Guest>,
    ) -> Result<Self> {
        ensure!(
            addr.ip() == Ipv4Addr::LOCALHOST,
            "SDK profile requires 127.0.0.1"
        );
        ensure!(
            tenka_sim_rules::access::operator_token(token),
            "SDK profile requires a URL-safe operator token"
        );
        let mut files = Files::create(path)?;
        let guest = prepare(path)?;
        let endpoint = format!("https://{addr}");
        files.write("ca.pem", &identity.authority)?;
        files.write(
            "emulator_credentials",
            &format!(
                "[default]\naws_access_key_id = TCSIMOPERATOR\naws_secret_access_key = {token}\n"
            ),
        )?;
        files.write("config", &format!(
            "[default]\nregion = us-east-1\nendpoint_url = {endpoint}\nrequest_checksum_calculation = when_required\ns3 =\n    addressing_style = path\n    payload_signing_enabled = true\n"
        ))?;
        // Consumers poll this marker. Publish it last.
        files.write("endpoint", &format!("{endpoint}\n"))?;
        Ok(Self {
            acceptor: identity.simulator.clone(),
            guest,
            files,
        })
    }

    pub(crate) fn close(self) -> io::Result<()> {
        let Self {
            guest, mut files, ..
        } = self;
        drop(guest);
        files.cleanup()
    }
}

// Track only files we actually created. Never recursively delete the directory.
struct Files {
    dir: PathBuf,
    created: Vec<PathBuf>,
    closed: bool,
}

impl Files {
    #[expect(clippy::disallowed_types, reason = "native SDK private directory")]
    fn create(path: &Path) -> io::Result<Self> {
        let mut builder = fs::DirBuilder::new();
        #[cfg(unix)]
        builder.mode(0o700);
        builder.create(path)?;
        Ok(Self {
            dir: path.to_owned(),
            created: Vec::new(),
            closed: false,
        })
    }

    #[expect(clippy::disallowed_types, reason = "native SDK private file")]
    fn write(&mut self, name: &'static str, contents: &str) -> io::Result<()> {
        let path = self.dir.join(name);
        let mut options = fs::OpenOptions::new();
        options.create_new(true).write(true);
        #[cfg(unix)]
        options.mode(0o600);
        let mut file = options.open(&path)?;
        self.created.push(path);
        file.write_all(contents.as_bytes())?;
        file.sync_all()
    }

    #[expect(
        clippy::disallowed_methods,
        reason = "native SDK cleanup on shutdown and errors"
    )]
    fn cleanup(&mut self) -> io::Result<()> {
        if self.closed {
            return Ok(());
        }
        self.closed = true;
        let mut result = Ok(());
        for path in self.created.drain(..).rev() {
            if let Err(err) = fs::remove_file(path)
                && err.kind() != io::ErrorKind::NotFound
            {
                result = result.and(Err(err));
            }
        }
        result.and(fs::remove_dir(&self.dir))
    }
}

impl Drop for Files {
    fn drop(&mut self) {
        let _ = self.cleanup();
    }
}

/// What one run shows over HTTPS. The SDK profile trusts a fresh authority for one
/// day, and nobody keeps the key of the authority.
pub(crate) struct Identity {
    /// In PEM.
    pub(crate) authority: String,
    simulator: TlsAcceptor,
    /// For every other listener on 127.0.0.1.
    pub(crate) beside: TlsAcceptor,
}

impl Identity {
    pub(crate) fn create() -> Result<Self> {
        let day = Duration::from_secs(86400);
        let (authority, leaves) = crate::identity::issue(&NativeHost::default(), 2, day)?;
        let acceptor = |leaf: &crate::identity::Leaf| {
            let mut tls = TlsAcceptor::mozilla_intermediate_v5(SslMethod::tls_server())?;
            tls.set_min_proto_version(Some(SslVersion::TLS1_2))?;
            leaf.acceptor(tls)
        };
        Ok(Self {
            authority,
            simulator: acceptor(&leaves[0])?,
            beside: acceptor(&leaves[1])?,
        })
    }
}

pub(crate) trait Transport: AsyncRead + AsyncWrite + Unpin + Send {}
impl<T: AsyncRead + AsyncWrite + Unpin + Send> Transport for T {}

// Only the listener selects TLS. A failed handshake closes this connection.
pub(crate) async fn stream(
    socket: impl Transport + 'static,
    tls: Option<TlsAcceptor>,
) -> Result<Box<dyn Transport>> {
    let Some(tls) = tls else {
        return Ok(Box::new(socket));
    };
    let mut stream = SslStream::new(Ssl::new(tls.context())?, socket)?;
    tokio::time::timeout(Duration::from_secs(5), Pin::new(&mut stream).accept()).await??;
    Ok(Box::new(stream))
}

#[cfg(test)]
#[expect(
    clippy::disallowed_methods,
    reason = "test only the contents of a fresh temporary SDK directory"
)]
mod tests {
    use super::*;
    use openssl::{
        ssl::SslConnector,
        x509::{X509, store::X509StoreBuilder},
    };
    use tokio::net::{TcpListener, TcpStream};

    #[tokio::test]
    async fn temporary_profile() -> Result<()> {
        let temp = tempfile::tempdir()?;
        let dir = temp.path().join("sdk");
        let listener = TcpListener::bind("127.0.0.1:0").await?;
        let addr = listener.local_addr()?;
        let token = "a".repeat(32);
        let identity = Identity::create()?;
        let create = |token: &str| Profile::create(&dir, addr, token, &identity, |_| Ok(()));
        assert!(create(&format!("{token}\n")).is_err());
        assert!(!dir.try_exists()?);
        let profile = create(&token)?;
        assert!(create(&token).is_err());
        #[cfg(unix)]
        {
            use std::os::unix::fs::PermissionsExt;
            assert_eq!(dir.metadata()?.permissions().mode() & 0o777, 0o700);
            for name in ["endpoint", "config", "ca.pem", "emulator_credentials"] {
                assert_eq!(
                    dir.join(name).metadata()?.permissions().mode() & 0o777,
                    0o600
                );
            }
        }
        let endpoint = format!("https://{addr}\n");
        assert_eq!(fs::read_to_string(dir.join("endpoint"))?, endpoint);
        assert!(fs::read_to_string(dir.join("config"))?.contains(&endpoint));
        assert!(
            fs::read_to_string(dir.join("emulator_credentials"))?
                .ends_with(&format!("= {token}\n"))
        );

        let mut roots = X509StoreBuilder::new()?;
        roots.add_cert(X509::from_pem(&fs::read(dir.join("ca.pem"))?)?)?;
        let mut client = SslConnector::builder(SslMethod::tls_client())?;
        client.set_cert_store(roots.build());
        client.set_max_proto_version(Some(SslVersion::TLS1_2))?;
        let tls = client.build().configure()?.into_ssl("127.0.0.1")?;
        let mut peer = SslStream::new(tls, TcpStream::connect(addr).await?)?;
        let (socket, _) = listener.accept().await?;
        let (server, client) = tokio::join!(
            stream(socket, Some(profile.acceptor.clone())),
            Pin::new(&mut peer).connect(),
        );
        drop(server?);
        client?;
        profile.close()?;
        assert!(!dir.try_exists()?);

        // A failed startup (for instance a closed stdout) drops the guard. The files of
        // a guest go first.
        struct Guest(PathBuf);
        impl Drop for Guest {
            fn drop(&mut self) {
                fs::remove_file(&self.0).unwrap();
            }
        }
        let host = |_: &Path| {
            let file = dir.join("guest");
            fs::write(&file, "")?;
            Ok(Guest(file))
        };
        drop(Profile::create(&dir, addr, &token, &identity, host)?);
        assert!(!dir.try_exists()?);
        Profile::create(&dir, addr, &token, &identity, host)?.close()?;
        assert!(!dir.try_exists()?);
        let mut files = Files::create(&dir)?;
        files.write("ca.pem", "temporary")?;
        fs::write(dir.join("endpoint"), "other")?;
        assert!(files.write("endpoint", "must not replace").is_err());
        drop(files);
        assert!(!dir.join("ca.pem").try_exists()?);
        assert_eq!(fs::read_to_string(dir.join("endpoint"))?, "other");
        Ok(())
    }
}
