package entragraph

import "testing"

// Real applications send these IDs. Some of the other tests use only the
// constants, so they pass with a wrong ID. The values here are the identifiers of
// the application permissions in
// https://learn.microsoft.com/en-us/graph/permissions-reference.
func TestPermissionIDsAreThoseOfMicrosoftGraph(t *testing.T) {
	for name, id := range map[string]struct{ got, want string }{
		"Application.Read.All":                      {readApplications, "9a5d68dd-52b0-4cc2-bd40-abcf44ac3a30"},
		"Application.ReadWrite.All":                 {writeApplications, "1bfefb4e-e0b5-418b-a88f-73c46d2cc8e9"},
		"AppRoleAssignment.ReadWrite.All":           {AppRoleAssignmentReadWriteAll, "06b708a9-e830-4db3-a914-8e69da51d44f"},
		"Group.ReadWrite.All":                       {GroupReadWriteAll, "62a82d76-70ea-41e2-9197-370581804d09"},
		"Organization.Read.All":                     {OrganizationReadAll, "498476ce-e0fe-48b0-b801-37ba7e2685c6"},
		"Policy.Read.All":                           {PolicyReadAll, "246dd0d5-5bd0-4def-940b-0421030a5b68"},
		"Policy.ReadWrite.ApplicationConfiguration": {PolicyReadWriteApplicationConfiguration, "be74164b-cff1-491c-8741-e671cb536e13"},
		"User.Invite.All":                           {UserInviteAll, "09850681-111b-4a89-9bed-3f2cae46d706"},
		"User.Read.All":                             {UserReadAll, "df021288-bdef-4463-88db-98f22de89214"},
	} {
		if id.got != id.want {
			t.Errorf("%s has the ID %s, want %s", name, id.got, id.want)
		}
	}
}
