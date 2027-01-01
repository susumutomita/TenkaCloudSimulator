//! The types of custom resources that Tenka writes into a template, and who does the
//! work for each.
use super::{
    Channel,
    request::{Attributes, CustomRequest},
};
use crate::{clock::Ctx, provision as types};
use anyhow::{Result, bail};

/// Does the work of one request and returns the attributes of the resource. It names
/// the physical ID as soon as it knows it, also for a change that fails afterwards.
/// An empty one leaves that of the request.
pub type Perform = fn(&Channel, &Ctx, &str, &CustomRequest, &mut String) -> Result<Attributes>;

/// None for a type that Tenka does not write.
pub fn performer(kind: &str) -> Option<Perform> {
    Some(match kind {
        types::DEPLOYMENT_TYPE => Channel::bucket_deployment,
        types::METHOD_TYPE => Channel::gateway_method,
        types::FUNCTION_URL_TYPE => Channel::function_url,
        types::WEB_ACL_LOGGING_TYPE => Channel::web_acl_logging,
        types::PIPELINE_TYPE => Channel::pipeline,
        types::NOTIFICATION_RULE_TYPE => Channel::notification_rule,
        types::WEB_ACL_SETTINGS_TYPE => Channel::web_acl_settings,
        types::TABLE_INDEXES_TYPE => Channel::table_indexes,
        types::METHOD_RESPONSES_TYPE => Channel::method_responses,
        types::DOMAIN_TYPE => Channel::distribution_domain,
        types::WAF_ID_TYPE => Channel::waf_id,
        types::TAGS_TYPE => Channel::target_tags,
        types::MFA_TYPE => Channel::pool_mfa,
        _ => return None,
    })
}

// Each of these gets a file of its own: the file has the method in `impl Channel`, and
// its stand-in here goes away.
macro_rules! unported {
    ($($name:ident)*) => { impl Channel { $(
        pub(super) fn $name(
            &self,
            _ctx: &Ctx,
            _region: &str,
            _request: &CustomRequest,
            _physical: &mut String,
        ) -> Result<Attributes> {
            bail!(concat!(stringify!($name), " is not ported yet"))
        }
    )* } };
}
// Lane "types".
unported!(gateway_method function_url web_acl_logging pipeline web_acl_settings table_indexes method_responses waf_id target_tags);
// Lane "stacks", which has pool_mfa and distribution_domain already.
unported!(bucket_deployment);

impl Channel {
    /// The rules are in the tables of this simulator, which another part has.
    pub(super) fn notification_rule(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        physical: &mut String,
    ) -> Result<Attributes> {
        match &self.rules {
            Some(rules) => rules.provision(self, ctx, region, request, physical),
            None => Err(types::new_fault(
                "CreateNotificationRule",
                "ResourceType",
                "Tenka does not serve CodePipeline",
            )
            .into()),
        }
    }
}
