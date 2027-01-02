//! How the metadata of an identity provider get here: from the user pool, or from an
//! address on this computer.
use super::{
    Service,
    address::{self, Local},
    binding::Registration,
    metadata::{self, Provider},
    pools::{refusal, refuse},
};
use crate::{
    browser::{
        entra::open_file,
        site::{self, collect},
    },
    clock::Ctx,
};
use anyhow::{Context as _, Result, bail};
use http::{Request, header::HOST};
use http_body_util::Empty;
use hyper::{body::Bytes, client::conn::http1};
use hyper_util::rt::TokioIo;
use openssl::{
    ssl::{SslConnector, SslMethod, SslVersion},
    x509::{
        X509,
        store::{X509Store, X509StoreBuilder},
    },
};
use std::{io::Read, pin::Pin, time::Duration};
use tokio::net::TcpStream;
use tokio_openssl::SslStream;

const AUTHORITY: u64 = 64 << 10;
const WAIT: Duration = Duration::from_secs(5);

impl Service {
    pub(super) fn trust(&self, ctx: &Ctx, registration: &Registration) -> Result<Provider> {
        let document = match registration.detail("MetadataURL") {
            "" => registration.detail("MetadataFile").to_owned(),
            address => self.fetch(ctx, address)?,
        };
        metadata::usable_now(&document, registration.signs_out(), self.host)
    }

    fn fetch(&self, ctx: &Ctx, address: &str) -> Result<String> {
        // Entra ID names the application in the query.
        let place = address::local(address, true).filter(|place| place.secure);
        let Some(place) = place else {
            bail!(refuse(
                "The identity provider's MetadataURL must be an HTTPS address of this computer, with a numeric loopback host and a port."
            ));
        };
        let authorities = self.authorities();
        let runtime = self.owner.0.runtime();
        authorities
            .and_then(|authorities| {
                runtime.block_on(async {
                    tokio::select! {
                        document = tokio::time::timeout(WAIT, get(authorities, &place)) => document?,
                        ended = ctx.end() => Err(ended.into()),
                    }
                })
            })
            .map_err(|_| refusal(502, "The identity provider's metadata could not be read."))
    }

    /// Reads the files of the operator for each use. A local identity provider creates
    /// its own authority when it starts, which can be after the simulator. A file that
    /// does not exist yet is skipped.
    fn authorities(&self) -> Result<X509Store> {
        let mut files = self.options.authorities.clone();
        if let Some(entra) = &self.options.entra {
            files.extend(entra.authorities());
        }
        let mut store = X509StoreBuilder::new()?;
        let mut found = false;
        for file in files {
            let opened = match open_file(&file) {
                Err(error) if error.kind() == std::io::ErrorKind::NotFound => continue,
                opened => opened?,
            };
            let mut data = Vec::new();
            opened.take(AUTHORITY + 1).read_to_end(&mut data)?;
            if data.len() as u64 > AUTHORITY {
                bail!("an authority file must have at most {AUTHORITY} bytes");
            }
            for authority in X509::stack_from_pem(&data).unwrap_or_default() {
                store.add_cert(authority)?;
                found = true;
            }
        }
        if !found {
            bail!("no authority for the identity provider's metadata");
        }
        Ok(store.build())
    }
}

/// Reads a document without a proxy, other authorities, credentials or redirects.
async fn get(authorities: X509Store, place: &Local) -> Result<String> {
    let mut tls = SslConnector::builder(SslMethod::tls_client())?;
    tls.set_cert_store(authorities);
    tls.set_min_proto_version(Some(SslVersion::TLS1_2))?;
    let tls = tls.build().configure()?.into_ssl(&place.host.to_string())?;
    let socket = TcpStream::connect((place.host, place.port)).await?;
    let mut stream = SslStream::new(tls, socket)?;
    Pin::new(&mut stream).connect().await?;
    let (mut sender, connection) = http1::handshake(TokioIo::new(stream)).await?;
    let request = Request::builder()
        .uri(&place.target)
        .header(HOST, place.origin.trim_start_matches("https://"))
        .body(Empty::<Bytes>::new())?;
    let connection = tokio::spawn(connection);
    let reply = sender.send_request(request).await?;
    let status = reply.status();
    let body = collect(site::incoming(reply.into_body()), metadata::LARGEST).await;
    connection.abort();
    let body = body.ok().filter(|_| status == 200);
    Ok(String::from_utf8(body.context("no document")?)?)
}
