//! The organization, its absent groups and refused invitations.
use super::{
    State,
    answer::{ABSENT, DENIED, Fields, INVALID, Outcome, Refusal, UNAVAILABLE, correct, ok, page},
    json::{members, string},
    operations::Caller,
    query::{FILTER, SELECT, name_filter, selection},
    settings::{invalid, unsupported},
    users::{address, select},
    wire::{Call, JSON, parameters},
};
use http::Method;
use tenka_sim_rules::entra::{
    address::{invited_domain, web},
    directory::{Uninvited, invite},
    permissions::{Permission, Scope},
};

const GROUP_FIELDS: [&str; 11] = [
    "id",
    "deletedDateTime",
    "createdDateTime",
    "description",
    "displayName",
    "groupTypes",
    "mail",
    "mailEnabled",
    "mailNickname",
    "securityEnabled",
    "visibility",
];

/// What a search by name or a read by ID can send.
fn group_query(query: &str, collection: bool) -> bool {
    parameters(query).is_some_and(|query| {
        query.iter().all(|(name, value)| match name.as_str() {
            SELECT => selection(value, |field| GROUP_FIELDS.contains(&field)).is_some(),
            FILTER => collection && name_filter(value).is_some(),
            _ => false,
        })
    })
}

/// Checks an invitation and returns the invited address. This directory creates
/// no invitation, so the other members have no effect.
/// https://learn.microsoft.com/graph/api/invitation-post
fn invited(body: &str) -> Result<String, Refusal> {
    let values = members(body).ok_or_else(|| correct("A JSON object is required."))?;
    for (name, value) in values.iter() {
        let valid = match name {
            "invitedUserEmailAddress" | "inviteRedirectUrl" => true,
            "invitedUserDisplayName" => !values.field(name).is_empty(),
            "invitedUserType" => ["Guest", "Member"].contains(&values.field(name).as_str()),
            "sendInvitationMessage" => value == "true" || value == "false",
            // A reset needs a guest user, and the directory has none.
            "resetRedemption" => value == "false",
            "invitedUserMessageInfo" => message_info(value),
            _ => return Err(unsupported(name)),
        };
        if !valid {
            return Err(invalid(name));
        }
    }
    let address = values.field("invitedUserEmailAddress");
    if invited_domain(&address).is_none() {
        return Err(invalid("invitedUserEmailAddress"));
    }
    if !web(&values.field("inviteRedirectUrl")) {
        return Err(invalid("inviteRedirectUrl"));
    }
    Ok(address)
}

/// The text of a message can have line breaks. The limit of the body bounds it.
/// Copies to other recipients are refused, because no mail is sent.
fn message_info(json: &str) -> bool {
    members(json).is_some_and(|values| {
        values.iter().all(|(name, value)| {
            ["customizedMessageBody", "messageLanguage"].contains(&name)
                && (value == "null" || string(value).is_some())
        })
    })
}

impl State {
    /// The initial domain is the one in the address of the member.
    /// https://learn.microsoft.com/graph/api/organization-get
    pub(super) fn read_organization(
        &self,
        id: Option<&str>,
        address: &str,
        query: &str,
    ) -> Outcome {
        if id.is_some_and(|id| id != self.names.tenant) {
            return Err(ABSENT);
        }
        let (_, domain) = address.split_once('@').unwrap_or_default();
        let domain = Fields::from([
            ("capabilities", "Email".into()),
            ("isDefault", true.into()),
            ("isInitial", true.into()),
            ("name", domain.into()),
            ("type", "Managed".into()),
        ]);
        let organization = Fields::from([
            ("id", (&self.names.tenant).into()),
            ("displayName", "Synthetic directory".into()),
            ("verifiedDomains", [domain].into_iter().collect()),
        ]);
        let defaults: Vec<_> = organization.keys().copied().collect();
        let fields = select(&organization, query, &defaults).ok_or(INVALID)?;
        match id {
            Some(_) => ok(fields),
            None => page(vec![fields]),
        }
    }

    /// Answers searches, reads and deletions of groups. No operation creates a
    /// group, so a search finds none and every group ID is unknown.
    /// https://learn.microsoft.com/graph/api/group-delete
    pub(super) fn group_operation(&self, call: &Call, caller: Caller) -> Option<Outcome> {
        let scope = caller.client()?;
        let single = match call.path.strip_prefix("groups")? {
            "" => false,
            rest if rest.starts_with('/') => true,
            _ => return None,
        };
        let read = call.is(&Method::GET);
        if !read && !(single && call.is(&Method::DELETE)) {
            return None;
        }
        Some(if !scope.has(Permission::WriteGroups) {
            Err(DENIED)
        } else if !call.body.is_empty()
            || !read && !call.query.is_empty()
            || !group_query(call.query, !single)
        {
            Err(INVALID)
        } else if single {
            Err(ABSENT)
        } else {
            page(Vec::new())
        })
    }

    /// An invitation would create a guest, which this directory cannot do.
    /// Every request is refused and changes nothing. An existing user is named,
    /// as Graph does.
    pub(super) fn invite(&self, call: &Call, scope: Scope) -> Outcome {
        if !scope.has(Permission::InviteUsers) {
            return Err(DENIED);
        }
        if !call.plain(JSON) {
            return Err(INVALID);
        }
        let invited = invited(call.body)?;
        let member = address(&self.names).ok_or(UNAVAILABLE)?;
        // Clients read the object ID and the reason from the text. The API
        // reference documents neither error, so the code BadRequest is a choice
        // of this directory. The texts follow reports by users of Graph:
        // https://github.com/microsoftgraph/msgraph-beta-sdk-dotnet/issues/798
        // https://learn.microsoft.com/en-us/answers/questions/863599/post-accesspackageassignmentrequests-fails-using-t
        // https://learn.microsoft.com/en-us/answers/questions/6049769/this-user-cannot-be-invited-because-the-domain-of
        Err(match invite(&invited, &member) {
            Uninvited::Exists => Refusal::Coded(
                "BadRequest",
                format!(
                    "The invited user already exists in the directory as object ID: {}. They can use that account to sign in to shared apps and resources.",
                    self.names.user
                ),
            ),
            Uninvited::VerifiedDomain => Refusal::Coded(
                "BadRequest",
                "This user cannot be invited because the domain of the user's email address is a verified domain of this directory.".into(),
            ),
            Uninvited::NoGuests => correct(
                "This directory cannot create guest users or send invitation mail. No invitation was created.",
            ),
        })
    }
}
