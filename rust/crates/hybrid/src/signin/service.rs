//! The pages of the service provider: the start of a sign-in and the answer of the
//! identity provider to it.
use super::{
    Service, binding,
    binding::{Client, Pool, Registration},
    claims, digest,
    metadata::Provider,
    pools::{Pools, PoolsReserved, Refusal, Reserved, refusal, refuse},
    saml::{Assertion, ServiceProvider},
    triggers::Denied,
    users::{Attributes, Identity},
};
use crate::{
    Input, Reply,
    browser::{
        site::{self, Body, Later, Site, Viewer, first, full},
        target,
    },
    clock::{self, Ctx},
    failure::plain,
    form::{Form, escape},
};
use anyhow::{Result, bail};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::{
    HeaderMap, HeaderValue, Method, Request, StatusCode,
    header::{AUTHORIZATION, CONTENT_TYPE, COOKIE, LOCATION, SET_COOKIE},
};
use regex::Regex;
use std::{
    net::{Ipv4Addr, SocketAddr},
    sync::{Arc, LazyLock},
    time::Duration,
};
use time::{OffsetDateTime, macros::format_description};

const AUTHORIZE: &str = "oauth2/authorize";
pub const ACS: &str = "saml2/idpresponse";
pub const LOGOUT: &str = "logout";
pub const LOGOUT_ACS: &str = "saml2/logout";
const POLICY: &str =
    "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'";
/// How many sign-ins, sessions or sign-outs may be open at once.
pub const LIMIT: usize = 64;
const DEADLINE: Duration = Duration::from_secs(60);
const PENDING: Duration = Duration::from_secs(5 * 60);
/// For the content of a request.
const ARRIVAL: Duration = Duration::from_secs(8);
const LARGEST_RESPONSE: usize = 256 << 10;

static DOMAIN: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$").expect("a constant pattern")
});

/// One request for a sign-in that waits for its only answer.
#[derive(Clone)]
pub struct Pending {
    /// The digest of the secret of its browser.
    pub browser: String,
    id: String,
    pool: String,
    pub trust: String,
    pub asked: Form,
    pub provider: Provider,
    until: OffsetDateTime,
}

/// What an answer adds to its headers, also if it is a refusal.
pub type Cookies = Vec<String>;

/// The listener of the sign-in.
pub struct Served(pub Arc<Service>);

/// The same for a container, whose browser is on its own loopback. Nothing before the
/// address was opened.
pub struct Inside(pub Option<Arc<Service>>);

impl Site for Served {
    fn handle<'a>(&'a self, request: Request<Body>) -> Later<'a> {
        Box::pin(serve(self.0.clone(), request))
    }
}

impl Site for Inside {
    fn handle<'a>(&'a self, request: Request<Body>) -> Later<'a> {
        Box::pin(async move {
            let Some(service) = self.0.clone() else {
                return site::bare(StatusCode::BAD_GATEWAY);
            };
            let mut request = request;
            request.extensions_mut().insert(Viewer {
                address: SocketAddr::from((Ipv4Addr::LOCALHOST, 0)),
                name: None,
            });
            serve(service, request).await
        })
    }
}

async fn serve(service: Arc<Service>, request: Request<Body>) -> http::Response<Body> {
    let (parts, body) = request.into_parts();
    let content = tokio::time::timeout(ARRIVAL, first(body, LARGEST_RESPONSE)).await;
    let Ok(Ok((content, _))) = content else {
        return site::plain(StatusCode::BAD_REQUEST, "Bad Request");
    };
    let request = Request::from_parts(parts, content);
    let work = tokio::task::spawn_blocking(move || service.answer(&request));
    match work.await {
        Ok(reply) => reply.map(full),
        Err(_) => site::bare(StatusCode::INTERNAL_SERVER_ERROR),
    }
}

/// The values of a cookie with this name.
pub fn cookies<'a>(headers: &'a HeaderMap, name: &str) -> Vec<&'a str> {
    let lines = headers.get_all(COOKIE).iter();
    let parts = lines.filter_map(|line| line.to_str().ok());
    let pairs = parts.flat_map(|line| line.split(';'));
    let pairs = pairs.filter_map(|pair| pair.trim().split_once('='));
    let values = pairs.filter(|(found, _)| *found == name);
    values.map(|(_, value)| value.trim_matches('"')).collect()
}

/// Keeps a secret in the browser. A cookie without an end is taken back.
pub fn cookie(name: &str, secret: &str, path: &str, until: Option<OffsetDateTime>) -> String {
    const FORM: &[time::format_description::BorrowedFormatItem<'_>] = format_description!(
        "[weekday repr:short], [day] [month repr:short] [year] [hour]:[minute]:[second] GMT"
    );
    let end = until.and_then(|until| until.format(FORM).ok());
    let end = end.map_or("Max-Age=0".into(), |end| format!("Expires={end}"));
    format!("{name}={secret}; Path={path}; {end}; HttpOnly; Secure; SameSite=Lax")
}

/// A name per relay state lets one browser sign in from two tabs.
fn relay_cookie(relay: &str) -> String {
    format!("tcs_saml_{}", &digest(relay)[..22])
}

/// Whether a request comes from the browser that may use a relay state.
pub fn holds(headers: &HeaderMap, relay: &str, browser: &str) -> bool {
    let name = relay_cookie(relay);
    let found = cookies(headers, &name);
    matches!(found[..], [secret] if same(&digest(secret), browser))
}

fn same(a: &str, b: &str) -> bool {
    a.len() == b.len() && openssl::memcmp::eq(a.as_bytes(), b.as_bytes())
}

/// Reads a form that the identity provider lets the browser post.
pub fn posted(request: &Input, limit: usize) -> Option<Form> {
    let media = request.headers().get(CONTENT_TYPE)?.to_str().ok()?;
    let mut parts = media.split(';').map(str::trim);
    let form = parts
        .next()?
        .eq_ignore_ascii_case("application/x-www-form-urlencoded");
    let parameters: Vec<_> = parts.filter(|part| !part.is_empty()).collect();
    let right = match parameters[..] {
        [] => true,
        [only] => only.split_once('=').is_some_and(|(name, value)| {
            name.eq_ignore_ascii_case("charset")
                && value.trim_matches('"').eq_ignore_ascii_case("utf-8")
        }),
        _ => false,
    };
    if !form || !right || request.uri().query().is_some() || request.body().len() > limit {
        return None;
    }
    let form = Form::parse(std::str::from_utf8(request.body()).ok()?)?;
    let fields = ["SAMLResponse", "RelayState"];
    (binding::strict(&form, &fields, limit) && form.len() == 2).then_some(form)
}

fn html(text: &str) -> String {
    let text = text
        .replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;");
    text.replace('"', "&#34;").replace('\'', "&#39;")
}

pub fn redirect(to: &str) -> Result<Reply> {
    let page = format!("<a href=\"{}\">Found</a>.\n\n", html(to));
    Ok(http::Response::builder()
        .status(StatusCode::FOUND)
        .header(LOCATION, to)
        .header(CONTENT_TYPE, "text/html; charset=utf-8")
        .body(page.into_bytes())?)
}

/// Stops the identity provider's form submission at this origin. Its form-action policy
/// would refuse an HTTP redirect.
pub fn return_to(title: &str, target: &str) -> Result<Reply> {
    let nonce = super::random()?;
    let link: String = target.chars().map(linked).collect();
    let link = html(&link).replace('+', "&#43;");
    let page = format!(
        r#"<!doctype html>
<html lang="en">
<head><meta charset="utf-8" /><title>{title}</title></head>
<body>
<main>
<h1>{title}</h1>
<p><a id="callback" rel="noreferrer" href="{link}">Continue to the application</a></p>
</main>
<script nonce="{nonce}">window.location.replace(document.getElementById("callback").href);</script>
</body>
</html>
"#
    );
    let policy = format!("{POLICY}; script-src 'nonce-{nonce}'");
    Ok(http::Response::builder()
        .header(CONTENT_TYPE, "text/html; charset=utf-8")
        .header("content-security-policy", policy)
        .body(page.into_bytes())?)
}

/// A letter in a link: what a URL cannot hold is escaped.
fn linked(letter: char) -> String {
    if letter.is_ascii_alphanumeric() || "-._~!#$&*+,/:;=?@[]%".contains(letter) {
        letter.into()
    } else {
        escape(letter.encode_utf8(&mut [0; 4]))
    }
}

impl Service {
    fn answer(self: &Arc<Self>, request: &Input) -> Reply {
        let mut cookies = Cookies::new();
        let mut reply = self.route(request, &mut cookies).unwrap_or_else(|error| {
            let refusal = error.downcast_ref::<Refusal>().cloned();
            let reserved = error.downcast_ref::<PoolsReserved>().is_some();
            let refusal = refusal.unwrap_or_else(|| {
                let (status, text) = if reserved {
                    (503, "A sign-in still changes a user pool. Retry later.")
                } else {
                    let text = "The owner of the user pool did not complete the request.";
                    (502, text)
                };
                Refusal {
                    status,
                    text: text.into(),
                }
            });
            let status = StatusCode::from_u16(refusal.status);
            plain(status.unwrap_or(StatusCode::BAD_GATEWAY), &refusal.text)
        });
        let headers = reply.headers_mut();
        for (name, value) in [
            ("x-tenkacloud-simulator", "true"),
            ("x-content-type-options", "nosniff"),
            ("referrer-policy", "no-referrer"),
            ("cache-control", "no-store"),
        ] {
            headers.insert(name, HeaderValue::from_static(value));
        }
        let policy = headers.entry("content-security-policy");
        policy.or_insert(HeaderValue::from_static(POLICY));
        for cookie in cookies {
            if let Ok(cookie) = HeaderValue::from_str(&cookie) {
                headers.append(SET_COOKIE, cookie);
            }
        }
        reply
    }

    fn route(self: &Arc<Self>, request: &Input, cookies: &mut Cookies) -> Result<Reply> {
        let path = target::decoded(request.uri().path()).unwrap_or_default();
        let short = path.strip_prefix('/').unwrap_or(&path);
        let (domain, operation) = short.split_once('/').unwrap_or((short, ""));
        let method = match operation {
            AUTHORIZE | LOGOUT => Method::GET,
            ACS | LOGOUT_ACS => Method::POST,
            _ => return Ok(plain(StatusCode::NOT_FOUND, "404 page not found")),
        };
        if !self.accepts(request, &path) || request.method() != method || !DOMAIN.is_match(domain) {
            return Ok(plain(
                StatusCode::FORBIDDEN,
                "Invalid local Cognito endpoint",
            ));
        }
        let ctx = Ctx::lasting(DEADLINE).stopped_by(self.stop.clone());
        match operation {
            AUTHORIZE => self.authorize(&ctx, request, domain, cookies),
            LOGOUT => self.logout(&ctx, request, domain, cookies),
            ACS => self.consume(&ctx, request, domain, cookies),
            _ => self.finish_logout(&ctx, request, domain, cookies),
        }
    }

    fn accepts(&self, request: &Input, path: &str) -> bool {
        let headers = request.headers();
        let near = request.extensions().get::<Viewer>();
        let given = headers
            .get(AUTHORIZATION)
            .is_some_and(|value| !value.is_empty());
        near.is_some_and(|viewer| viewer.address.ip().is_loopback())
            && format!("https://{}", site::host(request)) == self.origin
            && target::ordinary(request.uri().path(), path)
            && request.uri().scheme().is_none()
            && request.uri().query().unwrap_or_default().len() <= 8192
            && !given
            && !headers.keys().any(|name| {
                name.as_str() == "forwarded" || name.as_str().starts_with("x-forwarded-")
            })
    }

    /// Reserves the user pools for everything that one decision reads. A browser is sent
    /// to an address only if its registrations were valid at the same time. The
    /// reservation has ended when the browser gets its answer.
    pub(super) fn decide<T>(
        &self,
        ctx: &Ctx,
        read: impl FnOnce(&Reserved) -> Result<T>,
    ) -> Result<T> {
        read(&self.owner.reserve(ctx)?)
    }

    pub(super) fn service_provider(&self, domain: &str, pool: &str) -> ServiceProvider<'_> {
        ServiceProvider {
            entity_id: format!("urn:amazon:cognito:sp:{pool}"),
            root: format!("{}/{domain}", self.origin),
            key: &self.key,
        }
    }

    fn authorize(
        &self,
        ctx: &Ctx,
        request: &Input,
        domain: &str,
        cookies: &mut Cookies,
    ) -> Result<Reply> {
        let mut asked = binding::question(request.uri().query().unwrap_or_default())?;
        let pool = binding::pool(ctx, &self.owner, domain)?;
        pool.triggers()?;
        let (client, registration) = binding::bind(ctx, &self.owner, &pool.id, &asked)?;
        // A request without a scope gets all of its client. The page of the emulator
        // names them, so the request to the page does it too, in the same way.
        let mut scopes: Vec<_> = asked.get("scope").split_whitespace().collect();
        if scopes.is_empty() {
            scopes = client.scopes.iter().map(String::as_str).collect();
        }
        let scopes = scopes.join(" ");
        asked.set("scope", scopes);
        let provider = self.trust(ctx, &registration)?;
        let relay = super::saml::relay()?;
        let sp = self.service_provider(domain, &pool.id);
        let (id, to) = sp.sign_in(&provider, &relay)?;
        let (secret, until) = (super::random()?, clock::now() + PENDING);
        let pending = Pending {
            browser: digest(&secret),
            id,
            pool: pool.id,
            trust: registration.trust(),
            asked,
            provider,
            until,
        };
        let mut state = self.state();
        state
            .requests
            .retain(|_, pending| clock::now() < pending.until);
        if state.requests.len() >= LIMIT {
            bail!(refusal(
                503,
                "Too many sign-ins are waiting for an identity provider."
            ));
        }
        state.requests.insert(digest(&relay), pending);
        drop(state);
        bind_browser(cookies, domain, ACS, &relay, &secret, until);
        redirect(&to)
    }

    /// Removes the request that this browser may answer. The answer is used once,
    /// whether or not it proves to be valid.
    fn take(&self, headers: &HeaderMap, relay: &str) -> Option<Pending> {
        let mut state = self.state();
        let key = digest(relay);
        let pending = state.requests.get(&key);
        pending.filter(|pending| holds(headers, relay, &pending.browser))?;
        let pending = state.requests.remove(&key)?;
        (clock::now() < pending.until).then_some(pending)
    }

    fn consume(
        self: &Arc<Self>,
        ctx: &Ctx,
        request: &Input,
        domain: &str,
        cookies: &mut Cookies,
    ) -> Result<Reply> {
        let unread = || {
            refuse(
                "The identity provider's answer is not a SAML response to this service provider.",
            )
        };
        let form = posted(request, LARGEST_RESPONSE).ok_or_else(unread)?;
        let relay = form.get("RelayState");
        let Some(pending) = self.take(request.headers(), relay) else {
            bail!(refuse(
                "No sign-in of this browser waits for this answer. Start the sign-in again."
            ));
        };
        release_browser(cookies, domain, ACS, relay);
        let raw = form.get("SAMLResponse").replace(['\r', '\n'], "");
        let raw = STANDARD.decode(raw).map_err(|_| unread())?;
        let (pool, client, registration) = registrations(ctx, &self.owner, domain, &pending)?;
        let sp = self.service_provider(domain, &pool.id);
        let assertion = sp
            .assertion(&pending.provider, &pending.id, &raw)
            .map_err(|_| refuse("The SAML response is not a valid answer to this sign-in."))?;
        let identity = Identity {
            provider: registration.provider_name.clone(),
            subject: subject(&assertion, &pending.provider.entity_id, &sp.entity_id)?,
            attributes: attributes(&assertion, &registration, &client.write_attributes)?,
        };
        let signed = self.sign_in(ctx, &pool, domain, &pending.asked, &client, &identity);
        let result = match signed {
            Ok(target) => Ok(target),
            Err(error) => match error.downcast_ref::<Denied>() {
                Some(denied) => Err(denied.clone()),
                None => return Err(error),
            },
        };
        // The address of the request may no longer be the client's.
        let (_, client, registration) =
            self.decide(ctx, |pools| registrations(ctx, pools, domain, &pending))?;
        let target = match result {
            Ok(target) => {
                self.start_session(
                    request.headers(),
                    cookies,
                    domain,
                    &pool.id,
                    &pending,
                    &assertion,
                    registration.signs_out(),
                )?;
                target
            }
            // Cognito reports a trigger's refusal to the application.
            Err(denied) => {
                let callback = pending.asked.get("redirect_uri");
                let callback = client.callbacks.iter().find(|known| *known == callback);
                denied.callback(callback.map_or("", String::as_str), &pending.asked)
            }
        };
        return_to("Sign-in complete", &target)
    }
}

/// Gives one browser the only secret that can use a relay state.
pub fn bind_browser(
    cookies: &mut Cookies,
    domain: &str,
    operation: &str,
    relay: &str,
    secret: &str,
    until: OffsetDateTime,
) {
    let path = format!("/{domain}/{operation}");
    cookies.push(cookie(&relay_cookie(relay), secret, &path, Some(until)));
}

pub fn release_browser(cookies: &mut Cookies, domain: &str, operation: &str, relay: &str) {
    let path = format!("/{domain}/{operation}");
    cookies.push(cookie(&relay_cookie(relay), "", &path, None));
}

/// Reads what a waiting sign-in depends on again. It can have changed whenever the
/// browser or the sign-in had to wait.
fn registrations(
    ctx: &Ctx,
    pools: &dyn Pools,
    domain: &str,
    pending: &Pending,
) -> Result<(Pool, Client, Registration)> {
    let pool = binding::pool(ctx, pools, domain)?;
    let (client, registration) = binding::bind(ctx, pools, &pool.id, &pending.asked)?;
    if pool.id != pending.pool || registration.trust() != pending.trust {
        bail!(refuse(
            "The user pool's identity provider changed during the sign-in. Start the sign-in again."
        ));
    }
    Ok((pool, client, registration))
}

/// The name from which Cognito derives the user.
fn subject(assertion: &Assertion, issuer: &str, audience: &str) -> Result<String> {
    let name = &assertion.name;
    let near = |qualifier: &str, own: &str| qualifier.is_empty() || qualifier == own;
    if !super::address::printable(&name.value, 128)
        || !near(&name.qualifier, issuer)
        || !near(&name.sp_qualifier, audience)
    {
        bail!(refuse("The SAML response names no usable user."));
    }
    Ok(name.value.clone())
}

/// Applies the attribute mapping of a provider. An attribute that the assertion does not
/// have is absent from the result. An empty value means that the user loses it.
fn attributes(
    assertion: &Assertion,
    registration: &Registration,
    writable: &[String],
) -> Result<Attributes> {
    let mut result = Attributes::new();
    for (destination, source) in &registration.attribute_mapping {
        let found = assertion.attributes.get(source).filter(|v| !v.is_empty());
        let Some(found) = found.filter(|_| writes(writable, destination)) else {
            continue;
        };
        let values: Option<Vec<String>> = found.iter().cloned().collect();
        let value = values.map(|mut values| {
            if values.len() > 1 {
                flat(&values)
            } else {
                values.pop().unwrap_or_default()
            }
        });
        let fixed = ["username", "sub", "identities"].contains(&destination.as_str());
        let value = value.filter(|v| !fixed && v.chars().count() <= claims::LONGEST);
        let Some(value) = value else {
            bail!(refuse(
                "The provider's attribute mapping or an attribute value is not supported."
            ));
        };
        result.insert(destination.clone(), value);
    }
    Ok(result)
}

/// Follows the attributes that a client may write. Cognito lists the one that holds an
/// address there, not the one that says whether it is verified.
fn writes(writable: &[String], name: &str) -> bool {
    if writable.is_empty() {
        return !name.starts_with("custom:");
    }
    let name = match name {
        "email_verified" => "email",
        "phone_number_verified" => "phone_number",
        name => name,
    };
    writable.iter().any(|known| known == name)
}

/// Joins several values as Cognito documents it: form-encoded except for the characters
/// . - * and _, in square brackets.
fn flat(values: &[String]) -> String {
    let encoded = values.iter().map(|value| {
        let value = escape(value).replace("%20", "+");
        value.replace("%2A", "*").replace('~', "%7E")
    });
    format!("[{}]", encoded.collect::<Vec<_>>().join(","))
}

#[test]
fn values_are_joined_and_links_are_escaped() {
    let values = ["a b", "c*~,d"].map(String::from);
    assert_eq!(flat(&values), "[a+b,c*%7E%2Cd]");
    let page = return_to("Done", "https://a.test/?a=b&c='\"+ü").unwrap();
    let page = String::from_utf8(page.into_body()).unwrap();
    assert!(page.contains("href=\"https://a.test/?a=b&amp;c=%27%22&#43;%C3%BC\""));
}
