//! `entra-graph serve`: a directory with its own address, authority and operator.
//! No application, password or permission exists at the start.
use super::{
    Identity, Result, Stop, also,
    client::{field, private_directory},
    enrollment::{Enrollment, SIGN_IN_RECORD, beside_simulator},
    errno,
    files::{LOGIN_CODE, Leftover, Refused, RunFiles, Workspace},
    host, is_id, json_line,
    listener::{ANY_PORT, Handler, Listener},
    pace::Limits,
    private::{PrivateDirectory, is_exact, split},
    publish, saml,
};
use hyper::{HeaderMap, StatusCode, header};
use serde::Serialize;
use std::{io::Write, net::Ipv4Addr, sync::Arc, time::Duration};
use tenka_sim_entra::{
    Arrival, Reply, Request,
    graph::{Directory, Enterprise},
    idp::{LocalReply, Tenant, TenantConfig},
};
use tenkacloud_simulator::Options;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

const LIFETIME: Duration = Duration::from_secs(8 * 60 * 60);
const MEMBER: &str = "member.json";

/// Leads the assertions for the domains of user pools to the sign-in of the
/// simulator, on whichever port it is.
const POOL_REPLY: &str = "https://*.auth.us-east-1.amazoncognito.com=https://127.0.0.1/*";

/// What the directory serves beside the Graph API.
enum SignIn {
    Nothing,
    /// One SAML provider, bound to one application.
    One,
    Applications(Vec<LocalReply>),
}

pub(super) async fn run(options: &Options, stop: &Stop) -> Result {
    let path = options.get("directory").unwrap_or_default();
    let replies: std::result::Result<Vec<_>, _> = options
        .values("local-reply")
        .iter()
        .map(|reply| LocalReply::parse(reply))
        .collect();
    let on = |name: &str| options.get(name) == Some("true");
    let sign_in = match (on("saml"), on("saml-applications"), replies) {
        (false, true, Ok(replies)) => Some(SignIn::Applications(replies)),
        (one, false, Ok(replies)) if replies.is_empty() => {
            Some(if one { SignIn::One } else { SignIn::Nothing })
        }
        _ => None,
    };
    let sign_in = sign_in
        .filter(|_| is_exact(path))
        .ok_or("use entra-graph --help for the disposable directory options")?;
    let (parent, name) = split(path);
    let owner = private_directory(parent).map_err(|_| "expected a private directory parent")?;
    let mut run = Run {
        path,
        name,
        sign_in,
        consents: false,
    };
    if matches!(run.sign_in, SignIn::Nothing) && beside_simulator(&owner) {
        run.sign_in = SignIn::Applications(vec![LocalReply::parse(POOL_REPLY)?]);
        run.consents = true;
    }
    let handoffs = [".saml", ".saml-principal", ".saml.sp.json"];
    if matches!(run.sign_in, SignIn::One)
        && !handoffs
            .iter()
            .all(|suffix| owner.is_free(&format!("{name}{suffix}")))
    {
        return Err("SAML workspace and handoffs must be new".into());
    }
    let handoff = owner
        .again()
        .map_err(|_| "expected a private directory parent")?;
    let workspace = Workspace::new(owner, name).map_err(|refused| match refused {
        Refused::NotNew => "a new directory is required",
        Refused::NotOwn => "invalid private workspace",
    })?;
    let result = run.serve(&workspace.files, handoff, stop).await;
    let (files, directory) = workspace.remove();
    let directory = directory.map_err(|left| match left {
        Leftover::Replaced => "directory path changed".into(),
        Leftover::Kept(error) => format!("removeat {name}: {}", errno(&error.into())),
    });
    also(result, also(files, directory))
}

struct Run<'a> {
    path: &'a str,
    name: &'a str,
    sign_in: SignIn,
    /// The directory consents to a permission that a request needs.
    consents: bool,
}

impl Run<'_> {
    async fn serve(self, files: &Arc<RunFiles>, handoff: PrivateDirectory, stop: &Stop) -> Result {
        let until = OffsetDateTime::from_unix_timestamp_nanos(host().unix_nanos())
            .map_err(|error| error.to_string())?
            .unix_timestamp()
            + LIFETIME.as_secs() as i64;
        let over = tokio::time::sleep(LIFETIME);
        let identity = Identity::new(LIFETIME).map_err(|error| error.to_string())?;
        let listener = Listener::bind(ANY_PORT)
            .await
            .map_err(|error| format!("listen tcp4 127.0.0.1:0: bind: {}", errno(&error)))?;
        let address = listener.address().to_string();
        let origin = format!("https://{address}");
        let (directory, operator) = Directory::new(host())?;
        if self.consents {
            directory.consent_to(Box::new(report_consent));
        }
        for (name, value) in [
            ("ca.pem", identity.authority.as_str()),
            ("tenant-id", &format!("{}\n", directory.tenant_id())),
            ("graph-id", &format!("{}\n", directory.graph_id())),
            ("admin-token", &format!("{operator}\n")),
            // Programs wait for this file, so it comes last.
            ("endpoint", &format!("{origin}\n")),
        ] {
            files
                .write(name, value)
                .map_err(|_| "cannot write private directory settings")?;
        }
        let mut record = format!("Local directory {origin}\n");
        let mut head_bytes = 8192;
        let one = matches!(self.sign_in, SignIn::One);
        let tenant = match self.sign_in {
            SignIn::Applications(local_replies) => {
                let publisher = files.clone();
                let tenant = Tenant::new(
                    TenantConfig {
                        applications: Arc::new(Enterprise(directory.clone())),
                        origin: origin.clone(),
                        local_replies,
                        until,
                        publish: Box::new(move |code| publisher.publish_code(code).is_ok()),
                        code_file: format!("{}/{LOGIN_CODE}", self.path),
                    },
                    host(),
                )?;
                record += &describe(&tenant, files, self.path, &identity.pin)?;
                // The query holds the SAML request. The cookies of all open forms
                // and of other local services come along.
                head_bytes = 32 << 10;
                Some(Arc::new(tenant))
            }
            _ => None,
        };
        let limits = Limits {
            head_bytes: Limits::heads(head_bytes),
            head: Duration::from_secs(5),
            request: Duration::from_secs(5),
            reply: Duration::from_secs(5),
            idle: Duration::from_secs(10),
        };
        let handler = handler(address, directory.clone(), tenant.clone());
        let mut server = listener.serve(Some(identity.acceptor), limits, handler);
        let published =
            publish(&record).map_err(|_| "could not publish local directory address".to_owned());
        let result = match published {
            Err(error) => Err(error),
            Ok(()) => {
                let end = Stop::new();
                let issuer = async {
                    if !one {
                        return std::future::pending().await;
                    }
                    serve_one(handoff, self.path, self.name, &directory, &end).await
                };
                tokio::pin!(issuer);
                // Neither service goes on alone after the other has failed.
                let (result, ended) = tokio::select! {
                    biased;
                    _ = stop.wait() => (Ok(()), false),
                    _ = over => (Ok(()), false),
                    result = &mut issuer => (result, true),
                    error = server.failed() => (Err(error), false),
                };
                end.stop();
                if one && !ended {
                    also(result, issuer.await)
                } else {
                    result
                }
            }
        };
        server.close().await;
        if let Some(tenant) = tenant {
            tenant.close();
        }
        result
    }
}

fn report_consent(application: &str, permission: &str) {
    let now = OffsetDateTime::from_unix_timestamp_nanos(host().unix_nanos())
        .ok()
        .and_then(|now| now.format(&Rfc3339).ok())
        .unwrap_or_default();
    let (day, time) = now.split_at_checked(10).unwrap_or_default();
    let time = time.get(1..9).unwrap_or_default();
    let _ = writeln!(
        std::io::stderr(),
        "{} {time} Local directory: {application:?} did not register for {permission}, but uses it. A real tenant refuses this until an administrator consents.",
        day.replace('-', "/"),
    );
}

/// What a startup script needs. It holds no secret.
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Record {
    tenant_id: String,
    subject: String,
    email: String,
    issuer: String,
    sign_in_url: String,
    metadata_url: String,
    tls_pin: String,
    login_code_file: String,
    member_file: String,
}

fn describe(tenant: &Tenant, files: &RunFiles, path: &str, pin: &str) -> Result<String> {
    files.write(MEMBER, &json_line(&tenant.member())?)?;
    let public = tenant.public();
    let record = json_line(&Record {
        tenant_id: public.tenant_id,
        subject: public.object_id,
        email: public.email,
        issuer: public.issuer,
        sign_in_url: public.sign_in_url,
        metadata_url: public.metadata_url,
        tls_pin: pin.to_owned(),
        login_code_file: format!("{path}/{LOGIN_CODE}"),
        member_file: format!("{path}/{MEMBER}"),
    })?;
    files.write(SIGN_IN_RECORD, &record)?;
    Ok(record)
}

// The Graph API is for programs. A browser only reaches the sign-in.
fn handler(address: String, directory: Arc<Directory>, tenant: Option<Arc<Tenant>>) -> Handler {
    Arc::new(move |request: Request| {
        if let Some(tenant) = tenant
            .as_ref()
            .filter(|tenant| tenant.handles(request.uri().path()))
        {
            return tenant.handle(&request);
        }
        let arrived = request
            .extensions()
            .get::<Arrival>()
            .is_some_and(|arrival| {
                arrival.tls && !arrival.absolute && arrival.peer.ip() == Ipv4Addr::LOCALHOST
            });
        let host = request.headers().get(header::HOST);
        if !arrived
            || host.is_none_or(|host| host.as_bytes() != address.as_bytes())
            || from_a_browser(request.headers())
        {
            let mut refused = Reply::default();
            *refused.status_mut() = StatusCode::FORBIDDEN;
            return refused;
        }
        directory.handle(&request)
    })
}

fn from_a_browser(headers: &HeaderMap) -> bool {
    headers.keys().any(|name| {
        matches!(
            name.as_str(),
            "forwarded" | "cookie" | "origin" | "proxy-authorization"
        ) || name.as_str().starts_with("x-forwarded-")
    })
}

// The operator selects the application with a private file. A caller of the
// Graph API can select neither the service provider nor its key or callback.
async fn serve_one(
    root: PrivateDirectory,
    path: &str,
    name: &str,
    directory: &Arc<Directory>,
    stop: &Stop,
) -> Result {
    let selector = format!("{name}.saml-principal");
    loop {
        tokio::select! {
            biased;
            _ = stop.wait() => return Ok(()),
            _ = tokio::time::sleep(Duration::from_millis(200)) => {}
        }
        if !root.is_free(&selector) {
            break;
        }
    }
    let principal = field(&root, &selector)
        .ok()
        .filter(|id| is_id(id))
        .ok_or("invalid private SAML principal selection")?;
    let access = directory.bind_saml(&principal)?;
    let parent = root.again().map_err(|error| errno(&error.into()))?;
    let workspace = Workspace::fixture_in(parent, &format!("{name}.saml"))?;
    let enrollment = Enrollment {
        root,
        file: format!("{name}.saml.sp.json"),
        access: Some((Arc::new(access), principal)),
    };
    let result = saml::serve(
        &workspace.files,
        &format!("{path}.saml"),
        saml::Provider::Later(enrollment),
        stop,
    )
    .await;
    also(result, workspace.remove_fixture())
}
