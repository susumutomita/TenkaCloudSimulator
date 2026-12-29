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

use openssl::{
    asn1::Asn1Time,
    bn::BigNum,
    ec::{EcGroup, EcKey},
    hash::MessageDigest,
    nid::Nid,
    pkey::{PKey, Private},
    ssl::{Ssl, SslAcceptor as TlsAcceptor, SslMethod, SslVersion},
    x509::{
        X509, X509Builder, X509Name,
        extension::{
            AuthorityKeyIdentifier, BasicConstraints, ExtendedKeyUsage, KeyUsage,
            SubjectAlternativeName, SubjectKeyIdentifier,
        },
    },
};
use std::{pin::Pin, time::Duration};
use tenka_simulator::{Host, NativeHost};
use tokio::io::{AsyncRead, AsyncWrite};
use tokio_openssl::SslStream;

pub(crate) struct Profile {
    pub(crate) acceptor: TlsAcceptor,
    files: Files,
}

impl Profile {
    pub(crate) fn create(path: &Path, addr: SocketAddr, token: &str) -> Result<Self> {
        ensure!(
            addr.ip() == Ipv4Addr::LOCALHOST,
            "SDK profile requires 127.0.0.1"
        );
        ensure!(
            tenka_sim_rules::access::operator_token(token),
            "SDK profile requires a URL-safe operator token"
        );
        let (ca, acceptor) = identity()?;
        let mut files = Files::create(path)?;
        let endpoint = format!("https://{addr}");
        files.write("ca.pem", &ca)?;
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
        Ok(Self { acceptor, files })
    }

    pub(crate) fn close(mut self) -> io::Result<()> {
        self.files.cleanup()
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

fn identity() -> Result<(String, TlsAcceptor)> {
    // cmd/simulator/local_identity_transport.go localSSOTLSFor: fresh P-256
    // CA and key per listener. The profile trusts this CA for one day.
    let host = NativeHost::default();
    let now = host.unix_millis().div_euclid(1000);
    let start = Asn1Time::from_unix(now - 60)?;
    let end = Asn1Time::from_unix(now + 86400)?;
    let curve = EcGroup::from_curve_name(Nid::X9_62_PRIME256V1)?;
    let certificate = |name: &str, issuer: Option<&X509>| -> Result<(X509Builder, PKey<Private>)> {
        let key = PKey::from_ec_key(EcKey::generate(&curve)?)?;
        let mut subject = X509Name::builder()?;
        subject.append_entry_by_nid(Nid::COMMONNAME, name)?;
        let subject = subject.build();
        let mut bytes = [0; 16];
        host.random(&mut bytes).map_err(anyhow::Error::msg)?;
        let mut serial = BigNum::from_slice(&bytes)?;
        serial.add_word(1)?;
        let serial = serial.to_asn1_integer()?;
        let mut cert = X509::builder()?;
        cert.set_version(2)?;
        cert.set_serial_number(&serial)?;
        cert.set_subject_name(&subject)?;
        cert.set_issuer_name(issuer.map_or(subject.as_ref(), |ca| ca.subject_name()))?;
        cert.set_pubkey(&key)?;
        cert.set_not_before(&start)?;
        cert.set_not_after(&end)?;
        Ok((cert, key))
    };
    let (mut root, signer) = certificate("TenkaCloudSimulator ephemeral local SSO", None)?;
    root.append_extension(BasicConstraints::new().critical().ca().pathlen(0).build()?)?;
    root.append_extension(KeyUsage::new().critical().key_cert_sign().build()?)?;
    let id = SubjectKeyIdentifier::new().build(&root.x509v3_context(None, None))?;
    root.append_extension(id)?;
    root.sign(&signer, MessageDigest::sha256())?;
    let root = root.build();

    let (mut leaf, key) = certificate("TenkaCloudSimulator loopback", Some(&root))?;
    leaf.append_extension(KeyUsage::new().critical().digital_signature().build()?)?;
    leaf.append_extension(ExtendedKeyUsage::new().server_auth().build()?)?;
    let ctx = leaf.x509v3_context(Some(&root), None);
    let id = AuthorityKeyIdentifier::new().keyid(true).build(&ctx)?;
    let san = SubjectAlternativeName::new().ip("127.0.0.1").build(&ctx)?;
    leaf.append_extension(id)?;
    leaf.append_extension(san)?;
    leaf.sign(&signer, MessageDigest::sha256())?;

    let mut tls = TlsAcceptor::mozilla_intermediate_v5(SslMethod::tls_server())?;
    tls.set_min_proto_version(Some(SslVersion::TLS1_2))?;
    tls.set_certificate(&leaf.build())?;
    tls.set_private_key(&key)?;
    tls.check_private_key()?;
    Ok((String::from_utf8(root.to_pem()?)?, tls.build()))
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
    use openssl::{ssl::SslConnector, x509::store::X509StoreBuilder};
    use tokio::net::{TcpListener, TcpStream};

    #[tokio::test]
    async fn temporary_profile() -> Result<()> {
        let temp = tempfile::tempdir()?;
        let dir = temp.path().join("sdk");
        let listener = TcpListener::bind("127.0.0.1:0").await?;
        let addr = listener.local_addr()?;
        let token = "a".repeat(32);
        assert!(Profile::create(&dir, addr, &format!("{token}\n")).is_err());
        assert!(!dir.try_exists()?);
        let profile = Profile::create(&dir, addr, &token)?;
        assert!(Profile::create(&dir, addr, &token).is_err());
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

        // A failed startup (for instance a closed stdout) drops the guard.
        drop(Profile::create(&dir, addr, &token)?);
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
