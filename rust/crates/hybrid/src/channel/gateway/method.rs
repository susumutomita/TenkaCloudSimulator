//! Creates, changes and deletes a method of a REST API in place of the CloudFormation
//! of the emulator. Its address is the physical ID.
use super::{
    State, arn,
    change::{Target, apply},
    whole,
};
use crate::{
    channel::{
        Channel,
        asks::{FOREIGN, StackAction, about},
        request::{Attributes, Change, CustomRequest},
    },
    clock::Ctx,
    provision::{Fault, new_fault, parse_method},
};
use anyhow::{Error, Result, bail};

const ROLLS_BACK: &str = "UPDATE_ROLLBACK_IN_PROGRESS";

fn conflict() -> Error {
    let kind = "the method already exists or has changed outside the stack";
    new_fault("GetMethod", "HttpMethod", kind).into()
}

/// What a request makes of the method at its address.
#[derive(Debug, PartialEq, Eq)]
enum Step {
    Done,
    Write(Option<State>),
    Conflict,
}

/// Decides for a method that Tenka supports. `same` tells that an update keeps the
/// address, and `old` is the state that the update began with.
fn step(
    change: Change,
    live: Option<&State>,
    wanted: State,
    old: &State,
    same: bool,
    status: &str,
) -> Step {
    match (change, live) {
        (Change::Delete, None) => Step::Done,
        (Change::Delete, Some(live)) if *live == wanted => Step::Write(None),
        (Change::Create, None) => Step::Write(Some(wanted)),
        (Change::Update, Some(live)) if same && *live == wanted => Step::Done,
        (Change::Update, Some(live)) if same && live == old => Step::Write(Some(wanted)),
        (Change::Update, None) if !same => Step::Write(Some(wanted)),
        // During a rollback the old path can still have its previous method.
        (Change::Update, Some(live)) if !same && status == ROLLS_BACK && *live == wanted => {
            Step::Done
        }
        _ => Step::Conflict,
    }
}

impl Channel {
    pub(in crate::channel) fn gateway_method(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        physical: &mut String,
    ) -> Result<Attributes> {
        let done = Ok(Attributes::new());
        let fault = |operation: &'static str, field: &'static str, kind: &'static str| -> Fault {
            new_fault(operation, field, kind)
        };
        let method = parse_method(request.properties.as_bytes()).map_err(|_| {
            let kind = "invalid properties for a local API method";
            fault("PutMethod", "ResourceProperties", kind)
        })?;
        let arn_of_this = arn(region, &method);
        let (status, _) = self
            .asks(ctx, region, request)
            .map_err(|error| about("GetMethod", "StackId", error))?;
        if request.deletes() && request.physical != arn_of_this {
            let foreign = || about("DeleteMethod", "PhysicalResourceId", FOREIGN);
            if request.physical.starts_with("arn:") {
                return Err(foreign());
            }
            // A rollback can send the emulator's own name for a failed creation.
            let (created, complete) = self
                .created_arn(ctx, region, request)
                .map_err(|error| about("DeleteMethod", "StackId", error))?;
            if complete && created.is_empty() {
                return done;
            }
            if created != arn_of_this {
                return Err(foreign());
            }
        }
        let read = StackAction::new("apigateway:GET", &arn_of_this);
        self.allow(ctx, region, request, "HttpMethod", read)?;
        let target = Target {
            emulator: &self.emulator,
            region,
            method: method.clone(),
            plan: whole,
        };
        let live = target.read(ctx)?;
        let supported = |live: &State| {
            live.authorization_type == "NONE" && matches!(live.mapping.kind.as_str(), "" | "MOCK")
        };
        if !live.as_ref().is_none_or(supported) {
            let kind = "the method does not match the supported configuration";
            bail!(fault("GetMethod", "HttpMethod", kind));
        }
        if request.deletes() && live.is_none() {
            *physical = arn_of_this;
            return done;
        }
        self.owns_gateway(
            ctx,
            region,
            &request.stack,
            &method.rest_api_id,
            &method.resource_id,
        )
        .map_err(|error| about("GetMethod", "ResourceId", error))?;
        let taken = "another method resource has this address";
        let taken = fault("PutMethod", "HttpMethod", taken);
        self.unused(ctx, region, request, &arn_of_this, taken)?;
        let Some(change) = request.change else {
            bail!(fault("PutMethod", "RequestType", "unsupported operation"));
        };
        let old = match change {
            Change::Update => match parse_method(request.old.as_bytes()) {
                Ok(old) if arn(region, &old) == request.physical => State::desired(&old),
                _ => return Err(about("UpdateMethod", "PhysicalResourceId", FOREIGN)),
            },
            _ => State::default(),
        };
        let same = request.physical == arn_of_this;
        let wanted = State::desired(&method);
        match step(change, live.as_ref(), wanted, &old, same, &status) {
            Step::Done => {}
            Step::Conflict => return Err(conflict()),
            Step::Write(wanted) => {
                let changes = [target.change(live, wanted)];
                self.authorize_changes(ctx, region, request, &changes)?;
                apply(ctx, &changes)?;
            }
        }
        *physical = arn_of_this;
        done
    }
}
