//! The APIs, the user pools and the distributions of one emulator that a browser can
//! reach. Only what the emulator states counts: a Host header is never resolved and
//! never read as an upstream URL.
use super::{distribution, names::Distributions};
use crate::{
    clock::Ctx,
    emulator::{Call, Emulator},
    form::Form,
    ports::Naming,
};
use http::{Method, StatusCode};
use serde_json::{Value, json};
use std::collections::BTreeMap;

pub const REGION: &str = "us-east-1";
pub const DISCOVERY: &str = "cognito-idp.us-east-1.amazonaws.com";
pub const APIS: &str = ".execute-api.us-east-1.amazonaws.com";
pub const SIGN_IN: &str = ".auth.us-east-1.amazoncognito.com";

/// How many APIs, and how many user pools, a browser can reach.
const MOST: usize = 32;

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Inventory {
    /// The ID of an API by its host.
    pub apis: BTreeMap<String, String>,
    /// The prefix of a sign-in domain, and the ID of its pool, by its host.
    pub domains: BTreeMap<String, String>,
    pub pools: BTreeMap<String, String>,
    /// The ID of a pool by the path of its OpenID Connect document.
    pub discovery: BTreeMap<String, String>,
    /// The distributions whose pages may call the others, by name or by address.
    pub origins: Distributions,
}

fn within(text: &str, lengths: std::ops::RangeInclusive<usize>, good: impl Fn(u8) -> bool) -> bool {
    lengths.contains(&text.len()) && text.bytes().all(good)
}

fn is_api(id: &str) -> bool {
    within(id, 6..=32, |b| b.is_ascii_lowercase() || b.is_ascii_digit())
}

fn is_pool(id: &str) -> bool {
    id.strip_prefix("us-east-1_")
        .is_some_and(|name| within(name, 1..=64, |b| b.is_ascii_alphanumeric()))
}

fn is_domain(prefix: &str) -> bool {
    within(prefix, 1..=63, |b| {
        b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-'
    }) && !prefix.starts_with('-')
        && !prefix.ends_with('-')
}

impl Inventory {
    /// A part that is missing, unclear or too large leaves no inventory at all.
    pub fn read(ctx: &Ctx, emulator: &Emulator, naming: Naming) -> Option<Self> {
        let mut found = Self {
            origins: distribution::inventory(ctx, emulator, naming)?,
            ..Self::default()
        };
        let rest = apis(ctx, emulator, "/restapis")?;
        let http = apis(ctx, emulator, "/v2/apis")?;
        found.add_apis(&rest, &http)?;
        // The inventory does not wait while a sign-in has reserved the pools. It reads
        // only their names and domains, which a sign-in never changes, and one pool
        // without its MFA requirement must not close every API.
        let pools = pool(ctx, emulator, "ListUserPools", &json!({"MaxResults": MOST}))?;
        let items = pools["UserPools"].as_array()?;
        if !pools["NextToken"].is_null() || items.len() > MOST {
            return None;
        }
        for item in items {
            let id = item["Id"].as_str().filter(|id| is_pool(id))?;
            let answer = pool(
                ctx,
                emulator,
                "DescribeUserPool",
                &json!({"UserPoolId": id}),
            )?;
            found.add_pool(id, &answer["UserPool"])?;
        }
        Some(found)
    }

    /// The two lists share a namespace of host names. An ID that is in both, or twice
    /// in one, belongs to nobody, even if one of them is disabled.
    fn add_apis(&mut self, rest: &Value, http: &Value) -> Option<()> {
        let listed = |value: &Value| value.as_array().cloned();
        // The REST API of the SDKs calls the list "item".
        let (rest_apis, http_apis) = (listed(&rest["item"])?, listed(&http["items"])?);
        let whole = |token: &Value| token.as_str().unwrap_or_default().is_empty();
        if !whole(&rest["position"])
            || !whole(&http["nextToken"])
            || rest_apis.len() + http_apis.len() > MOST
        {
            return None;
        }
        let disabled = |api: &Value| api["disableExecuteApiEndpoint"] == true;
        let mut all: Vec<(String, bool)> = Vec::new();
        for api in &rest_apis {
            all.push((api["id"].as_str()?.into(), !disabled(api)));
        }
        for api in &http_apis {
            let open = match api["protocolType"].as_str()? {
                "HTTP" => !disabled(api),
                "WEBSOCKET" => false,
                _ => return None,
            };
            all.push((api["apiId"].as_str()?.into(), open));
        }
        let mut seen = std::collections::BTreeSet::new();
        for (id, open) in all {
            if !is_api(&id) || !seen.insert(id.clone()) {
                return None;
            }
            if open {
                self.apis.insert(format!("{id}{APIS}"), id);
            }
        }
        Some(())
    }

    fn add_pool(&mut self, id: &str, pool: &Value) -> Option<()> {
        if pool["Id"] != id {
            return None;
        }
        let document = format!("/{id}/.well-known/openid-configuration");
        self.discovery.insert(document, id.into());
        let prefix = pool["Domain"].as_str().unwrap_or_default();
        if prefix.is_empty() {
            return Some(());
        }
        let host = format!("{prefix}{SIGN_IN}");
        if !is_domain(prefix) || self.domains.contains_key(&host) {
            return None;
        }
        self.domains.insert(host.clone(), prefix.into());
        self.pools.insert(host, id.into());
        Some(())
    }

    /// The addresses of the distributions, in a fixed order.
    pub fn pages(&self) -> Vec<String> {
        let mut pages: Vec<_> = self
            .origins
            .keys()
            .map(|name| format!("https://{name}/"))
            .collect();
        pages.sort();
        pages
    }

    /// The distribution with this name. One with an address has a port of its own.
    pub fn distribution(&self, host: &str) -> Option<&str> {
        let id = self.origins.get(host).filter(|_| super::names::named(host));
        id.map(String::as_str)
    }

    /// The names that one listener serves, in a fixed order.
    pub fn names(&self) -> Vec<String> {
        let sites = self.origins.keys().filter(|name| super::names::named(name));
        let mut names: Vec<_> = self
            .apis
            .keys()
            .chain(self.domains.keys())
            .chain(sites)
            .cloned()
            .collect();
        if !self.discovery.is_empty() {
            names.push(DISCOVERY.into());
        }
        names.sort();
        names
    }
}

fn apis(ctx: &Ctx, emulator: &Emulator, path: &str) -> Option<Value> {
    let call = Call::new(REGION, "apigateway", Method::GET, path);
    let (data, status) = emulator.call(ctx, call.query(Form::default())).ok()?;
    (status == 200 && data.len() < 1 << 20)
        .then(|| serde_json::from_slice(&data).ok())
        .flatten()
}

/// Calls the owner of the user pools. Only a complete answer counts.
fn pool(ctx: &Ctx, emulator: &Emulator, operation: &str, input: &Value) -> Option<Value> {
    let target = format!("AWSCognitoIdentityProviderService.{operation}");
    let call = Call::new(REGION, "cognito-idp", Method::POST, "/")
        .header("content-type", "application/x-amz-json-1.1")
        .header("x-amz-target", &target)
        .body(input.to_string());
    let reply = emulator.call_as(ctx, emulator.operator(), call).ok()?;
    let failed = reply
        .headers()
        .get("x-amzn-errortype")
        .is_some_and(|kind| !kind.is_empty());
    if reply.status() != StatusCode::OK || failed || reply.body().len() > 64 << 10 {
        return None;
    }
    let answer: Value = serde_json::from_slice(reply.body()).ok()?;
    (answer.is_object() && answer.get("__type").is_none()).then_some(answer)
}

#[test]
fn an_unclear_inventory_opens_nothing() {
    let rest = |id: &str| json!({"item": [{"id": id}]});
    let http = json!({"items": [
        {"apiId": "bbbbbb", "protocolType": "HTTP"},
        {"apiId": "cccccc", "protocolType": "WEBSOCKET"},
    ]});
    let add = |rest: &Value, http: &Value| {
        let mut found = Inventory::default();
        found.add_apis(rest, http).map(|()| found)
    };
    let found = add(&rest("aaaaaa"), &http).unwrap();
    assert_eq!(
        found.names(),
        [format!("aaaaaa{APIS}"), format!("bbbbbb{APIS}")]
    );
    assert!(add(&rest("cccccc"), &http).is_none(), "one name for two");
    assert!(add(&rest("../../"), &http).is_none());
    assert!(add(&json!({}), &http).is_none(), "no list");
    assert!(add(&json!({"item": [], "position": "x"}), &http).is_none());
    let mut found = Inventory::default();
    let pool = json!({"Id": "us-east-1_A", "Domain": "desk"});
    assert!(found.add_pool("us-east-1_A", &pool).is_some());
    assert!(found.add_pool("us-east-1_A", &pool).is_none(), "twice");
    assert!(found.add_pool("us-east-1_B", &pool).is_none());
    assert_eq!(found.pools[&format!("desk{SIGN_IN}")], "us-east-1_A");
}
