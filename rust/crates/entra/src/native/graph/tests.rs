//! One test for each group of operations, through the requests of a client.
use super::*;
use crate::{Applications, Arrival, DirectoryAccess};
use serde_json::{Value, json};
use std::sync::atomic::{AtomicU64, Ordering::SeqCst};
use tenka_sim_core::Task;

const GRAPH: &str = "https://graph.microsoft.com/v1.0";
const TEMPLATE: &str = "applicationTemplates/8adf8e6e-67b2-4cf2-a259-e3dc5476c621/instantiate";
const POLICIES: &str = "policies/claimsMappingPolicies";

/// Seconds that only a test moves.
#[derive(Default)]
struct Clock(AtomicU64);

impl tenka_sim_core::Host for Clock {
    fn unix_millis(&self) -> i64 {
        1_800_000_000_000 + self.0.load(SeqCst) as i64 * 1000
    }
    fn unix_nanos(&self) -> i128 {
        i128::from(self.unix_millis()) * 1_000_000
    }
    fn elapsed(&self) -> Duration {
        Duration::from_secs(self.0.load(SeqCst))
    }
    fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
        openssl::rand::rand_bytes(bytes).map_err(|error| error.to_string())
    }
    fn sleep(&self, _: Duration) -> Task {
        unreachable!()
    }
    fn spawn(&self, _: Task) {
        unreachable!()
    }
    fn log(&self, _: &str) {}
}

struct Fixture {
    clock: Arc<Clock>,
    directory: Arc<Directory>,
    operator: String,
}

/// An application with a service principal.
struct Client {
    object: String,
    client: String,
    principal: String,
}

fn text(value: &Value) -> String {
    value.as_str().unwrap().to_owned()
}

impl Fixture {
    fn new() -> Self {
        Self::with(Directory::new)
    }
    fn with(make: impl FnOnce(Host) -> Result<(Arc<Directory>, String), String>) -> Self {
        let clock = Arc::new(Clock::default());
        let (directory, operator) = make(clock.clone()).unwrap();
        Self {
            clock,
            directory,
            operator,
        }
    }

    fn send(&self, token: &str, method: &str, path: &str, media: &str, body: &str) -> (u16, Value) {
        let mut request = http::Request::builder().method(method).uri(path);
        if !token.is_empty() {
            request = request.header("Authorization", format!("Bearer {token}"));
        }
        if !body.is_empty() {
            request = request.header("Content-Type", media);
        }
        let mut request = request.body(body.as_bytes().to_vec()).unwrap();
        request.extensions_mut().insert(Arrival {
            peer: ([127, 0, 0, 1], 1).into(),
            tls: true,
            absolute: false,
        });
        let reply = self.directory.handle(&request);
        let body = serde_json::from_slice(reply.body()).unwrap_or_default();
        (reply.status().as_u16(), body)
    }
    fn call(&self, token: &str, method: &str, path: &str, body: Value) -> (u16, Value) {
        let body = if body.is_null() {
            String::new()
        } else {
            body.to_string()
        };
        let path = format!("/v1.0/{path}");
        self.send(token, method, &path, "application/json", &body)
    }
    fn get(&self, token: &str, path: &str) -> (u16, Value) {
        self.call(token, "GET", path, Value::Null)
    }
    /// A request that the operator sends and that has to work.
    fn done(&self, method: &str, path: &str, body: Value) -> Value {
        let (status, answer) = self.call(&self.operator, method, path, body);
        assert!(status < 300, "{method} {path}: {status} {answer}");
        answer
    }

    fn client(&self, permissions: &[&str]) -> Client {
        let app = self.done("POST", "applications", json!({"displayName": "Client"}));
        let body = json!({"appId": app["appId"]});
        let principal = text(&self.done("POST", "servicePrincipals", body)["id"]);
        for permission in permissions {
            let body = json!({"principalId": principal, "appRoleId": permission,
                "resourceId": self.directory.graph_id()});
            let path = format!("servicePrincipals/{principal}/appRoleAssignments");
            self.done("POST", &path, body);
        }
        Client {
            object: text(&app["id"]),
            client: text(&app["appId"]),
            principal,
        }
    }
    fn password(&self, client: &Client) -> String {
        let path = format!("applications/{}/addPassword", client.object);
        let body = json!({"passwordCredential": {"displayName": "x"}});
        text(&self.done("POST", &path, body)["secretText"])
    }
    fn token(&self, client: &Client, password: &str) -> (u16, Value) {
        let path = format!("/{}/oauth2/v2.0/token", self.directory.tenant_id());
        let form = format!(
            "grant_type=client_credentials&client_id={}&client_secret={password}&scope=https%3A%2F%2Fgraph.microsoft.com%2F.default",
            client.client
        );
        self.send(
            "",
            "POST",
            &path,
            "application/x-www-form-urlencoded",
            &form,
        )
    }
    /// The access token of a new client.
    fn login(&self, permissions: &[&str]) -> String {
        let client = self.client(permissions);
        text(&self.token(&client, &self.password(&client)).1["access_token"])
    }

    /// An application from the template, with the user assigned to it.
    fn museum(&self) -> Client {
        let made = self.done("POST", TEMPLATE, json!({"displayName": "Museum"}));
        let principal = text(&made["servicePrincipal"]["id"]);
        let body = json!({"principalId": self.directory.subject().1, "resourceId": principal,
            "appRoleId": made["servicePrincipal"]["appRoles"][0]["id"]});
        let path = format!("servicePrincipals/{principal}/appRoleAssignedTo");
        self.done("POST", &path, body);
        Client {
            object: text(&made["application"]["id"]),
            client: text(&made["application"]["appId"]),
            principal,
        }
    }
    fn certificate(&self, app: &Client) -> String {
        let path = format!(
            "servicePrincipals/{}/addTokenSigningCertificate",
            app.principal
        );
        text(&self.done("POST", &path, json!({"displayName": "CN=Museum"}))["thumbprint"])
    }
    fn select(&self, app: &Client, thumbprint: &str) {
        let body = json!({"preferredSingleSignOnMode": "saml", "appRoleAssignmentRequired": true,
            "preferredTokenSigningKeyThumbprint": thumbprint});
        self.done(
            "PATCH",
            &format!("servicePrincipals/{}", app.principal),
            body,
        );
    }
}

fn policy() -> Value {
    let definition = json!({"ClaimsMappingPolicy": {"Version": 1, "IncludeBasicClaimSet": "true",
        "ClaimsSchema": [{"Source": "user", "ID": "userprincipalname",
            "SamlClaimType": "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress"}]}});
    json!({"displayName": "Mail", "definition": [definition.to_string()], "isOrganizationDefault": false})
}

#[test]
fn a_client_needs_each_step_of_its_registration() {
    let f = Fixture::new();
    let client = f.client(&[]);
    let password = f.password(&client);
    assert_eq!(f.token(&client, &password).0, 401, "without a permission");
    let client = f.client(&[APPLICATION_READ_ALL]);
    let password = f.password(&client);
    let path = format!("applications/{}", client.object);
    let body = json!({"passwordCredential": {"displayName": "x"}});
    let again = f.call(&f.operator, "POST", &format!("{path}/addPassword"), body);
    assert_eq!(again.0, 409, "one password");
    assert_eq!(f.token(&client, &f.operator).0, 401);
    let (status, answer) = f.token(&client, &password);
    assert_eq!((status, &answer["token_type"]), (200, &json!("Bearer")));
    let token = text(&answer["access_token"]);
    assert_eq!(f.get(&token, "applications").0, 200);
    assert_eq!(f.get("", "applications").0, 401);
    let body = json!({"displayName": "x"});
    assert_eq!(f.call(&token, "POST", TEMPLATE, body).0, 403);
    let shown = f
        .get(&token, &format!("{path}?$select=passwordCredentials"))
        .1;
    assert!(!shown.to_string().contains(&password));
    f.clock.0.store(599, SeqCst);
    assert_eq!(f.get(&token, "applications").0, 200);
    f.clock.0.store(600, SeqCst);
    assert_eq!(f.get(&token, "applications").0, 401, "after its lifetime");
    let token = text(&f.token(&client, &password).1["access_token"]);
    f.done("DELETE", &path, Value::Null);
    assert_eq!(
        f.get(&token, "applications").0,
        401,
        "after its registration"
    );
}

#[test]
fn the_rest_of_a_long_body_ends_the_connection() {
    let f = Fixture::new();
    let send = |length| {
        let mut request = http::Request::new(vec![b' '; length]);
        request.extensions_mut().insert(Arrival {
            peer: ([127, 0, 0, 1], 1).into(),
            tls: true,
            absolute: false,
        });
        let reply = f.directory.handle(&request);
        let close = reply.headers().get("Connection").cloned();
        (reply.status().as_u16(), close.is_some())
    };
    assert_eq!(send(16 << 10), (401, false));
    assert_eq!(send((16 << 10) + 1), (400, true));
}

#[test]
fn consent_adds_only_what_a_request_needs() {
    let f = Fixture::new();
    let token = f.login(&[APPLICATION_READ_ALL]);
    assert_eq!(f.get(&token, "users").0, 403);
    let said = Arc::new(Mutex::new(Vec::new()));
    let heard = said.clone();
    f.directory.consent_to(Box::new(move |name, permission| {
        heard.lock().unwrap().push(format!("{name}: {permission}"));
    }));
    for _ in 0..2 {
        assert_eq!(f.get(&token, "users").0, 200);
        assert_eq!(f.get(&token, "organization").0, 200);
    }
    let body = json!({"displayName": "x"});
    assert_eq!(f.call(&token, "POST", "applications", body).0, 403);
    let expected = ["Client: User.Read.All", "Client: Organization.Read.All"];
    assert_eq!(*said.lock().unwrap(), expected);
}

#[test]
fn a_change_of_the_application_retires_a_signer() {
    let f = Fixture::new();
    let app = f.museum();
    let access = f.directory.bind_saml(&app.principal).unwrap();
    let (tenant, user) = access.subject();
    assert!(access.signing_certificate().is_err());
    assert!(access.assertion_mapping(&tenant, &user).is_none());
    let (one, two) = (f.certificate(&app), f.certificate(&app));
    f.select(&app, &one);
    assert!(access.assertion_mapping(&tenant, &user).is_some());
    assert!(access.assertion_mapping(&user, &user).is_none());
    let first = access.signing_certificate().unwrap();
    assert!(first.signer.sign(b"x").is_ok());
    f.select(&app, &two);
    assert!(first.signer.sign(b"x").is_err(), "another certificate");
    let found = Enterprise(f.directory.clone()).by_client(&app.client.to_uppercase());
    let second = found.unwrap().signing.unwrap();
    assert_ne!(first.signer.public(), second.signer.public());
    assert!(second.signer.sign(b"x").is_ok());
    let path = format!("servicePrincipals/{}/appRoleAssignedTo", app.principal);
    let assigned = f.done("GET", &path, Value::Null);
    let assignment = text(&assigned["value"][0]["id"]);
    f.done("DELETE", &format!("{path}/{assignment}"), Value::Null);
    assert!(second.signer.sign(b"x").is_err(), "without the user");
    f.done(
        "DELETE",
        &format!("applications/{}", app.object),
        Value::Null,
    );
    assert!(access.signing_certificate().is_err());
    assert!(f.directory.bind_saml(&app.principal).is_err());
}

#[test]
fn the_tenant_has_one_user_who_is_never_invited() {
    let f = Fixture::new();
    let token = f.login(&[APPLICATION_READ_ALL, USER_READ_ALL, USER_INVITE_ALL]);
    let user = f
        .get(&token, &format!("users/{}", f.directory.subject().1))
        .1;
    let mail = text(&user["mail"]);
    assert_eq!(
        f.get(&token, &format!("users/{}", mail.replace('@', "%40")))
            .0,
        200
    );
    let query = format!(
        "users?$filter=mail%20eq%20%27{}%27&$select=id",
        mail.to_uppercase()
    );
    assert_eq!(
        f.get(&token, &query).1["value"],
        json!([{"id": user["id"]}])
    );
    for (address, reason) in [(mail.as_str(), "already exists"), ("a@example.com", "")] {
        let body =
            json!({"invitedUserEmailAddress": address, "inviteRedirectUrl": "https://a.example/"});
        let (status, answer) = f.call(&token, "POST", "invitations", body);
        assert_eq!(status, 400, "{address}");
        assert!(
            answer["error"]["message"]
                .as_str()
                .unwrap()
                .contains(reason)
        );
    }
    assert_eq!(f.get(&token, "groups").0, 403);
}

#[test]
fn a_kept_directory_has_one_owner() {
    let folder = tempfile::tempdir().unwrap();
    let connect = || rusqlite::Connection::open(folder.path().join("directory.db")).unwrap();
    let open = || Fixture::with(|host| Directory::open(connect(), host));
    let f = open();
    let app = f.museum();
    f.select(&app, &f.certificate(&app));
    let policy = text(&f.done("POST", POLICIES, policy())["id"]);
    let references = format!("servicePrincipals/{}/claimsMappingPolicies", app.principal);
    let body = json!({"@odata.id": format!("{GRAPH}/{POLICIES}/{policy}")});
    f.done("POST", &format!("{references}/$ref"), body);
    let access = f.directory.bind_saml(&app.principal).unwrap();
    let signer = access.signing_certificate().unwrap().signer;
    assert!(signer.sign(b"x").is_ok());

    let next = open();
    assert!(signer.sign(b"x").is_err(), "the previous owner");
    assert!(access.signing_certificate().is_err());
    assert_eq!(f.get(&f.operator, "applications").0, 503);
    assert_eq!(f.token(&app, "x").0, 503);
    assert_eq!(next.directory.subject(), f.directory.subject());
    assert_eq!(next.get(&f.operator, "applications").0, 401);
    let kept = next.done("GET", &references, Value::Null);
    assert_eq!(text(&kept["value"][0]["id"]), policy);
    let found = Enterprise(next.directory.clone())
        .by_client(&app.client)
        .unwrap();
    assert!(found.assigned && found.mapping.upn_as_email);
    assert!(found.signing.is_none(), "keys are not kept");

    let damage = "UPDATE entra_saml SET settings='{ }'";
    connect().execute(damage, []).unwrap();
    let refused = Directory::open(connect(), next.clock.clone());
    assert_eq!(
        refused.err().unwrap(),
        "invalid stored application settings"
    );
    assert_eq!(
        next.get(&next.operator, "applications").0,
        200,
        "a refused owner changes nothing"
    );
}
