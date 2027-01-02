//! The MFA policy of a user pool that asks for software tokens only. CreateUserPool of
//! the emulator cannot set it.
use super::{
    Channel,
    asks::{StackAction, about},
    request::{Attributes, CustomRequest},
};
use crate::{
    clock::Ctx,
    provision::{MFA_SUFFIX, new_fault},
};
use anyhow::{Result, bail};
use regex::Regex;
use serde::Deserialize;
use serde_json::{Value, json};
use std::sync::LazyLock;

const SETS: &str = "SetUserPoolMfaConfig";
const READS: &str = "GetUserPoolMfaConfig";
const JSON: &str = "application/x-amz-json-1.1";

static POOL: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new("^([a-z]+(?:-[a-z]+)+-[0-9]+)_[A-Za-z0-9]+$").expect("the pattern is valid")
});

#[derive(Default, Deserialize)]
#[serde(rename_all = "PascalCase", default)]
struct Policy {
    user_pool_id: String,
    mfa_configuration: String,
}

impl Channel {
    pub(super) fn pool_mfa(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        physical: &mut String,
    ) -> Result<Attributes> {
        if request.deletes() {
            // The MFA policy ends with the pool. A pool that stays keeps it.
            return Ok(Attributes::new());
        }
        let invalid = || new_fault(SETS, "ResourceProperties", "invalid MFA policy");
        let policy: Policy = serde_json::from_str(&request.properties).map_err(|_| invalid())?;
        let unowned = |error| about(SETS, "UserPoolId", error);
        self.asks(ctx, region, request).map_err(unowned)?;
        let pool = policy.user_pool_id.as_str();
        let logical = &request.logical;
        let logical = logical.strip_suffix(MFA_SUFFIX).unwrap_or(logical);
        self.owns(
            ctx,
            region,
            request,
            logical,
            "AWS::Cognito::UserPool",
            pool,
        )
        .map_err(unowned)?;
        let mode = policy.mfa_configuration.as_str();
        let here = POOL.captures(pool).is_some_and(|found| &found[1] == region);
        if !here || !matches!(mode, "ON" | "OPTIONAL" | "OFF") {
            return Err(invalid().into());
        }
        *physical = format!("{pool}|mfa");
        // It asks for permission only if the policy differs. So the rollback of a
        // refused change needs none.
        let _place = self.emulator.pools.read(ctx)?;
        let call = |operation: &str, input: &Value| {
            let target = format!("AWSCognitoIdentityProviderService.{operation}");
            self.emulator
                .json(ctx, region, "cognito-idp", JSON, &target, input)
        };
        let applied = || -> Result<bool> {
            let now = call(READS, &json!({"UserPoolId": pool}))?;
            let token = &now["SoftwareTokenMfaConfiguration"]["Enabled"];
            Ok(now["MfaConfiguration"] == mode
                && token.as_bool().unwrap_or_default() == (mode != "OFF"))
        };
        if applied()? {
            return Ok(Attributes::new());
        }
        let account = request.account();
        let arn = format!("arn:aws:cognito-idp:{region}:{account}:userpool/{pool}");
        let action = StackAction::new("cognito-idp:SetUserPoolMfaConfig", arn);
        self.allow(ctx, region, request, "UserPoolId", action)?;
        let mut input = json!({"UserPoolId": pool, "MfaConfiguration": mode});
        if mode != "OFF" {
            input["SoftwareTokenMfaConfiguration"] = json!({"Enabled": true});
        }
        call(SETS, &input)?;
        if !applied()? {
            bail!(new_fault(
                READS,
                "MfaConfiguration",
                "the user pool did not keep its MFA policy"
            ));
        }
        Ok(Attributes::new())
    }
}
