# Plan for repository ownership and access

This is a proposal for discussion.
The [feature list](features.md) tracks approved work, and the [architecture](concepts/storage.md#names-organizations-and-repository-ids) describes current behavior.
This plan adds no features to the roadmap and changes no accepted decisions.

Start with organization repositories, teams and explicit grants for people and automation.
Decide how to identify an owner before defining the OpenFGA model.
Personal repositories can wait until a deployment needs them.

## What works today

Every repository belongs to an organization.
The path `<org>/<repo>` resolves to an immutable repository ID.
Creating a profile gives a person a handle, but no repository namespace.

An instance administrator is a caller with the `host:admin` scope.
The API and CLI already support `margit org create <org>` and `margit org view <org>`.
Creating a repository requires administrative access to the organization.
The built-in authorizer grants no repository access through `host:admin` alone, though an administrator can issue tokens with repository access.
Ordinary [browser sessions](adr/0075-browser-sessions.md) drop `host:admin`.

## Owners and names

Keep Git URLs two levels deep, with one owner name followed by one repository name.
An owner would be either an organization or a human account.
Use the owner type and stable ID for authorization.
Never infer ownership from a matching username.

| Example | Owner | Who can receive a repository grant |
|---|---|---|
| `netic/gitops` | Organization `netic` | Individuals and teams belonging to `netic` |
| `kim/experiments` | Account with the personal namespace `kim` | Individual collaborators only |

An organization can have several owners.
A personal repository has one owner and no teams or organization roles.
For example, Kim could grant a colleague access to `kim/experiments` without granting access to the colleague's whole team.
Let operators disable personal repositories, and leave them off by default.
They would be useful for experiments and, eventually, personal forks.
Neither is a prerequisite for hosting a company's GitOps repositories.

### Decide before introducing personal paths

Prefer one instance-wide namespace for organization names and usernames used in Git URLs.
If `kim` names an organization, a personal account cannot also claim `kim/*`.
Existing Git paths must keep resolving to the same repositories.

There are two migration problems.

1. [Forge handles](adr/0082-forge-profiles.md) and [organization names](spec/06-names.md#2-name-rules) have different rules.
   For example, `kim_n` is a valid handle but an invalid organization name.
   Handles can also exceed the 39-character organization limit.
   Inventory collisions, reserved names and incompatible handles before deciding whether a personal path always uses the handle or needs a separate name.
1. PostgreSQL owns profile handles and storage owns Git paths.
   Choose one authority for claiming an owner name, including concurrent claims, renames and retention of old names.
   Git access and lightweight browsing must still work when PostgreSQL is down.
   Test that a rename or transfer cannot redirect an existing grant to a different owner.

Coordinate this with [repository transfers](https://github.com/KimNorgaard/margit/issues/33) and [handle reservations](https://github.com/KimNorgaard/margit/issues/727).
Avoid creating a hidden organization per user.
It would introduce teams, ownership transfers and organization settings where the product only needs a person and collaborators.

## Roles and grants

Start with a small set of predefined roles.
The following table proposes responsibilities, subject to an authorization decision before implementation.

| Scope | Role | Responsibility |
|---|---|---|
| Instance | Administrator | Create organizations, assign initial owners, manage trusted identity providers and perform host administration |
| Organization | Owner | Manage membership, teams, repository creation and organization settings |
| Organization | Member | Belong to the organization without automatically gaining access to private repositories |
| Team | Maintainer | Manage team membership within the organization |
| Team | Member | Receive the team's repository grants |
| Repository | Admin | Manage access, settings and branch protection |
| Repository | Maintainer | Manage proposed changes and merge eligible pull requests |
| Repository | Writer | Push permitted changes and contribute pull requests |
| Repository | Reader | Read, comment and participate in review |

Keep permission to comment separate from eligibility to supply a required approval.
Define the exact actions for each role, including whether organization owners inherit repository administration and which roles may assign other roles.
Protect the last organization owner against accidental removal.
Treat team membership changes as access changes and audit them accordingly.

No role bypasses branch protection.
Keep CI reporting separate from human roles and from Git write access.
A pipeline that reports checks on a private repository needs permission to read the current result and explicit permission to report it.
It need not be allowed to push.

### Example with OpenFGA

Kim belongs to the `platform` team in `netic`.
The team has the maintainer role on `netic/gitops`, and Kim separately has a direct reader grant.
Removing Kim from the team removes the inherited ability to merge but preserves the direct reader grant.
The same team name in another organization grants nothing here.

Follow the existing [policy design](planned-design.md#policy).

- Storage asks whether the caller may perform an action on a resource.
  Keep OpenFGA model details behind the authorization interface.
- Storage supplies the repository's owner as a contextual fact.
  OpenFGA owns memberships, team relationships and grants.
  Manage those relationships through the Storage API.
- Decide how credential scopes constrain relationship grants and how quickly revocations take effect across pods.
  Deny requests that require an authorization decision when that decision cannot be obtained.
- Enforce ref rules against the repository state being changed, even when OpenFGA permits the action.
  For example, Kim cannot merge while a required pipeline check is missing.

## Sign-in and organization SSO

Start with the existing single OIDC issuer.
Let the instance administrator configure trusted providers and organization owners select which of those providers their organization accepts.
An organization with no additional restriction follows the instance policy.
An organization cannot relax a mandatory instance restriction.

For example, one instance might use a default sign-in provider, require Entra ID for `netic` and require Keycloak for `research`.
Kim could link both external identities to one [storage account](adr/0077-storage-accounts.md).
Signing in through Entra ID would preserve Kim's authorship history but would not satisfy the Keycloak requirement for a private `research` repository.
Prompt for the required sign-in before granting that access.

- Use the exact issuer and subject for identity bindings.
  Never link accounts by matching email addresses or handles.
  Two linked logins cannot count as two independent reviewers.
- Qualify external groups by issuer.
  A `platform` group from one provider must not grant membership through another provider's mapping.
- Specify how provider requirements apply to browser sessions, Git credentials, SSH keys, service accounts and public reads.
  Decide what happens to existing credentials when a provider or membership changes.
  Keep workload identity separate from human sign-in.

## Administration

Expose administrative operations through the Storage API and CLI, then add browser forms for the same operations.
Instance administrators create organizations and assign their initial owners.
Organization owners manage teams and members, and repository administrators grant access to users and teams.
Show whether a grant is direct or inherited and which team supplied it.

Before adding instance administration to the web UI, decide how a person explicitly elevates privileges, authenticates again and returns to an ordinary session.
Keep elevation short-lived and audit privileged actions.
Do not give an ordinary browser session a standing `host:admin` grant.

## Suggested delivery order

These are priorities for this plan, independent of the project's milestones.

| Priority | Work | Evidence that it works |
|---|---|---|
| P0 | Decide owner identity and implement [OpenFGA](https://github.com/KimNorgaard/margit/issues/31), [organization owners, members and teams](https://github.com/KimNorgaard/margit/issues/32), direct grants and predefined roles | A team can maintain one private repository, a member without a grant cannot read it, and revocation removes only the affected access |
| P1 | Complete administration through the API, CLI and web UI, map [external groups](https://github.com/KimNorgaard/margit/issues/726) and enforce [provider restrictions](https://github.com/KimNorgaard/margit/issues/722) | An owner can delegate access and inspect its source, and an ordinary browser session cannot administer the instance |
| P2 | Support [multiple OIDC issuers](https://github.com/KimNorgaard/margit/issues/723), [audited identity links](https://github.com/KimNorgaard/margit/issues/724) and optional personal repositories | Linked identities retain one history without pooling privileges, and personal paths cannot shadow organization paths |
| Later | Consider custom roles and nested teams when a deployment needs them | A concrete access policy cannot be expressed with the predefined roles and flat teams |

P1 can enforce restrictions with one issuer.
Choosing between different issuers requires P2.
Personal repositories can proceed independently of multiple issuers once ownership and name claims are settled.

Before starting unlisted work, follow the [feature and ADR process](../CONTRIBUTING.md#from-issue-to-implementation).
Record decisions on ownership and name migration, authorization and revocation, provider trust and browser elevation before implementing the corresponding changes.

## GitHub as a reference

GitHub distinguishes [personal collaborators](https://docs.github.com/en/repositories/managing-your-repositorys-settings-and-features/repository-access-and-collaboration/permission-levels-for-a-personal-account-repository) from [organization repository roles](https://docs.github.com/en/organizations/managing-user-access-to-your-organizations-repositories/managing-repository-roles/repository-roles-for-an-organization).
GitHub Enterprise Cloud supports [organization-level SAML SSO](https://docs.github.com/en/enterprise-cloud@latest/organizations/managing-saml-single-sign-on-for-your-organization/about-identity-and-access-management-with-saml-single-sign-on).
Its [OIDC configuration for Enterprise Managed Users](https://docs.github.com/en/enterprise-cloud@latest/admin/managing-iam/configuring-authentication-for-enterprise-managed-users/configuring-oidc-for-enterprise-managed-users) applies at enterprise level.
Selecting trusted OIDC issuers per organization is a proposal for margit.
