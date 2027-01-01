//! The files in the directory of the SDK profile that let a browser or curl reach the
//! local services by their names in AWS, and the certificate for these names.
#![expect(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "the private files of a native program"
)]
use super::{
    entra::SignInPages,
    inventory::{APIS, SIGN_IN},
    names::ZONE,
};
use crate::clock;
use anyhow::Result;
use base64::{Engine, prelude::BASE64_STANDARD};
use openssl::{
    asn1::Asn1Time,
    bn::BigNum,
    ec::{EcGroup, EcKey},
    hash::MessageDigest,
    nid::Nid,
    pkey::{HasPublic, PKey, PKeyRef, Private},
    ssl::{SslAcceptor, SslAcceptorBuilder, SslMethod, SslVersion},
    x509::{
        X509, X509NameBuilder,
        extension::{BasicConstraints, ExtendedKeyUsage, KeyUsage, SubjectAlternativeName},
    },
};
use sha2::{Digest, Sha256};
use std::{fs, io::Write, net::SocketAddr, path::Path};

/// A program for the operator that uses the other files.
pub const OPEN: &str = "open-browser";
const OPEN_BROWSER: &[u8] = include_bytes!("../../../../../cmd/simulator/open-browser.sh");

const FILES: [&str; 6] = [
    ".curlrc",
    "browser.pem",
    "browser-rules",
    "browser-pins",
    "browser-pages",
    OPEN,
];

pub type Key = PKey<Private>;

pub fn new_key() -> Result<Key> {
    let curve = EcGroup::from_curve_name(Nid::X9_62_PRIME256V1)?;
    Ok(PKey::from_ec_key(EcKey::generate(&curve)?)?)
}

/// The pin of a public key, which a browser compares with the one of a server.
pub fn pin(key: &PKeyRef<impl HasPublic>) -> Result<String> {
    Ok(BASE64_STANDARD.encode(Sha256::digest(key.public_key_to_der()?)))
}

/// A certificate for these names, or for 127.0.0.1 without one. The server has no
/// authority that could sign others. Only this certificate is pinned in the private
/// client configuration.
pub fn certificate(key: &Key, names: &[String]) -> Result<X509> {
    let now = clock::now().unix_timestamp();
    let mut subject = X509NameBuilder::new()?;
    subject.append_entry_by_nid(Nid::COMMONNAME, "TenkaCloud isolated local services")?;
    let subject = subject.build();
    let mut random = [0; 16];
    openssl::rand::rand_bytes(&mut random)?;
    let mut serial = BigNum::from_slice(&random)?;
    serial.add_word(1)?;
    let mut made = X509::builder()?;
    made.set_version(2)?;
    made.set_serial_number(&*serial.to_asn1_integer()?)?;
    made.set_subject_name(&subject)?;
    made.set_issuer_name(&subject)?;
    made.set_pubkey(key)?;
    made.set_not_before(&*Asn1Time::from_unix(now - 60)?)?;
    made.set_not_after(&*Asn1Time::from_unix(now + 8 * 3600)?)?;
    made.append_extension(KeyUsage::new().critical().digital_signature().build()?)?;
    made.append_extension(ExtendedKeyUsage::new().server_auth().build()?)?;
    made.append_extension(BasicConstraints::new().critical().build()?)?;
    let mut alternatives = SubjectAlternativeName::new();
    for name in names {
        alternatives.dns(name);
    }
    if names.is_empty() {
        alternatives.ip("127.0.0.1");
    }
    let alternatives = alternatives.build(&made.x509v3_context(None, None))?;
    made.append_extension(alternatives)?;
    made.sign(key, MessageDigest::sha256())?;
    Ok(made.build())
}

pub fn tls() -> Result<SslAcceptorBuilder> {
    let mut tls = SslAcceptor::mozilla_intermediate_v5(SslMethod::tls_server())?;
    tls.set_min_proto_version(Some(SslVersion::TLS1_2))?;
    Ok(tls)
}

/// The server side with this certificate.
pub fn acceptor(key: &Key, certificate: &X509) -> Result<SslAcceptor> {
    let mut tls = tls()?;
    tls.set_certificate(certificate)?;
    tls.set_private_key(key)?;
    Ok(tls.build())
}

/// What a client has to know.
#[derive(Clone, Debug)]
pub struct Settings {
    pub names: Vec<String>,
    pub pages: Vec<String>,
    /// The listener for the names.
    pub address: SocketAddr,
    /// The one that leads to public hosts.
    pub outside: Option<SocketAddr>,
    /// The authorities and the pins of the listeners that do not change.
    pub authorities: String,
    pub pins: String,
    /// The certificate for the names, if there are any.
    pub certificate: Option<X509>,
    pub entra: SignInPages,
}

impl Settings {
    /// Gives the names to the listener for them, and every other name to the one that
    /// leads outside, if there is one.
    fn curl(&self) -> String {
        let mut text = String::new();
        for name in &self.names {
            text += &format!("connect-to = \"{name}:443:{}\"\n", self.address);
        }
        let mut direct = vec!["127.0.0.1"];
        direct.extend(self.names.iter().map(String::as_str));
        text + &format!(
            "noproxy = \"{}\"\nconnect-to = \"127.0.0.1::127.0.0.1:\"\nconnect-to = \"::127.0.0.1:1\"\n",
            direct.join(",")
        )
    }

    fn rules(&self) -> String {
        let names = self.names.iter().map(String::as_str);
        // A browser reads its rules once, and most names appear after its start. The
        // listener refuses those that no local resource has.
        let zones = [APIS, SIGN_IN, ZONE].map(|zone| format!("*.{}", zone.trim_start_matches('.')));
        let mut rules: Vec<_> = names
            .chain(zones.iter().map(String::as_str))
            .map(|name| format!("MAP {name}:443 {}", self.address))
            .collect();
        if let Some(outside) = self.outside {
            rules.push(format!("MAP *:443 {outside}"));
        }
        // Unknown names fail closed. Numeric loopback connections stay as they are.
        rules.extend(["MAP * ~NOTFOUND".into(), "EXCLUDE 127.0.0.1".into()]);
        rules.join(", ")
    }

    pub fn publish(&self, directory: &Path) -> Result<()> {
        let (mut bundle, mut pins) = (self.authorities.clone(), self.pins.clone());
        if let Some(certificate) = &self.certificate {
            bundle += std::str::from_utf8(&certificate.to_pem()?)?;
            pins = format!("{pins},{}", pin(&*certificate.public_key()?)?);
        }
        bundle += &self.entra.authority;
        if !self.entra.pins.is_empty() {
            pins = format!("{pins},{}", self.entra.pins);
        }
        let pages = self.pages.join("\n") + "\n";
        let (rules, curl) = (self.rules(), self.curl());
        for (name, data) in [
            ("browser.pem", bundle.as_bytes()),
            ("browser-rules", rules.as_bytes()),
            ("browser-pins", pins.as_bytes()),
            ("browser-pages", pages.as_bytes()),
            (OPEN, OPEN_BROWSER),
            (".curlrc", curl.as_bytes()),
        ] {
            write(directory, name, data)?;
        }
        Ok(())
    }
}

/// Puts a private file in the place of an earlier one at once.
pub fn write(directory: &Path, name: &str, data: &[u8]) -> Result<()> {
    let next = directory.join(format!(".next-{name}"));
    let _ = fs::remove_file(&next);
    let mut options = fs::OpenOptions::new();
    options.write(true).create_new(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(if name == OPEN { 0o700 } else { 0o600 });
    }
    let written = options
        .open(&next)
        .and_then(|mut file| file.write_all(data))
        .and_then(|()| fs::rename(&next, directory.join(name)));
    if written.is_err() {
        let _ = fs::remove_file(&next);
    }
    Ok(written?)
}

/// Whether nobody else can read or change what is in a directory.
pub fn is_private(directory: &Path) -> bool {
    let Ok(info) = fs::symlink_metadata(directory) else {
        return false;
    };
    #[cfg(unix)]
    let open = {
        use std::os::unix::fs::PermissionsExt;
        info.permissions().mode() & 0o077 != 0
    };
    #[cfg(not(unix))]
    let open = false;
    info.is_dir() && !open
}

pub fn remove(directory: &Path, names: &[&str]) {
    for name in names {
        let _ = fs::remove_file(directory.join(name));
    }
}

pub fn remove_all(directory: &Path) {
    remove(directory, &FILES);
}

#[test]
fn the_rules_close_every_name_that_is_not_local() {
    let directory = tempfile::tempdir().unwrap();
    let key = new_key().unwrap();
    let names = vec!["ea1.cloudfront.net".to_owned()];
    let mut settings = Settings {
        certificate: Some(certificate(&key, &names).unwrap()),
        names,
        pages: vec!["https://ea1.cloudfront.net/".into()],
        address: "127.0.0.1:4711".parse().unwrap(),
        outside: None,
        authorities: "authority\n".into(),
        pins: "viewer".into(),
        entra: SignInPages::default(),
    };
    settings.publish(directory.path()).unwrap();
    let read = |name: &str| fs::read_to_string(directory.path().join(name)).unwrap();
    assert_eq!(
        read("browser-rules"),
        "MAP ea1.cloudfront.net:443 127.0.0.1:4711, \
         MAP *.execute-api.us-east-1.amazonaws.com:443 127.0.0.1:4711, \
         MAP *.auth.us-east-1.amazoncognito.com:443 127.0.0.1:4711, \
         MAP *.cloudfront.net:443 127.0.0.1:4711, MAP * ~NOTFOUND, EXCLUDE 127.0.0.1"
    );
    assert_eq!(
        read(".curlrc"),
        "connect-to = \"ea1.cloudfront.net:443:127.0.0.1:4711\"\nnoproxy = \"127.0.0.1,ea1.cloudfront.net\"\nconnect-to = \"127.0.0.1::127.0.0.1:\"\nconnect-to = \"::127.0.0.1:1\"\n"
    );
    let own = pin(&key).unwrap();
    assert_eq!(read("browser-pins"), format!("viewer,{own}"));
    assert!(read("browser.pem").starts_with("authority\n-----BEGIN CERTIFICATE-----"));
    settings.outside = Some("127.0.0.1:4712".parse().unwrap());
    settings.publish(directory.path()).unwrap();
    assert!(
        read("browser-rules")
            .ends_with("MAP *:443 127.0.0.1:4712, MAP * ~NOTFOUND, EXCLUDE 127.0.0.1")
    );
    remove_all(directory.path());
    assert_eq!(fs::read_dir(directory.path()).unwrap().count(), 0);
}
