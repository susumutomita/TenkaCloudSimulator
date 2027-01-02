//! What the user pools have registered: the pool of a domain, its clients and its
//! identity providers. A browser goes only to a text that is stored there.
use super::{
    address::linkable,
    pools::{Pools, code, nullable, part, refuse},
    triggers::Triggers,
};
use crate::{clock::Ctx, form::Form};
use anyhow::{Result, bail};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use regex::Regex;
use serde::Deserialize;
use serde_json::{Map, Value, json};
use std::{collections::BTreeMap, sync::LazyLock};

static POOL: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^[a-z]{2}-[a-z0-9-]{1,22}-[1-9][0-9]?_[0-9A-Za-z]+$").expect("a constant pattern")
});
static CLIENT: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^[A-Za-z0-9_+]{1,128}$").expect("a constant pattern"));

/// The region in the ID of a user pool.
pub fn region(pool: &str) -> Option<&str> {
    let known = pool.len() <= 55 && POOL.is_match(pool);
    pool.split_once('_')
        .filter(|_| known)
        .map(|(region, _)| region)
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Client {
    client_id: String,
    user_pool_id: String,
    #[serde(rename = "CallbackURLs", deserialize_with = "nullable")]
    pub callbacks: Vec<String>,
    #[serde(rename = "LogoutURLs", deserialize_with = "nullable")]
    pub logouts: Vec<String>,
    #[serde(rename = "AllowedOAuthFlows", deserialize_with = "nullable")]
    flows: Vec<String>,
    #[serde(rename = "AllowedOAuthScopes", deserialize_with = "nullable")]
    pub scopes: Vec<String>,
    #[serde(deserialize_with = "nullable")]
    supported_identity_providers: Vec<String>,
    #[serde(deserialize_with = "nullable")]
    pub read_attributes: Vec<String>,
    #[serde(deserialize_with = "nullable")]
    pub write_attributes: Vec<String>,
    #[serde(
        rename = "AllowedOAuthFlowsUserPoolClient",
        deserialize_with = "nullable"
    )]
    flows_allowed: bool,
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Registration {
    user_pool_id: String,
    pub provider_name: String,
    pub provider_type: String,
    #[serde(deserialize_with = "nullable")]
    pub provider_details: BTreeMap<String, String>,
    #[serde(deserialize_with = "nullable")]
    pub attribute_mapping: BTreeMap<String, String>,
    #[serde(deserialize_with = "nullable")]
    pub idp_identifiers: Vec<String>,
}

impl Registration {
    pub fn detail(&self, name: &str) -> &str {
        self.provider_details.get(name).map_or("", String::as_str)
    }

    /// Where the keys of the provider come from: an address or a document. A sign-in
    /// that began with one cannot end with another.
    pub fn trust(&self) -> String {
        let (address, document) = (self.detail("MetadataURL"), self.detail("MetadataFile"));
        super::digest(&format!("{address}\0{document}"))
    }

    pub fn signs_out(&self) -> bool {
        self.detail("IDPSignout").eq_ignore_ascii_case("true")
    }
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Pool {
    pub id: String,
    #[serde(deserialize_with = "nullable")]
    pub lambda_config: Map<String, Value>,
    #[serde(deserialize_with = "nullable")]
    pub username_attributes: Vec<String>,
    #[serde(deserialize_with = "nullable")]
    username_configuration: Map<String, Value>,
    #[serde(deserialize_with = "nullable")]
    pub schema_attributes: Vec<Schema>,
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Schema {
    pub name: String,
    pub required: bool,
    pub mutable: bool,
}

impl Pool {
    /// Whether the pool tells names apart by their case, too.
    pub fn same_case(&self) -> bool {
        self.username_configuration.get("CaseSensitive") != Some(&Value::Bool(false))
    }
}

pub fn pool(ctx: &Ctx, pools: &dyn Pools, domain: &str) -> Result<Pool> {
    #[derive(Default, Deserialize)]
    #[serde(default, rename_all = "PascalCase")]
    struct Found {
        #[serde(deserialize_with = "nullable")]
        domain: String,
        #[serde(deserialize_with = "nullable")]
        user_pool_id: String,
    }
    let answer = pools.call(ctx, "DescribeUserPoolDomain", json!({"Domain": domain}))?;
    let found: Found = part(answer, "DomainDescription")?;
    if region(&found.user_pool_id).is_none() || found.domain != domain {
        bail!(refuse("No user pool has this domain."));
    }
    let id = found.user_pool_id;
    let answer = pools.call(ctx, "DescribeUserPool", json!({"UserPoolId": id}))?;
    let pool: Pool = part(answer, "UserPool")?;
    if pool.id != id {
        bail!("the owner described another user pool");
    }
    Ok(pool)
}

pub fn client(ctx: &Ctx, pools: &dyn Pools, pool: &str, id: &str) -> Result<Client> {
    let unknown = || refuse("client_id does not name a client of this user pool.");
    if !CLIENT.is_match(id) {
        bail!(unknown());
    }
    let question = json!({"UserPoolId": pool, "ClientId": id});
    match pools.call(ctx, "DescribeUserPoolClient", question) {
        Err(error) if code(&error) == "ResourceNotFoundException" => Err(unknown()),
        Err(error) => Err(error),
        Ok(answer) => {
            let found: Client = part(answer, "UserPoolClient")?;
            if found.client_id != id || found.user_pool_id != pool {
                bail!(unknown());
            }
            Ok(found)
        }
    }
}

pub fn provider(ctx: &Ctx, pools: &dyn Pools, pool: &str, name: &str) -> Result<Registration> {
    let unknown = || refuse("identity_provider does not name a provider of this user pool.");
    let question = json!({"UserPoolId": pool, "ProviderName": name});
    match pools.call(ctx, "DescribeIdentityProvider", question) {
        Err(error) if code(&error) == "ResourceNotFoundException" => Err(unknown()),
        Err(error) => Err(error),
        Ok(answer) => {
            let found: Registration = part(answer, "IdentityProvider")?;
            if found.provider_name != name || found.user_pool_id != pool {
                bail!(unknown());
            }
            Ok(found)
        }
    }
}

/// Whether a form has only these fields, each once and none too long.
pub fn strict(form: &Form, allowed: &[&str], longest: usize) -> bool {
    form.iter().all(|(name, values)| {
        allowed.contains(&name) && matches!(values, [value] if value.len() <= longest)
    })
}

/// Reads the parameters of an authorization code request. Cognito forwards a
/// `login_hint` to other kinds of providers, but not to a SAML one.
pub fn question(raw: &str) -> Result<Form> {
    const ALLOWED: [&str; 11] = [
        "response_type",
        "client_id",
        "redirect_uri",
        "scope",
        "state",
        "nonce",
        "code_challenge",
        "code_challenge_method",
        "identity_provider",
        "lang",
        "login_hint",
    ];
    let asked = Form::parse(raw).filter(|form| strict(form, &ALLOWED, 4096));
    let Some(asked) = asked else {
        bail!(refuse(
            "The sign-in request has a repeated, oversized or unsupported parameter."
        ));
    };
    if asked.has("state") && asked.get("state").is_empty() {
        bail!(refuse(
            "The state parameter is empty. The owner of the user pool would not return it."
        ));
    }
    if asked.get("response_type") != "code" {
        bail!(refuse("Only response_type=code is supported."));
    }
    // As in Cognito, a client can leave PKCE out. A challenge that the emulator could
    // not verify ends here, before anything has changed.
    let proves = asked.has("code_challenge") || asked.has("code_challenge_method");
    if proves
        && !(asked.get("code_challenge_method") == "S256" && nonce(asked.get("code_challenge")))
    {
        bail!(refuse(
            "A sign-in with PKCE needs code_challenge_method=S256 and the code_challenge of a verifier."
        ));
    }
    Ok(asked)
}

fn nonce(text: &str) -> bool {
    let raw = URL_SAFE_NO_PAD.decode(text);
    text.len() == 43 && raw.is_ok_and(|raw| raw.len() == 32)
}

/// Checks a request against the registrations as they are now.
pub fn bind(
    ctx: &Ctx,
    pools: &dyn Pools,
    pool: &str,
    asked: &Form,
) -> Result<(Client, Registration)> {
    let client = client(ctx, pools, pool, asked.get("client_id"))?;
    let mut scopes = asked.get("scope").split_whitespace();
    if !scopes.all(|scope| client.scopes.iter().any(|known| known == scope)) {
        bail!(refuse("The client may not request this scope."));
    }
    let (callback, name) = (asked.get("redirect_uri"), asked.get("identity_provider"));
    if callback.is_empty() || !client.callbacks.iter().any(|known| known == callback) {
        bail!(refuse("redirect_uri is not a callback URL of this client."));
    }
    if !linkable(callback) {
        bail!(refuse(
            "redirect_uri is not an HTTP or HTTPS address, and the page that ends the sign-in cannot open another one."
        ));
    }
    if callback.contains(['?', '#']) {
        // The emulator appends "?code=…" without a look at a query that is there.
        bail!(refuse(
            "redirect_uri has a query or a fragment, to which the owner of the user pool cannot add its answer."
        ));
    }
    if !client.flows_allowed || !client.flows.iter().any(|flow| flow == "code") {
        bail!(refuse(
            "The client does not allow the authorization code flow."
        ));
    }
    let mut supported = client.supported_identity_providers.iter();
    if !supported.any(|known| known == name) {
        bail!(refuse(
            "The client does not support this identity provider."
        ));
    }
    let provider = provider(ctx, pools, pool, name)?;
    let encrypted = provider.detail("EncryptedResponses");
    if provider.provider_type != "SAML" || encrypted.eq_ignore_ascii_case("true") {
        bail!(refuse(
            "Only SAML providers with unencrypted responses are supported."
        ));
    }
    Ok((client, provider))
}

/// The address to which the sign-out of a client leads now.
pub fn sign_out(ctx: &Ctx, pools: &dyn Pools, pool: &str, id: &str, asked: &str) -> Result<String> {
    let client = client(ctx, pools, pool, id)?;
    let address = client.logouts.iter().find(|known| *known == asked);
    let Some(address) = address.filter(|address| !address.is_empty()) else {
        bail!(refuse("logout_uri is not a sign-out URL of this client."));
    };
    if !linkable(address) {
        bail!(refuse(
            "logout_uri is not an HTTP or HTTPS address, and the page that ends the sign-out cannot open another one."
        ));
    }
    Ok(address.clone())
}

impl Pool {
    pub fn triggers(&self) -> Result<Triggers> {
        Triggers::of(self)
    }
}
