//! Identities that belong to another user of the pool: because somebody linked them,
//! or because an administrator invited the person with the same address.
use super::{
    Link, Service, binding,
    pools::{Pools, Reserved, nullable, part},
    triggers::Triggers,
    users::{Attempt, Attribute, Identity, Mark, Turn, User, find, own, replaced},
};
use crate::clock::Ctx;
use anyhow::{Result, bail};
use serde::Deserialize;
use serde_json::json;

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Listed {
    username: String,
    #[serde(deserialize_with = "nullable")]
    user_status: String,
    #[serde(deserialize_with = "nullable")]
    enabled: bool,
    #[serde(deserialize_with = "nullable")]
    user_create_date: f64,
    #[serde(deserialize_with = "nullable")]
    attributes: Vec<Attribute>,
}

impl Listed {
    fn described(&self) -> User {
        let attributes = self.attributes.iter();
        User {
            name: self.username.clone(),
            attributes: attributes
                .map(|a| (a.name.clone(), a.value.clone()))
                .collect(),
            enabled: self.enabled,
        }
    }
}

fn users(ctx: &Ctx, pools: &dyn Pools, pool: &str) -> Result<Vec<Listed>> {
    #[derive(Default, Deserialize)]
    #[serde(default, rename_all = "PascalCase")]
    struct Page {
        #[serde(deserialize_with = "nullable")]
        users: Vec<Listed>,
        #[serde(deserialize_with = "nullable")]
        pagination_token: String,
    }
    let mut found = Vec::new();
    let mut question = json!({"UserPoolId": pool});
    loop {
        let page: Page = part(pools.call(ctx, "ListUsers", question.clone())?, "")?;
        found.extend(page.users);
        if page.pagination_token.is_empty() {
            return Ok(found);
        }
        if question["PaginationToken"] == page.pagination_token.as_str() {
            bail!("the user pool repeated a page of its users");
        }
        question["PaginationToken"] = page.pagination_token.into();
    }
}

/// The user whom an administrator has created last for the verified address of `who`,
/// and who has not signed in yet. Nobody has chosen a password for them, so none gets
/// lost.
fn invitation<'a>(users: &'a [Listed], who: &Identity) -> Option<&'a Listed> {
    let address = who
        .attributes
        .get("email")
        .filter(|address| !address.is_empty())?;
    let mut invited: Option<&Listed> = None;
    for listed in users {
        let user = listed.described();
        if listed.user_status == "FORCE_CHANGE_PASSWORD"
            && user.enabled
            && user.has("sub")
            && !user.has("identities")
            && user.get("email_verified") == "true"
            && user.get("email").to_lowercase() == address.to_lowercase()
            && invited.is_none_or(|known| listed.user_create_date >= known.user_create_date)
        {
            invited = Some(listed);
        }
    }
    invited
}

pub fn link(ctx: &Ctx, pools: &Reserved, attempt: &Attempt, who: &Identity) -> Result<()> {
    let link = json!({
        "UserPoolId": attempt.pool,
        "DestinationUser": {
            "ProviderName": "Cognito",
            "ProviderAttributeValue": attempt.user,
        },
        "SourceUser": {
            "ProviderName": who.provider,
            "ProviderAttributeName": "Cognito_Subject",
            "ProviderAttributeValue": who.subject,
        },
    });
    pools.call(ctx, "AdminLinkProviderForUser", link).map(drop)
}

impl Service {
    /// Waits for the turn of the user to whom the identity is linked, and returns that
    /// user as they are then.
    pub(super) fn linked_user(
        &self,
        ctx: &Ctx,
        turn: &mut Turn,
        attempt: &Attempt,
        who: &Identity,
    ) -> Result<User> {
        turn.take(ctx, &attempt.user)?;
        find(ctx, &self.owner, &attempt.pool, &attempt.user)?
            .filter(|user| user.name == attempt.user && user.linked_to(who))
            .ok_or_else(replaced)
    }

    /// Looks for another user of the pool to whom a new identity belongs.
    pub(super) fn welcome(
        &self,
        ctx: &Ctx,
        turn: &mut Turn,
        triggers: &Triggers,
        attempt: &mut Attempt,
        who: &Identity,
        user: &mut Option<User>,
    ) -> Result<()> {
        let listed = users(ctx, &self.owner, &attempt.pool)?;
        // Cognito signs this user in and makes no other one.
        let holder = listed.iter().find(|user| user.described().linked_to(who));
        if user.is_none()
            && let Some(holder) = holder
        {
            attempt.user = holder.username.clone();
            *user = Some(self.linked_user(ctx, turn, attempt, who)?);
            return Ok(());
        }
        let Some(invited) = self.awaited(&listed, who, &attempt.user) else {
            return Ok(());
        };
        if !self.speaks_for(ctx, &attempt.pool, who)? {
            return Ok(());
        }
        let invited = self.still_awaited(ctx, turn, attempt, who, &invited.username)?;
        if let Some(invited) = invited {
            *user = Some(self.accept(ctx, triggers, attempt, who, &invited, user.take())?);
        }
        Ok(())
    }

    /// The invited user of an identity whose own user, if there is one, is older than
    /// the invitation.
    fn awaited<'a>(&self, users: &'a [Listed], who: &Identity, name: &str) -> Option<&'a Listed> {
        self.linked.as_ref()?;
        let invited = invitation(users, who)?;
        let newer = users.iter().any(|user| {
            user.username == name
                && (user.user_create_date >= invited.user_create_date
                    || !user.described().linked_to(who))
        });
        (!newer).then_some(invited)
    }

    /// Waits until no other sign-in works on the invited user, and then returns them if
    /// nobody has taken the invitation.
    fn still_awaited(
        &self,
        ctx: &Ctx,
        turn: &mut Turn,
        attempt: &Attempt,
        who: &Identity,
        name: &str,
    ) -> Result<Option<Listed>> {
        turn.take(ctx, name)?;
        let listed = users(ctx, &self.owner, &attempt.pool)?;
        let invited = self.awaited(&listed, who, &attempt.user).cloned();
        if invited.as_ref().is_some_and(|user| user.username != name) {
            bail!(replaced());
        }
        Ok(invited)
    }

    /// Whether the provider can vouch for the address of an identity: it is the only
    /// provider of the pool, or one of its identifiers is the domain of the address.
    /// Otherwise the provider of one customer could take the user whom the administrator
    /// has invited for another customer.
    fn speaks_for(&self, ctx: &Ctx, pool: &str, who: &Identity) -> Result<bool> {
        #[derive(Default, Deserialize)]
        #[serde(default, rename_all = "PascalCase")]
        struct Named {
            provider_name: String,
        }
        #[derive(Default, Deserialize)]
        #[serde(default, rename_all = "PascalCase")]
        struct Page {
            #[serde(deserialize_with = "nullable")]
            providers: Vec<Named>,
            #[serde(deserialize_with = "nullable")]
            next_token: String,
        }
        let question = json!({"UserPoolId": pool, "MaxResults": 2});
        let page: Page = part(self.owner.call(ctx, "ListIdentityProviders", question)?, "")?;
        if let [only] = &page.providers[..]
            && only.provider_name == who.provider
            && page.next_token.is_empty()
        {
            return Ok(true);
        }
        let provider = binding::provider(ctx, &self.owner, pool, &who.provider)?;
        let address = who.attributes.get("email").map_or("", String::as_str);
        let domain = address.split_once('@').map_or("", |(_, domain)| domain);
        let domain = domain.to_lowercase();
        let mut known = provider.idp_identifiers.iter();
        Ok(!domain.is_empty() && known.any(|id| id.to_lowercase() == domain))
    }

    /// Links the identity to an invited user after the PreSignUp trigger has allowed the
    /// sign-up. The user of an earlier sign-in with this identity goes first, because
    /// Cognito does not merge two users.
    fn accept(
        &self,
        ctx: &Ctx,
        triggers: &Triggers,
        attempt: &mut Attempt,
        who: &Identity,
        invited: &Listed,
        registered: Option<User>,
    ) -> Result<User> {
        self.allow_sign_up(ctx, &triggers.sign_up, attempt, who)?;
        if let Some(registered) = registered {
            self.discard(ctx, attempt, &Mark::sub(&registered.attributes))?;
        }
        attempt.user = invited.username.clone();
        let mark = Mark::sub(&invited.described().attributes);
        let user = self.change(ctx, attempt, &mark, |ctx, pools, current| {
            if current.has("identities") {
                bail!(replaced());
            }
            link(ctx, pools, attempt, who)?;
            let user = own(ctx, pools, attempt, &mark)?;
            if !user.linked_to(who) {
                bail!("the user pool did not keep the identity of the federated user");
            }
            Ok(user)
        })?;
        if let Some(report) = &self.linked {
            report(Link {
                pool: attempt.pool.clone(),
                user: attempt.user.clone(),
                provider: who.provider.clone(),
            });
        }
        Ok(user)
    }
}
