//! The template that the emulator gets for a stack.
use super::{METHOD, PROJECT, Preparation, TABLE, WEB_ACL, input::StackInput, told, untold};
use crate::{
    channel::NAME,
    clock::Ctx,
    provision::{
        self, EGRESS_LAYER, ImageFunction, METHOD_RESPONSES_TYPE, NODE_LAYER, PATH_TYPE,
        Replacements, Template, Values,
    },
    stacks::{at, question, text_at},
};
use anyhow::{Result, anyhow, bail};
use std::collections::BTreeMap;

/// An update that Tenka prepares.
struct Update<'a> {
    ctx: &'a Ctx,
    region: &'a str,
    stack: &'a str,
    input: &'a StackInput,
    /// The template that the stack has.
    present: &'a [u8],
}

/// The values of the parameters that a stack has now, and the names of those with
/// NoEcho, whose value nobody can read.
type Parameters = (BTreeMap<String, String>, Vec<String>);

impl Preparation {
    /// Nothing if the emulator can use the template as it is.
    pub(super) fn render(
        &self,
        ctx: &Ctx,
        region: &str,
        stack: &str,
        source: &[u8],
        input: &StackInput,
    ) -> Result<Option<Vec<u8>>> {
        let local = match &self.parts.zones {
            Some(zones) => zones.template(ctx, source)?,
            None => source.to_vec(),
        };
        let zoned = local != source;
        let mut template = match provision::parse(&local, region) {
            Ok(template) => template,
            Err(error) if error.is_duplicate() || error.is_unsupported() => {
                return Err(told(error));
            }
            // The emulator refuses it too, and owns the error.
            Err(_) => return Ok(None),
        };
        let types = &*self.types;
        template.keep(source.to_vec());
        template.check_metadata().map_err(told)?;
        if template.nested() {
            bail!(
                "tenka cannot provision resources inside a nested stack. Give every resource type to aws or flatten the stack"
            );
        }
        let deep = self.provisions(PATH_TYPE) && template.has_deep_paths();
        let images = self.images().is_some() && template.has_images(types);
        let projects = self.provisions(PROJECT) && template.has(PROJECT);
        let mut present = None;
        if input.update && (template.succeeds() || deep || images || projects) {
            let question = question("GetTemplate", stack);
            present = self.emulator.present_template(ctx, region, &question)?;
        }
        let update = present.as_deref().map(|present| Update {
            ctx,
            region,
            stack,
            input,
            present,
        });
        if let Some(update) = update.as_ref().filter(|_| template.succeeds()) {
            template.succeed(update.present, types).map_err(told)?;
        }
        let mut custom = template.custom(types).map_err(told)?;
        let mut replacements = Replacements::new();
        for arn in template.external(types) {
            if let Some(local) = self.supply(ctx, region, &arn)? {
                replacements.insert(arn, local);
            }
        }
        let layers = self.compat_layers(ctx, region, &template)?;
        let mut functions = Vec::new();
        let mut account = String::new();
        if images {
            account = self.emulator.account(ctx, region)?;
            functions = self.image_functions(&account, &template, input, update.as_ref())?;
        }
        let mut changed = zoned | template.adapt(types, &layers);
        changed |= self.prepare_images(ctx, region, &account, functions, &mut template)?;
        changed |= self.connect_builds(ctx, region, &mut template)?;
        changed |= template
            .drop_rule_versions(types, |version| {
                self.lacks_rule_version(ctx, region, version)
            })
            .map_err(told)?;
        changed |= template.count_local_hosts(types);
        let stated = template.clone();
        changed |= template
            .type_projects(types, || {
                let Some(update) = &update else {
                    return Ok(stated.values(&input.given, &input.kept));
                };
                let (mut values, hidden) = self.parameters(update).map_err(untold)?;
                values.extend(input.given.clone());
                Ok(stated.values(&values, &hidden))
            })
            .map_err(told)?;
        drop(stated);
        if let Some(update) = &update {
            custom.extend(self.keep_web_acls(update, &mut template)?);
            custom.extend(self.keep_indexes(update, &mut template)?);
            custom.extend(self.keep_responses(update, &mut template)?);
        }
        let parents = update.filter(|_| deep);
        if !changed && custom.is_empty() && replacements.is_empty() {
            return match parents {
                Some(update) => self.keep_parents(&update, &mut template, None),
                None => Ok(None),
            };
        }
        let mut topic = String::new();
        if !custom.is_empty() {
            // The topic can come later. Nobody needs it before the stack begins.
            let account = self.emulator.account(ctx, region)?;
            topic = format!("arn:aws:sns:{region}:{account}:{NAME}");
        }
        let secret = self.emulator.secret();
        let rendered = template
            .render(types, &replacements, &custom, &topic, stack, secret)
            .map_err(told)?;
        match parents {
            Some(update) => self.keep_parents(&update, &mut template, Some(rendered)),
            None => Ok(Some(rendered)),
        }
    }

    /// Completes the template of an update for a stack with paths that the emulator
    /// cannot plan. `rendered` is what the update would send without it, or none for the
    /// source. If the stack has just that already, it stays without the change, so that
    /// CloudFormation still answers that there is none.
    fn keep_parents(
        &self,
        update: &Update<'_>,
        template: &mut Template,
        rendered: Option<Vec<u8>>,
    ) -> Result<Option<Vec<u8>>> {
        let present = update.present;
        let same = match &rendered {
            Some(rendered) => rendered == present,
            None => template.is(present),
        };
        if update.input.given.is_empty() && same {
            return Ok(rendered);
        }
        let ids = self
            .emulator
            .stack_ids(update.ctx, update.region, update.stack, |resource| {
                (resource.kind == PATH_TYPE).then(|| resource.physical.clone())
            })?;
        if !template.keep_parents(present, &ids).map_err(told)? {
            return Ok(rendered);
        }
        let (none, secret) = (Replacements::new(), self.emulator.secret());
        let complete = template.render(&self.types, &none, &[], "", update.stack, secret);
        complete.map(Some).map_err(told)
    }

    /// The ARNs of the layers that the functions of a template need.
    fn compat_layers(
        &self,
        ctx: &Ctx,
        region: &str,
        template: &Template,
    ) -> Result<BTreeMap<String, String>> {
        let mut layers = BTreeMap::new();
        for name in template.compat_layers(&self.types) {
            let mut source = name.as_str();
            if let Some(functions) = self
                .parts
                .functions
                .as_deref()
                .filter(|_| name == NODE_LAYER)
            {
                functions.open(ctx, region)?;
                source = EGRESS_LAYER;
            }
            let layer = self.supply(ctx, region, source)?;
            layers.insert(name, layer.unwrap_or_default());
        }
        Ok(layers)
    }

    fn image_functions(
        &self,
        account: &str,
        template: &Template,
        input: &StackInput,
        update: Option<&Update<'_>>,
    ) -> Result<Vec<ImageFunction>> {
        let Some(update) = update else {
            let values = template.values(&input.given, &input.kept);
            let found = template.image_functions(&self.types, &values.in_account(account));
            return found.map_err(told);
        };
        let (mut values, mut unknown) = self.parameters(update)?;
        values.extend(input.given.clone());
        unknown.extend(input.kept.clone());
        unknown.retain(|name| !values.contains_key(name));
        let values = template.values(&values, &unknown).in_account(account);
        let mut functions = template
            .image_functions(&self.types, &values)
            .map_err(told)?;
        if let Ok(old) = provision::parse(update.present, update.region) {
            for function in &mut functions {
                function.keep(&old);
            }
        }
        Ok(functions)
    }

    /// Gives every function with a container image a stand-in, which keeps the digest of
    /// the image. The request still fails early if an image is missing, as it does in
    /// AWS.
    fn prepare_images(
        &self,
        ctx: &Ctx,
        region: &str,
        account: &str,
        mut functions: Vec<ImageFunction>,
        template: &mut Template,
    ) -> Result<bool> {
        let Some(runner) = self.images().filter(|_| !functions.is_empty()) else {
            return Ok(false);
        };
        runner.find_images(ctx, region, account, &mut functions)?;
        runner.open(ctx, region)?;
        let layer = self.supply(ctx, region, EGRESS_LAYER)?.unwrap_or_default();
        for function in &functions {
            function.stand_in(template, &layer);
        }
        Ok(true)
    }

    /// Prepares what Tenka needs to run the builds of a stack: tasks of state machines,
    /// and roles that this simulator assumes for a build.
    fn connect_builds(&self, ctx: &Ctx, region: &str, template: &mut Template) -> Result<bool> {
        let builds = self.parts.builds.as_deref();
        let changed = template.adapt_state_machines(&self.types, || {
            let builds = builds.ok_or_else(|| {
                untold(anyhow!(
                    "a state machine can start a build only when tenka serves codebuild"
                ))
            })?;
            builds.open(ctx, region).map_err(untold)
        });
        let changed = changed.map_err(told)?;
        let Some(builds) = builds else {
            return Ok(changed);
        };
        let trusted =
            template.trust_builder(&self.types, || builds.identity(ctx, region).map_err(untold));
        Ok(changed | trusted.map_err(told)?)
    }

    fn parameters(&self, update: &Update<'_>) -> Result<Parameters> {
        let read = self.channel.describe(
            update.ctx,
            update.region,
            "DescribeStacks",
            update.stack,
            &[],
            |root| {
                let path = "DescribeStacksResult>Stacks>member>Parameters>member";
                let pairs = at(root, path).into_iter().map(|parameter| {
                    let text = |name: &str| text_at(parameter, name);
                    (text("ParameterKey"), text("ParameterValue"))
                });
                Some(pairs.collect::<Vec<_>>())
            },
        );
        let Ok(pairs) = read else {
            bail!("cannot read the parameters of the stack {}", update.stack);
        };
        let (mut values, mut hidden) = (BTreeMap::new(), Vec::new());
        for (name, value) in pairs {
            if value == "****" {
                hidden.push(name);
            } else {
                values.insert(name, value);
            }
        }
        Ok((values, hidden))
    }

    /// What an update changes the values of a stack to, and those that it has now. The
    /// emulator takes the value that a parameter has now, if the request does not state
    /// another one. There are none if Tenka cannot read the present template: it did not
    /// write it, and the emulator owns the error.
    fn values(&self, update: &Update<'_>, template: &Template) -> Result<Option<(Values, Values)>> {
        let Ok(old) = provision::parse(update.present, update.region) else {
            return Ok(None);
        };
        let (mut values, hidden) = self.parameters(update)?;
        let was = old.values(&values, &hidden);
        values.extend(update.input.given.clone());
        Ok(Some((template.values(&values, &hidden), was)))
    }

    /// The web ACLs whose settings the update changes.
    fn keep_web_acls(&self, update: &Update<'_>, template: &mut Template) -> Result<Vec<String>> {
        if !self.provisions(WEB_ACL) || !template.has(WEB_ACL) {
            return Ok(Vec::new());
        }
        let Some((now, was)) = self.values(update, template)? else {
            return Ok(Vec::new());
        };
        let arns = || -> Result<_> {
            let (ctx, region) = (update.ctx, update.region);
            let account = self.emulator.account(ctx, region)?;
            self.emulator
                .stack_ids(ctx, region, update.stack, |resource| {
                    let kind = waf_kind(&resource.kind)?;
                    let [name, id, scope] = resource.physical.split('|').collect::<Vec<_>>()[..]
                    else {
                        return None;
                    };
                    let place = match scope {
                        "REGIONAL" => "regional",
                        "CLOUDFRONT" => "global",
                        _ => return None,
                    };
                    Some(format!(
                        "arn:aws:wafv2:{region}:{account}:{place}/{kind}/{name}/{id}"
                    ))
                })
        };
        template
            .keep_web_acls(&now, &was, || arns().map_err(untold))
            .map_err(told)
    }

    /// The tables whose indexes the update changes.
    fn keep_indexes(&self, update: &Update<'_>, template: &mut Template) -> Result<Vec<String>> {
        if !self.provisions(TABLE) || !template.has(TABLE) {
            return Ok(Vec::new());
        }
        let Some((now, was)) = self.values(update, template)? else {
            return Ok(Vec::new());
        };
        let ids = self
            .emulator
            .stack_ids(update.ctx, update.region, update.stack, |resource| {
                (!resource.status.starts_with("DELETE_")).then(|| resource.physical.clone())
            })?;
        template.keep_indexes(&now, &was, &ids).map_err(told)
    }

    /// The REST APIs whose methods get other responses. A helper also stays after the
    /// last method goes away: stages can still serve snapshots of that API until the API
    /// itself is removed.
    fn keep_responses(&self, update: &Update<'_>, template: &mut Template) -> Result<Vec<String>> {
        if !self.provisions(METHOD_RESPONSES_TYPE)
            || self.provisions(METHOD)
            || !template.has("AWS::ApiGateway::RestApi")
        {
            return Ok(Vec::new());
        }
        match self.values(update, template)? {
            Some((now, was)) => template.keep_responses(&now, &was).map_err(told),
            None => Ok(Vec::new()),
        }
    }
}

/// How the ARN of a resource of AWS WAF names its type.
fn waf_kind(kind: &str) -> Option<&'static str> {
    Some(match kind {
        "AWS::WAFv2::IPSet" => "ipset",
        "AWS::WAFv2::RegexPatternSet" => "regexpatternset",
        "AWS::WAFv2::RuleGroup" => "rulegroup",
        WEB_ACL => "webacl",
        _ => return None,
    })
}
