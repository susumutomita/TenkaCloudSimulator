//! What an operator can grant to an application, and how an application gets
//! more later.

/// The application permissions of Graph that this directory knows, with the
/// identifiers of https://learn.microsoft.com/graph/permissions-reference.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Permission {
    ReadApplications,
    WriteApplications,
    ReadUsers,
    InviteUsers,
    ReadOrganization,
    WriteGroups,
    ReadPolicies,
    WritePolicies,
    AssignRoles,
}

use Permission::*;

/// An application holds at most one permission of a kind. The order is the one
/// of a list of permissions.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub enum Kind {
    Applications,
    Users,
    Invitations,
    Organization,
    Groups,
    Policies,
    Assignments,
}

pub const ALL: [Permission; 9] = [
    ReadApplications,
    WriteApplications,
    ReadUsers,
    InviteUsers,
    ReadOrganization,
    WriteGroups,
    ReadPolicies,
    WritePolicies,
    AssignRoles,
];

impl Permission {
    pub const fn id(self) -> &'static str {
        match self {
            ReadApplications => "9a5d68dd-52b0-4cc2-bd40-abcf44ac3a30",
            WriteApplications => "1bfefb4e-e0b5-418b-a88f-73c46d2cc8e9",
            ReadUsers => "df021288-bdef-4463-88db-98f22de89214",
            InviteUsers => "09850681-111b-4a89-9bed-3f2cae46d706",
            ReadOrganization => "498476ce-e0fe-48b0-b801-37ba7e2685c6",
            WriteGroups => "62a82d76-70ea-41e2-9197-370581804d09",
            ReadPolicies => "246dd0d5-5bd0-4def-940b-0421030a5b68",
            WritePolicies => "be74164b-cff1-491c-8741-e671cb536e13",
            AssignRoles => "06b708a9-e830-4db3-a914-8e69da51d44f",
        }
    }
    pub const fn name(self) -> &'static str {
        match self {
            ReadApplications => "Application.Read.All",
            WriteApplications => "Application.ReadWrite.All",
            ReadUsers => "User.Read.All",
            InviteUsers => "User.Invite.All",
            ReadOrganization => "Organization.Read.All",
            WriteGroups => "Group.ReadWrite.All",
            ReadPolicies => "Policy.Read.All",
            WritePolicies => "Policy.ReadWrite.ApplicationConfiguration",
            AssignRoles => "AppRoleAssignment.ReadWrite.All",
        }
    }
    pub const fn kind(self) -> Kind {
        match self {
            ReadApplications | WriteApplications => Kind::Applications,
            ReadUsers => Kind::Users,
            InviteUsers => Kind::Invitations,
            ReadOrganization => Kind::Organization,
            WriteGroups => Kind::Groups,
            ReadPolicies | WritePolicies => Kind::Policies,
            AssignRoles => Kind::Assignments,
        }
    }
    pub fn from_id(id: &str) -> Option<Self> {
        ALL.into_iter().find(|p| p.id() == id)
    }
}

/// The first permission of an application is one for applications. It marks the
/// application as trusted, so no other permission can come before it.
pub fn grantable(held: &[Kind], wanted: Permission) -> bool {
    let kind = wanted.kind();
    !held.contains(&kind) && (kind == Kind::Applications || held.contains(&Kind::Applications))
}

/// What one access token permits. It keeps the permissions of the moment when
/// it was issued.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Scope(u16);

impl Scope {
    pub fn with(self, permission: Permission) -> Self {
        Self(self.0 | 1 << permission as u16)
    }
    pub fn has(self, permission: Permission) -> bool {
        self.0 & 1 << permission as u16 != 0
    }
    pub fn reads_policies(self) -> bool {
        self.has(ReadPolicies) || self.has(WritePolicies)
    }
}

impl FromIterator<Permission> for Scope {
    fn from_iter<I: IntoIterator<Item = Permission>>(permissions: I) -> Self {
        permissions.into_iter().fold(Self::default(), Self::with)
    }
}

/// What an operator can add to a registration.
const FURTHER: [Permission; 7] = [
    WriteApplications,
    AssignRoles,
    ReadUsers,
    InviteUsers,
    ReadOrganization,
    WriteGroups,
    WritePolicies,
];

/// The additions that can help a refused request, the smallest first. No
/// request needs more than two.
pub fn additions() -> impl Iterator<Item = (Permission, Option<Permission>)> {
    let pairs = FURTHER
        .into_iter()
        .enumerate()
        .flat_map(|(i, one)| FURTHER[i + 1..].iter().map(move |two| (one, Some(*two))));
    FURTHER.into_iter().map(|one| (one, None)).chain(pairs)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_permission_for_applications_comes_first() {
        assert!(grantable(&[], ReadApplications));
        assert!(!grantable(&[], ReadUsers));
        assert!(grantable(&[Kind::Applications], ReadUsers));
        assert!(!grantable(&[Kind::Applications], WriteApplications));
        assert!(!grantable(
            &[Kind::Applications, Kind::Policies],
            WritePolicies
        ));
    }

    #[test]
    fn a_scope_has_only_what_it_got() {
        let scope = Scope::default().with(ReadPolicies);
        assert!(scope.reads_policies() && !scope.has(WritePolicies) && !scope.has(ReadUsers));
        assert_eq!(additions().count(), 7 + 21);
        for permission in ALL {
            assert_eq!(Permission::from_id(permission.id()), Some(permission));
        }
    }
}
