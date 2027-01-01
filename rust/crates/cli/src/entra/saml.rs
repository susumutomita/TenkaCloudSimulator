//! `entra-saml`: one SAML identity provider for one service provider that has
//! its own key and callback. No user pool and no management API belongs to it.
use super::{
    Identity, Result, Stop, also,
    enrollment::Enrollment,
    files::{LOGIN_CODE, RunFiles, Workspace},
    host, json_line,
    listener::{ANY_PORT, Listener, Server},
    pace::Limits,
    private::{PrivateDirectory, is_exact, split},
    publish,
};
use base64::{Engine, engine::general_purpose::STANDARD};
use std::{collections::BTreeMap, sync::Arc, time::Duration};
use tenka_sim_entra::idp::{
    Config, Fixture, INTERACTIVE_LIFETIME, Publish, ServiceProvider, Subject,
};
use tenkacloud_simulator::Options;

/// The pin of the listener, for a simulator beside this run.
const BROWSER_PIN: &str = "browser-pin";

const LIMITS: Limits = Limits {
    head_bytes: Limits::heads(16 << 10),
    head: Duration::from_secs(3),
    request: Duration::from_secs(6),
    reply: Duration::from_secs(8),
    idle: Duration::from_secs(6),
};

pub(super) async fn run(options: &Options, stop: &Stop) -> Result {
    let text = |name: &str| options.get(name).unwrap_or_default();
    let (path, certificate) = (text("fixture-dir"), text("signing-certificate"));
    let waits = options.get("wait-for-sp") == Some("true");
    let given = [certificate, text("entity-id"), text("acs-url")].map(|value| !value.is_empty());
    if options.malformed() || !is_exact(path) || certificate.len() > 5464 || given != [!waits; 3] {
        return Err("entra-saml requires a new absolute fixture directory, an entity ID, an ACS and a public signing certificate".into());
    }
    let signing_certificate_der = STANDARD
        .decode(certificate)
        .map_err(|_| "expected a base64 DER public signing certificate")?;
    stop.check()?;
    let workspace = Workspace::fixture(path)?;
    let provider = if waits {
        let (parent, name) = split(path);
        PrivateDirectory::existing(parent)
            .ok_or_else(|| "local SAML setup requires an existing private directory".into())
            .map(|root| {
                Provider::Later(Enrollment {
                    root,
                    file: format!("{name}.sp.json"),
                    access: None,
                })
            })
    } else {
        Ok(Provider::Known(ServiceProvider {
            entity_id: text("entity-id").to_owned(),
            acs: text("acs-url").to_owned(),
            signing_certificate_der,
            logout_acs: String::new(),
        }))
    };
    let result = match provider {
        Ok(provider) => serve(&workspace.files, path, provider, stop).await,
        Err(error) => Err(error),
    };
    also(result, workspace.remove_fixture())
}

/// The one service provider that this run trusts.
pub(super) enum Provider {
    Known(ServiceProvider),
    Later(Enrollment),
}

/// Serves one identity provider until the end of its lifetime or of `stop`. Its
/// files are in `path`.
pub(super) async fn serve(
    files: &Arc<RunFiles>,
    path: &str,
    provider: Provider,
    stop: &Stop,
) -> Result {
    let lifetime = match &provider {
        Provider::Known(_) => Duration::from_secs(10 * 60),
        Provider::Later(enrollment) => {
            if !enrollment.root.is_free(&enrollment.file) {
                return Err("registration file must be new".into());
            }
            INTERACTIVE_LIFETIME
        }
    };
    let over = tokio::time::sleep(lifetime);
    tokio::pin!(over);
    let listener = Listener::bind(ANY_PORT)
        .await
        .map_err(|_| "could not bind local SAML identity provider")?;
    let origin = format!("https://{}", listener.address());
    let (fixture, code) = match &provider {
        Provider::Known(known) => {
            let config = Config {
                access: None,
                include_name: true,
                origin,
                service_provider: known.clone(),
            };
            let (fixture, code) = Fixture::new(config, host())?;
            (fixture, Some(code))
        }
        Provider::Later(enrollment) => {
            let files = files.clone();
            let publish: Publish = Box::new(move |code| files.publish_code(code).is_ok());
            let subject = match (&enrollment.access, enrollment.neighbour()) {
                (Some((access, _)), _) => Subject::Directory(access.clone()),
                (None, Some((tenant, user))) => Subject::User { tenant, user },
                (None, None) => Subject::New,
            };
            let fixture = Fixture::prepare_interactive(&origin, publish, subject, host())?;
            (fixture, None)
        }
    };
    let fixture = Arc::new(fixture);
    fixture.show_code_file(&format!("{path}/{LOGIN_CODE}"));
    let identity = Identity::new(lifetime + Duration::from_secs(60))
        .map_err(|_| "could not create isolated SAML TLS material")?;
    files.write("local-ca.pem", &identity.authority)?;
    if let Some(code) = code {
        files.write(LOGIN_CODE, &format!("{code}\n"))?;
    }
    stop.check()?;
    let handler = fixture.clone();
    let mut server = listener.serve(
        Some(identity.acceptor),
        LIMITS,
        Arc::new(move |request| handler.handle(&request)),
    );
    let result = tokio::select! {
        biased;
        _ = stop.wait() => Ok(()),
        _ = &mut over => Ok(()),
        result = announce(&fixture, &provider, files, &identity.pin, &mut server) => result,
    };
    fixture.close();
    server.close().await;
    result
}

// Returns only when something failed.
async fn announce(
    fixture: &Fixture,
    provider: &Provider,
    files: &RunFiles,
    pin: &str,
    server: &mut Server,
) -> Result {
    let public = fixture.public();
    let mut record = BTreeMap::from([
        ("entraMetadataUrl", public.metadata_url),
        ("signInUrl", public.sso_url),
        ("subject", public.object_id),
        ("email", public.email),
    ]);
    if let Provider::Later(enrollment) = provider {
        if let Some((_, principal)) = &enrollment.access {
            record.insert("tenantId", public.tenant_id);
            record.insert("principalId", principal.clone());
        }
        record.insert("tlsPin", pin.to_owned());
        files.write(BROWSER_PIN, &format!("{pin}\n"))?;
    }
    publish(&json_line(&record)?)
        .map_err(|_| "could not publish local identity provider addresses")?;
    if let Provider::Later(enrollment) = provider {
        let known = tokio::select! {
            _ = server.failed() => {
                return Err("identity provider stopped before registration".into());
            }
            known = enrollment.wait() => known?,
        };
        fixture.enroll(known)?;
        publish(&json_line(&BTreeMap::from([("registered", true)]))?)
            .map_err(|_| "could not confirm registration")?;
    }
    server.failed().await;
    Err("local identity provider stopped".into())
}
