//! Claims mapping policies and their references from service principals.
use super::{
    State,
    answer::{
        ABSENT, Answer, CONFLICT, DENIED, Fields, INVALID, Item, Outcome, Refusal, UNAVAILABLE,
        correct, created, ok, page,
    },
    json::{items, object, strings},
    operations::Caller,
    query::{FILTER, SELECT, Selection, name_filter, selection},
    wire::{Call, JSON, parameters},
};
use crate::claims::Mapping;
use http::Method;
use tenka_sim_rules::entra::{
    directory::{MAX_APPLICATIONS, MAX_DEFINITION_BYTES},
    permissions::Permission,
};

const ADDRESS: &str = "https://graph.microsoft.com/v1.0/policies/claimsMappingPolicies/";
const FIELDS: [&str; 4] = ["id", "displayName", "definition", "isOrganizationDefault"];

pub(super) struct Policy {
    pub id: String,
    pub name: String,
    pub definition: String,
    pub mapping: Mapping,
}

impl Policy {
    fn fields(&self, selected: Option<&Selection>) -> Fields {
        let mut fields = Fields::from([
            ("id", (&self.id).into()),
            ("displayName", (&self.name).into()),
            ("definition", [&self.definition].into_iter().collect()),
            ("isOrganizationDefault", Item::Flag(false)),
        ]);
        fields.retain(|name, _| selected.is_none_or(|fields| fields.contains(*name)));
        fields
    }
}

/// This directory supports only additive mappings from fields that it owns:
/// no literals, transformations, roles or IDs that a caller selects.
pub(super) fn compile(definition: &str) -> Option<Mapping> {
    let outer = object(definition, &["ClaimsMappingPolicy"])?;
    let policy = object(
        outer.get("ClaimsMappingPolicy"),
        &["Version", "IncludeBasicClaimSet", "ClaimsSchema"],
    )?;
    let schema = items(policy.get("ClaimsSchema"))?;
    if policy.get("Version") != "1"
        || policy.field("IncludeBasicClaimSet") != "true"
        || !(1..=3).contains(&schema.len())
    {
        return None;
    }
    let mut mapping = Mapping::default();
    for item in schema {
        let item = object(&item, &["Source", "ID", "SamlClaimType"])?;
        let target = item.field("SamlClaimType");
        let target =
            target.strip_prefix("http://schemas.xmlsoap.org/ws/2005/05/identity/claims/")?;
        let claim = match (target, item.field("ID").as_str()) {
            ("emailaddress", "userprincipalname") => &mut mapping.upn_as_email,
            ("nameidentifier", "objectid") => &mut mapping.object_id_as_subject,
            ("name", "userprincipalname") => &mut mapping.upn_as_name,
            _ => return None,
        };
        if item.field("Source") != "user" || std::mem::replace(claim, true) {
            return None;
        }
    }
    Some(mapping)
}

impl State {
    pub(super) fn policy_operation(&mut self, call: &Call, caller: Caller) -> Option<Outcome> {
        let parts: Vec<_> = call.path.split('/').collect();
        match parts[..] {
            ["policies", "claimsMappingPolicies", ref rest @ ..] => {
                Some(self.policies(rest, call, caller))
            }
            [
                "servicePrincipals",
                id,
                "claimsMappingPolicies",
                ref rest @ ..,
            ] => Some(self.references(id, rest, call, caller)),
            _ => None,
        }
    }

    fn policies(&mut self, rest: &[&str], call: &Call, caller: Caller) -> Outcome {
        let read = call.is(&Method::GET);
        if let Some(scope) = caller.client()
            && (!scope.reads_policies() || !read && !scope.has(Permission::WritePolicies))
        {
            return Err(DENIED);
        }
        match rest {
            [] | [_] if read && call.body.is_empty() => {
                let policy = match rest.first() {
                    Some(id) => Some(self.policies.get(*id).ok_or(ABSENT)?),
                    None => None,
                };
                let (name, selected) = options(call.query, policy.is_none()).ok_or(INVALID)?;
                match policy {
                    Some(policy) => ok(policy.fields(selected.as_ref())),
                    None => self.list(|policy| {
                        let name = name.as_deref();
                        name.is_none_or(|name| name == policy.name.as_bytes())
                            .then(|| policy.fields(selected.as_ref()))
                    }),
                }
            }
            [] if call.is(&Method::POST) && call.plain(JSON) => self.create_policy(call.body),
            _ => Err(INVALID),
        }
    }

    fn references(&mut self, id: &str, rest: &[&str], call: &Call, caller: Caller) -> Outcome {
        if let Some(scope) = caller.client()
            && !(scope.reads_policies() && scope.has(Permission::WriteApplications))
        {
            return Err(DENIED);
        }
        let app = self.principal(id).filter(|app| app.role.is_some());
        let app = app.ok_or(ABSENT)?;
        let attached = app.policy.clone();
        let method = call.method.as_str();
        if method == "GET" && call.body.is_empty() && rest.is_empty() {
            let (name, selected) = options(call.query, true).ok_or(INVALID)?;
            return self.list(|policy| {
                let name = name.as_deref();
                let found = name.is_none_or(|name| name == policy.name.as_bytes())
                    && attached.as_ref() == Some(&policy.id);
                found.then(|| policy.fields(selected.as_ref()))
            });
        }
        if !call.query.is_empty() {
            return Err(INVALID);
        }
        let object = app.id.clone();
        let next = match (method, rest) {
            ("POST", ["$ref"]) if call.media == JSON => {
                Some(self.reference(call.body, attached.as_deref())?)
            }
            ("DELETE", [policy, "$ref"]) if call.body.is_empty() => {
                if attached.as_deref() != Some(*policy) {
                    return Err(ABSENT);
                }
                None
            }
            _ => return Err(INVALID),
        };
        if let Some(store) = &self.store
            && !store.refer(
                &object,
                attached.as_deref(),
                next.as_deref(),
                &self.names.tenant,
            )
        {
            return Err(UNAVAILABLE);
        }
        self.apps.get_mut(&object).ok_or(UNAVAILABLE)?.policy = next;
        Ok(Answer::DONE)
    }

    /// The policy that a request names. An application has at most one.
    fn reference(&self, body: &str, attached: Option<&str>) -> Result<String, Refusal> {
        let address = object(body, &["@odata.id"])
            .ok_or(INVALID)?
            .field("@odata.id");
        let id = address
            .strip_prefix(ADDRESS)
            .filter(|id| !id.is_empty() && !id.contains(['/', '?', '#', '%']))
            .ok_or(INVALID)?;
        if !self.policies.contains_key(id) {
            return Err(ABSENT);
        }
        match attached {
            None => Ok(id.into()),
            Some(attached) if attached == id => Err(correct("The reference already exists.")),
            Some(_) => Err(correct("A different policy is assigned.")),
        }
    }

    fn list(&self, row: impl Fn(&Policy) -> Option<Fields>) -> Outcome {
        page(self.policies.values().filter_map(row).collect())
    }

    fn create_policy(&mut self, body: &str) -> Outcome {
        let names = ["displayName", "definition", "isOrganizationDefault"];
        let values = object(body, &names).ok_or(INVALID)?;
        let name = values.field("displayName");
        let mut definitions = strings(values.get("definition")).ok_or(INVALID)?;
        let definition = definitions.pop().unwrap_or_default();
        if name.is_empty()
            || values.get("isOrganizationDefault") != "false"
            || !definitions.is_empty()
            || definition.len() > MAX_DEFINITION_BYTES
        {
            return Err(INVALID);
        }
        let mapping = compile(&definition).ok_or(INVALID)?;
        if self.policies.len() >= MAX_APPLICATIONS {
            return Err(CONFLICT);
        }
        let policy = Policy {
            id: self.id()?,
            name,
            definition,
            mapping,
        };
        if let Some(store) = &self.store
            && !store.add_policy(&policy, &self.names.tenant)
        {
            return Err(UNAVAILABLE);
        }
        let fields = policy.fields(None);
        self.policies.insert(policy.id.clone(), policy);
        created(fields)
    }
}

/// The name of the filter and the selected fields. Only a list has a filter.
fn options(query: &str, list: bool) -> Option<(Option<Vec<u8>>, Option<Selection>)> {
    let (mut name, mut selected) = (None, None);
    for (key, value) in parameters(query)? {
        match key.as_str() {
            FILTER if list => name = Some(name_filter(&value)?),
            SELECT => selected = Some(selection(&value, |field| FIELDS.contains(&field))?),
            _ => return None,
        }
    }
    Some((name, selected))
}
