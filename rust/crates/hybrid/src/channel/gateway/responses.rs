//! Changes the responses of the methods that a REST API of a stack already has, and
//! then gives each stage a deployment that has them. The API, its methods and its
//! stages belong to the CloudFormation of the emulator.
use super::{
    State, arn,
    change::Target,
    deployments::{Deployments, Step},
    path, response_plan,
};
use crate::{
    channel::{
        Channel,
        asks::{FOREIGN, MISSING, StackAction, about},
        request::{Attributes, CustomRequest},
    },
    clock::Ctx,
    provision::{
        GatewayResponses, MethodIntegration, MethodResponses, new_fault, parse_method_responses,
    },
};
use anyhow::Result;
use std::collections::BTreeMap;

pub const CHANGES: &str = "UpdateMethodResponse";

/// What a request leads to.
#[derive(Debug, Default)]
struct Work {
    /// The methods by path.
    next: BTreeMap<String, MethodResponses>,
    /// The request mapping that the stack stated for them before.
    prior: BTreeMap<String, MethodIntegration>,
    /// The copies that the request before this one needed.
    previous: BTreeMap<String, String>,
}

impl Work {
    fn of(
        stated: &GatewayResponses,
        old: Option<GatewayResponses>,
        deleting: bool,
        undone: bool,
    ) -> Self {
        let mut work = Self::default();
        if let Some(old) = old.filter(|old| old.rest_api_id == stated.rest_api_id) {
            for one in &old.methods {
                let mapping = one.method.integration.clone();
                work.prior.insert(path(&one.method), mapping);
            }
            if undone {
                // The failed update can have brought more methods here.
                work.add(&old.methods, true);
            }
            work.previous = old.snapshots;
        }
        work.add(&stated.methods, deleting);
        work
    }

    fn add(&mut self, methods: &[MethodResponses], back: bool) {
        for one in methods {
            let mut one = one.clone();
            if back {
                one.wanted = one.before.clone();
                one.method.integration = MethodIntegration::default();
            }
            self.next.insert(path(&one.method), one);
        }
    }

    /// The state that a method gets, or none if its integration is another one.
    /// CloudFormation supplies the mapping for a new integration. So only an existing
    /// one is changed here, in either direction of an update.
    fn wanted(&self, place: &str, one: &MethodResponses, live: &State) -> Option<State> {
        let responses = &one.wanted;
        let mut wanted = live
            .clone()
            .with_responses(&responses.method, &responses.integration);
        let mapping = &one.method.integration;
        let old = self.prior.get(place).filter(|old| {
            !mapping.kind.is_empty()
                && mapping.kind == old.kind
                && (mapping.passthrough_behavior != old.passthrough_behavior
                    || mapping.request_templates != old.request_templates)
        });
        if old.is_some() {
            if live.mapping.kind != mapping.kind {
                return None;
            }
            wanted
                .mapping
                .request_templates
                .clone_from(&mapping.request_templates);
            wanted
                .mapping
                .passthrough_behavior
                .clone_from(&mapping.passthrough_behavior);
        }
        Some(wanted)
    }
}

impl Channel {
    pub(in crate::channel) fn method_responses(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        _physical: &mut String,
    ) -> Result<Attributes> {
        let done = Ok(Attributes::new());
        let invalid = new_fault(
            CHANGES,
            "ResourceProperties",
            "invalid or unsupported responses of local API methods",
        );
        let deleting = request.deletes();
        let stated = match parse_method_responses(request.properties.as_bytes()) {
            Ok(stated) => stated,
            Err(_) if deleting => return done, // A rejected create wrote nothing.
            Err(_) => return Err(invalid.into()),
        };
        let (status, _) = self
            .asks(ctx, region, request)
            .map_err(|error| about(CHANGES, "StackId", error))?;
        let undone = status.contains("ROLLBACK");
        if deleting && !undone {
            return done; // The API ends too.
        }
        let old = match request.updates() {
            false => None,
            true => match parse_method_responses(request.old.as_bytes()) {
                Ok(old) => Some(old),
                Err(_) if undone => return done, // The update could write nothing.
                Err(_) => return Err(invalid.into()),
            },
        };
        let work = Work::of(&stated, old, deleting, undone);
        self.owns_gateway(ctx, region, &request.stack, &stated.rest_api_id, "")
            .map_err(|error| about(CHANGES, "RestApiId", error))?;
        let reads = work.next.values();
        let reads = reads.map(|one| StackAction::new("apigateway:GET", arn(region, &one.method)));
        let reads = reads.collect::<Vec<_>>();
        self.allow_all(ctx, region, request, "HttpMethod", &reads)?;
        let mut changes = Vec::new();
        for (place, one) in &work.next {
            let target = Target {
                emulator: &self.emulator,
                region,
                method: one.method.clone(),
                plan: response_plan,
            };
            match target.read(ctx)? {
                Some(live) => {
                    let wanted = work
                        .wanted(place, one, &live)
                        .ok_or_else(|| about(CHANGES, "Integration", FOREIGN))?;
                    changes.push(target.change(Some(live), Some(wanted)));
                }
                None if undone => {}
                None => return Err(about(CHANGES, "HttpMethod", MISSING)),
            }
        }
        self.authorize_changes(ctx, region, request, &changes)?;
        let step = Step {
            stated,
            previous: work.previous,
            undone,
            ends: deleting,
        };
        Deployments::new(self, region, request, step).redeploy(ctx, &changes)?;
        done
    }
}
