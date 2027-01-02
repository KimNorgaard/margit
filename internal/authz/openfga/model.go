// Package openfga holds the OpenFGA authorization model for organization,
// team and repository access. See docs/adr/0144-organization-access.md and
// docs/adr/0146-openfga-relationship-writes.md.
//
// Object IDs, where every ID in angle brackets except <name> is a ULID:
//
//	user:<account>
//	revision:<audit event>
//	organization:<org>
//	team:<team>
//	team_name:<org>/<name>
//	repository:<org>/<repo>
//
// Stored tuples, as user, relation, object:
//
//	user:*              initialized      organization:<org>
//	revision:<event>    revision         organization:<org>
//	user:<account>      owner            organization:<org>
//	user:<account>      ordinary_member  organization:<org>
//	organization:<org>  organization     team_name:<org>/<name>
//	organization:<org>  organization     team:<team>
//	team_name:<org>/<name>  name         team:<team>
//	user:*              active           team:<team>
//	user:<account>      assigned_member  team:<team>
//	user:<account>      direct_<role>    repository:<org>/<repo>
//	team:<team>#member  team_<role>      repository:<org>/<repo>
//
// <role> is reader, writer or admin. The first team_name tuple reserves the
// name. It leaves out the team ID, so a second team with that name fails as a
// duplicate insert.
//
// Checks use can_read, can_write and can_admin on a repository, with the tuple
// organization:<org> organization repository:<org>/<repo> as a contextual
// tuple. Without it they deny. Never store that tuple, and never authorize on
// direct_<role>, team_<role> or granted_<role>, which don't require it.
//
// The model can't compare the IDs of two objects or limit how many tuples a
// relation has. The writer must ensure that a granted team belongs to the
// repository's organization, and that an organization has one revision and one
// role per member.
package openfga

import _ "embed"

//go:embed model.json
var model string

// Model returns the authorization model as the JSON request body for
// OpenFGA's WriteAuthorizationModel.
func Model() string {
	return model
}
