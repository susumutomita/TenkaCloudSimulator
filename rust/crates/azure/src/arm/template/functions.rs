//! The functions of templates that read the deployment. The expression rules
//! have the rest of the language.
use super::{
    Deployment, Function, Outcome, Seen, Stop, fail, lower, same, spec, store, text, values::data,
};
use crate::arm::{
    call::parse_id,
    spec::{Kind, Type},
};
use serde_json::{Value, json};
use std::{
    collections::BTreeMap,
    rc::Rc,
    sync::{Arc, LazyLock},
};
use tenka_sim_rules::azure::{
    ENV, SUBSCRIPTION, TENANT,
    expression::evaluate::{Budget, Data, DeploymentTime, Host, Signature, copy_index},
    expression::{Dialect, Node},
    template::{Site, argument, joined_id, resource_id},
};

struct Functions<'d, 'c> {
    deployment: &'d mut Deployment<'c>,
    site: &'d Rc<Site>,
    /// Why the evaluation ended, if not because of a fault.
    stop: Option<Stop>,
}

impl Host for Functions<'_, '_> {
    fn signature(&self, name: &str) -> Option<Signature> {
        let (least, most) = match name {
            "parameters" | "variables" => (1, Some(1)),
            "copyindex" => (0, Some(2)),
            "deployment" | "environment" | "subscription" | "resourcegroup" | "newguid" => {
                (0, Some(0))
            }
            "resourceid" | "subscriptionresourceid" | "tenantresourceid" => (2, None),
            "extensionresourceid" => (3, None),
            "reference" => (1, Some(3)),
            "references" => (1, Some(2)),
            "utcnow" => (0, Some(1)),
            _ => match self.deployment.functions.get(name) {
                Some(f) if self.site.private.is_none() => {
                    (f.parameters.len(), Some(f.parameters.len()))
                }
                _ if name.starts_with("list") => (0, None),
                _ => return None,
            },
        };
        Some(Signature {
            least,
            most,
            plain: matches!(name, "parameters" | "variables"),
        })
    }

    fn call(
        &mut self,
        budget: &mut Budget<'_>,
        name: &str,
        args: Vec<Data>,
        shown: &str,
    ) -> Result<Data, String> {
        self.deployment
            .function(budget, name, &args, shown, self.site)
            .map_err(|stop| match stop {
                Stop::Fault(message) => message,
                other => {
                    self.stop = Some(other);
                    String::new()
                }
            })
    }
}

/// The documented value of `environment()` in global Azure. The simulator
/// never contacts these addresses.
static PUBLIC_CLOUD: LazyLock<Data> = LazyLock::new(|| {
    data(&json!({
        "name":"AzureCloud","gallery":"https://gallery.azure.com/",
        "graph":"https://graph.windows.net/","portal":"https://portal.azure.com",
        "graphAudience":"https://graph.windows.net/",
        "activeDirectoryDataLake":"https://datalake.azure.net/",
        "batch":"https://batch.core.windows.net/","media":"https://rest.media.azure.net",
        "sqlManagement":"https://management.core.windows.net:8443/",
        "resourceManager":"https://management.azure.com/",
        "vmImageAliasDoc":"https://raw.githubusercontent.com/Azure/azure-rest-api-specs/master/arm-compute/quickstart-templates/aliases.json",
        "authentication":{"loginEndpoint":"https://login.microsoftonline.com/","tenant":"common",
            "identityProvider":"AAD","audiences":["https://management.core.windows.net/",
                "https://management.azure.com/"]},
        "suffixes":{"acrLoginServer":".azurecr.io",
            "azureDatalakeAnalyticsCatalogAndJob":"azuredatalakeanalytics.net",
            "azureDatalakeStoreFileSystem":"azuredatalakestore.net",
            "azureFrontDoorEndpointSuffix":"azurefd.net","keyvaultDns":".vault.azure.net",
            "sqlServerHostname":".database.windows.net","storage":"core.windows.net"}
    }))
});

fn fault<T>(message: impl Into<String>) -> Outcome<T> {
    Err(Stop::Fault(message.into()))
}

fn full(mode: &Data) -> bool {
    matches!(mode, Data::Text(text) if same(text, "Full"))
}

impl Deployment<'_> {
    /// The value of an expression at its place.
    pub(super) fn compute(
        &mut self,
        b: &mut Budget<'_>,
        node: &Node,
        site: &Rc<Site>,
    ) -> Outcome<Data> {
        let mut host = Functions {
            deployment: self,
            site,
            stop: None,
        };
        let result = b.eval_with(node, Dialect::Template, &mut host);
        match host.stop {
            Some(stop) => Err(stop),
            None => Ok(result?),
        }
    }

    fn function(
        &mut self,
        b: &mut Budget<'_>,
        name: &str,
        args: &[Data],
        shown: &str,
        site: &Rc<Site>,
    ) -> Outcome<Data> {
        let subscription = format!("/subscriptions/{SUBSCRIPTION}");
        Ok(match name {
            "parameters" | "variables" => {
                let given = argument(&args[0], "name of a parameter or variable")?;
                b.grow(given.len())?;
                if name == "parameters" {
                    self.parameter(&lower(given), shown, site)?
                } else {
                    self.variable(b, &lower(given), shown, site)?
                }
            }
            "copyindex" => copy_index(&site.active, &site.copies, args)?,
            "deployment" => {
                b.step(self.parameters.len())?;
                self.itself()
            }
            "environment" => PUBLIC_CLOUD.clone(),
            "subscription" => data(&json!({
                "id":subscription,"subscriptionId":SUBSCRIPTION,"tenantId":TENANT,
                "displayName":ENV
            })),
            "resourcegroup" => data(&self.group),
            "resourceid" => resource_id(b, text(&self.group, "name"), args)?,
            "subscriptionresourceid" => match &args[0] {
                Data::Text(first) if first.contains('/') => joined_id(b, &[&subscription], args)?,
                Data::Text(id) => joined_id(b, &["/subscriptions", id], &args[1..])?,
                _ => joined_id(b, &["/subscriptions", ""], &args[1..])?,
            },
            "tenantresourceid" => joined_id(b, &[""], args)?,
            "extensionresourceid" => {
                let scope = match &args[0] {
                    Data::Text(scope) => scope.strip_suffix('/').unwrap_or(scope),
                    _ => "",
                };
                joined_id(b, &[scope], &args[1..])?
            }
            "reference" => self.reference(b, args, site)?,
            "references" => self.references(b, args, site)?,
            "utcnow" => {
                let now = self.call.now;
                let time = if site.default {
                    DeploymentTime::ParameterDefault {
                        unix_seconds: now.unix_timestamp(),
                        nanos: now.nanosecond(),
                    }
                } else {
                    DeploymentTime::OutsideDefault
                };
                time.utc_now(args)?
            }
            "newguid" if site.default => Data::Text(self.call.uuid()?.into()),
            "newguid" => {
                return fault(
                    "The template function 'newGuid' is only allowed in the default value of a parameter.",
                );
            }
            _ => match self.functions.get(name).cloned() {
                Some(f) if site.private.is_none() => self.user(b, name, &f, args)?,
                _ => {
                    return fault(format!(
                        "The template function '{name}' would return keys or secrets, which the simulator does not have."
                    ));
                }
            },
        })
    }

    fn parameter(&mut self, name: &str, shown: &str, site: &Site) -> Outcome<Data> {
        let found = match &site.private {
            Some(private) => private.get(name).cloned(),
            None => self.parameters.get(name).map(|p| {
                self.secret |= p.kind.secure();
                p.value.clone()
            }),
        };
        found.ok_or_else(|| {
            Stop::Fault(format!(
                "The template parameter '{shown}' is not found. Please see https://aka.ms/arm-syntax-parameters for usage details."
            ))
        })
    }

    /// Evaluate a variable on its first use.
    fn variable(
        &mut self,
        b: &mut Budget<'_>,
        name: &str,
        shown: &str,
        site: &Site,
    ) -> Outcome<Data> {
        let found = self
            .variables
            .get_mut(name)
            .filter(|_| site.private.is_none() && !site.default);
        let Some(variable) = found else {
            return fault(format!(
                "The template variable '{shown}' is not found. Please see https://aka.ms/arm-syntax-variables for usage details."
            ));
        };
        if variable.busy {
            return fault(format!("The template variable '{shown}' refers to itself."));
        }
        let (result, secret) = match &variable.result {
            Some(result) => result.clone(),
            None => {
                variable.busy = true;
                let (declared, repeated) = (variable.value.clone(), variable.repeated);
                let outer = std::mem::take(&mut self.secret);
                let site = Rc::new(Site {
                    fixed: true,
                    ..Site::default()
                });
                let result = b.deeper(|b| {
                    if repeated {
                        self.repeat(b, name, &declared, &site)
                    } else {
                        self.evaluate(b, &declared, &site)
                    }
                });
                let secret = std::mem::replace(&mut self.secret, outer);
                let result = result.map(|value| (value, secret));
                if let Some(variable) = self.variables.get_mut(name) {
                    variable.busy = false;
                    variable.result = result.as_ref().ok().cloned();
                }
                result?
            }
        };
        self.secret |= secret;
        Ok(result)
    }

    fn user(
        &mut self,
        b: &mut Budget<'_>,
        name: &str,
        f: &Function,
        args: &[Data],
    ) -> Outcome<Data> {
        let mut private = BTreeMap::new();
        for ((parameter, kind), arg) in f.parameters.iter().zip(args) {
            if !kind.accepts(arg) {
                return fault(format!(
                    "The parameter '{parameter}' of the function '{name}' must be of type '{}'.",
                    kind.name()
                ));
            }
            private.insert(lower(parameter), arg.clone());
        }
        let site = Site {
            fixed: true,
            private: Some(Arc::new(private)),
            ..Site::default()
        };
        let value = self.evaluate(b, &f.output, &site.into())?;
        if !f.kind.accepts(&value) {
            return fault(format!(
                "The function '{name}' must return a value of type '{}'.",
                f.kind.name()
            ));
        }
        Ok(value)
    }

    /// The value of `deployment()`.
    fn itself(&self) -> Data {
        let word = |text: &str| Data::Text(text.into());
        let parameters = Value::Object(self.shown_parameters());
        let properties = BTreeMap::from([
            ("template".into(), self.public.clone()),
            ("templateHash".into(), word(&self.hash)),
            ("parameters".into(), data(&parameters)),
            ("mode".into(), word(&self.mode)),
            ("provisioningState".into(), word("Accepted")),
        ]);
        Data::object(BTreeMap::from([
            ("name".into(), word(self.name)),
            ("properties".into(), Data::object(properties)),
        ]))
    }

    /// The resource that `reference` names, and the api-version with which
    /// this template declares it.
    fn target(&self, b: &mut Budget<'_>, name: &str) -> Outcome<(String, &'static str)> {
        let found = self.named(b, name)?;
        let mut live = found.iter().filter(|i| !self.resources[**i].skipped);
        let one = match (live.next(), live.next()) {
            (Some(one), None) => Some(one),
            (Some(_), Some(_)) => {
                return fault(
                    "The template function 'reference' names more than one resource of the template.",
                );
            }
            _ if name.starts_with('/') => return Ok((name.into(), "")),
            _ => found.first(),
        };
        match one.map(|at| &self.resources[*at]) {
            Some(p) => Ok((p.id.clone(), &p.kind.provider().version)),
            None => fault(
                "The template function 'reference' names a resource that is not defined in the template. Please see https://aka.ms/arm-syntax-resources for usage details.",
            ),
        }
    }

    /// Read the current state of a resource. Before the deployment the whole
    /// expression has to wait.
    fn reference(&mut self, b: &mut Budget<'_>, args: &[Data], site: &Site) -> Outcome<Data> {
        let name = argument(&args[0], "resource name or identifier")?;
        if site.fixed {
            return fault(
                "The template function 'reference' is not expected at this location. Please see https://aka.ms/arm-functions for usage details.",
            );
        }
        if !self.running {
            return Err(Stop::Later);
        }
        let (id, mut version) = self.target(b, name)?;
        if let Some(given) = args.get(1).filter(|given| **given != Data::Null) {
            version = argument(given, "api-version")?;
        }
        let whole = args.get(2).is_some_and(full);
        if let Some(mode) = args.get(2)
            && !whole
            && !matches!(mode, Data::Text(text) if same(text, "Properties"))
        {
            return fault(
                "The third argument of the template function 'reference' must be 'Full'.",
            );
        }
        if version.is_empty() {
            return fault(
                "The template function 'reference' needs an api-version for a resource that this template does not deploy.",
            );
        }
        self.read(b, &id, version, whole)
    }

    /// The state of a resource. One body reads each resource once, so
    /// repeating `reference` costs no more than any other function.
    fn read(&mut self, b: &mut Budget<'_>, id: &str, version: &str, whole: bool) -> Outcome<Data> {
        let named = parse_id(id).and_then(|(key, kind)| Some((key, spec::find_type(&kind)?)));
        let Some((key, t)) = named else {
            return Err(fail(
                404,
                "ResourceNotFound",
                "The template function 'reference' names a resource that was not found in this subscription.",
            )
            .into());
        };
        let supported = &t.provider().version;
        if supported != version {
            return Err(fail(
                400,
                "NoRegisteredProviderFound",
                format!(
                    "No registered resource provider found for the api-version that the template function 'reference' asks for and the type '{}'. The supported api-versions are '{supported}'.",
                    t.full
                ),
            )
            .into());
        }
        let found = match self.seen.get(&key) {
            Some(found) => found.clone(),
            None => {
                let (document, size) = self.stored(t, id, &key)?.ok_or_else(|| {
                    fail(
                        404,
                        "ResourceNotFound",
                        format!(
                            "The resource of type '{}' that the template function 'reference' names was not found. For more details please go to https://aka.ms/ARMResourceNotFoundFix",
                            t.full
                        ),
                    )
                })?;
                b.grow(size)?;
                let found = Seen {
                    id: text(&document, "id").into(),
                    document: data(&document),
                };
                self.seen.insert(key, found.clone());
                found
            }
        };
        let Data::Object(members) = &found.document else {
            return Ok(Data::Null);
        };
        if !whole {
            return Ok(match members.get("properties") {
                Some(properties @ Data::Object(_)) => properties.clone(),
                _ => Data::object(BTreeMap::new()),
            });
        }
        let word = |text: &str| Data::Text(text.into());
        let mut out = BTreeMap::from([
            ("apiVersion".into(), word(version)),
            ("resourceId".into(), word(&found.id)),
            ("subscriptionId".into(), word(SUBSCRIPTION)),
            (
                "resourceGroupName".into(),
                word(found.id.split('/').nth(4).unwrap_or_default()),
            ),
        ]);
        for (name, item) in members.iter() {
            if !["id", "name", "type"].iter().any(|own| same(own, name)) {
                out.insert(name.clone(), item.clone());
            }
        }
        b.step(out.len())?;
        Ok(Data::object(out))
    }

    /// The stored resource with an ID, and the bytes of its text.
    fn stored(&self, t: &'static Type, id: &str, key: &str) -> Outcome<Option<(Value, usize)>> {
        if t.group {
            let row = store::find(self.tx, key)?;
            return Ok(row.map(|row| (row.document, row.size)));
        }
        let parts: Vec<&str> = id.split('/').collect();
        let Some(get) = t.operation(Kind::Get) else {
            return Ok(None);
        };
        let names = parts.iter().skip(8).step_by(2).map(|name| (*name).into());
        let mut call = self.call.inner(get, names.collect());
        call.group = parts[4].into();
        Ok(call.current(self.tx)?)
    }

    /// Read every resource of a loop by its symbolic name.
    fn references(&mut self, b: &mut Budget<'_>, args: &[Data], site: &Site) -> Outcome<Data> {
        let name = argument(&args[0], "symbolic name")?;
        if site.fixed || !self.symbolic {
            return fault(
                "The template function 'references' needs languageVersion 2.0 and is not expected at this location.",
            );
        }
        if !self.running {
            return Err(Stop::Later);
        }
        let whole = args.get(1).is_some_and(full);
        let mut out = Vec::new();
        for at in self.named(b, name)? {
            let p = &self.resources[at];
            if same(&p.symbol, name) && !p.skipped {
                let id = p.id.clone();
                out.push(self.read(b, &id, &p.kind.provider().version, whole)?);
            }
        }
        Ok(Data::array(out))
    }
}
