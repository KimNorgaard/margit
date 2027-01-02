package client

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const (
	// ADR 0146 caps an account at this many teams in one organization. Only teams of the
	// owning organization have grants on a repository, so the cap holds there too.
	maxTeams = 97

	// maxGrants is three direct roles and three for each of maxTeams teams.
	maxGrants = 3 * (maxTeams + 1)

	// membershipsPerPage is the number of organizations Memberships asks for, the default
	// of Spec 13 section 3.4.
	membershipsPerPage = 30

	// A page can be short or empty, so the bytes alone don't bound the number of requests.
	membershipsMaxPages = 100

	// membershipsLimit bounds all pages together. An organization with maxTeams teams takes
	// about 14 KiB.
	membershipsLimit = 2 << 20

	// membershipsLinkLimit bounds the Link headers of one page together. The cursor of every
	// page is kept, and it can keep its whole header in memory.
	membershipsLinkLimit = 8 << 10

	// An answer with maxGrants grants takes about 50 KiB.
	accessLimit = 256 << 10

	sourceOperator = "operator"
	sourceDirect   = "direct"
	sourceTeam     = "team"
)

// These have fixed texts, because a response names people's organizations and teams.
var (
	errMemberships = errors.New("client: malformed memberships response")
	errAccess      = errors.New("client: malformed access response")
)

// repositoryRoles is in ascending order. Each role includes the ones before it.
var repositoryRoles = []string{"reader", "writer", "admin"}

// OrganizationMembership is the caller's role in one organization. Role is "owner" or
// "member", and an owner is a member too. Source says who assigned the role. The only
// source is "operator".
type OrganizationMembership struct {
	ID     string           `json:"id"`
	Name   string           `json:"name"`
	Role   string           `json:"role"`
	Source string           `json:"source"`
	Teams  []TeamMembership `json:"teams"`
}

// TeamMembership is one of the caller's teams, with a Source as in OrganizationMembership.
type TeamMembership struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Source string `json:"source"`
}

// AccessExplanation holds the repository grants of one account. StrongestRole is the
// strongest role in Grants, or nil without grants. It doesn't say that a credential of the
// account can use the role, or that the account exists or is active.
type AccessExplanation struct {
	StrongestRole *string       `json:"strongest_role"`
	Grants        []AccessGrant `json:"grants"`
}

// AccessGrant is one role, "reader", "writer" or "admin". Source is "direct", or "team"
// for a role that the account has through Team. Team is nil for a direct grant.
type AccessGrant struct {
	Role   string      `json:"role"`
	Source string      `json:"source"`
	Team   *AccessTeam `json:"team"`
}

// AccessTeam identifies the team that contributes a grant.
type AccessTeam struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Memberships reads the organizations and teams of the person that the client's token
// belongs to, from all pages. It returns an empty list only if storage confirmed that there
// are none, and no list with an error.
//
// Any status but 200 is an *Error. A 404 means that the server doesn't have the route,
// because it is too old or manages no memberships, and a 500 that it couldn't read them.
// The client refuses the whole answer if any value is missing, malformed or unknown, if an
// organization or a team is listed twice, or if an organization has more than 97 teams.
// ErrLink means that a page has a Link header without a link to a new page of this list, or
// more than 8 KiB of them. ErrTooLarge means that the pages hold more than 2 MiB together or
// that there are more than 100.
func (c *Client) Memberships(ctx context.Context) ([]OrganizationMembership, error) {
	const endpoint = callerPath + "/memberships"
	params := url.Values{limitParam: {strconv.Itoa(membershipsPerPage)}}
	orgs := []OrganizationMembership{}
	left := int64(membershipsLimit)
	seen := map[string]bool{}
	for range membershipsMaxPages {
		h, b, err := c.inspect(ctx, endpoint+"?"+params.Encode(), left)
		if err != nil {
			return nil, err
		}
		left -= int64(len(b))
		var page struct {
			Organizations []OrganizationMembership `json:"organizations"`
		}
		if json.Unmarshal(b, &page, json.WithUnmarshalers(membershipLimits())) != nil || page.Organizations == nil {
			return nil, errMemberships
		}
		orgs = append(orgs, page.Organizations...)

		links := h.Values("Link")
		if len(strings.Join(links, ",")) > membershipsLinkLimit {
			return nil, ErrLink
		}

		// The error of nextCursor quotes the link. A Link header without a next link would
		// make an incomplete list look complete.
		next, err := nextCursor(h, endpoint, params)
		if err != nil || next == "" && len(links) > 0 || seen[next] {
			return nil, ErrLink
		}
		if next == "" {
			if !validMemberships(orgs) {
				return nil, errMemberships
			}
			return orgs, nil
		}
		seen[next] = true
	}
	return nil, ErrTooLarge
}

// ExplainAccess reads every direct and team grant of an account on a repository. The
// client's token needs the role admin there. An unknown, a suspended and an ungranted
// account give the same answer without grants.
//
// An error never means that the account has no grants. Statuses and malformed answers are
// handled as in Memberships, and so are grants from more than 97 different teams.
func (c *Client) ExplainAccess(ctx context.Context, org, repo, accountID string) (*AccessExplanation, error) {
	if !ulidForm.MatchString(accountID) {
		return nil, fmt.Errorf("%w: invalid account ID", ErrAccountRequest)
	}
	path, err := registrationPath(org, repo, "/access/"+accountID)
	if err != nil {
		return nil, err
	}

	// A null strongest_role sets the pointer to nil, and a missing one leaves the empty
	// string, which validAccess refuses.
	missing := ""
	out := AccessExplanation{StrongestRole: &missing}
	_, b, err := c.inspect(ctx, path, accessLimit)
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(b, &out, json.WithUnmarshalers(grantLimit())) != nil || !validAccess(&out) {
		return nil, errAccess
	}
	return &out, nil
}

// inspect returns the headers and the body of a 200 from path, of at most limit bytes.
func (c *Client) inspect(ctx context.Context, path string, limit int64) (http.Header, []byte, error) {
	resp, err := c.send(ctx, http.MethodGet, path, "application/json", nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, responseError(resp)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, fmt.Errorf("client: read GET %s: %w", path, err)
	}
	if int64(len(b)) > limit {
		return nil, nil, ErrTooLarge
	}
	return resp.Header, b, nil
}

// membershipLimits bounds the organizations of one page and the teams of each. An empty
// object is 2 bytes in the answer and far more in memory, so both are counted while they
// are decoded. ErrUnsupported selects the default decoding.
func membershipLimits() *json.Unmarshalers {
	orgs, teams := 0, 0
	return json.JoinUnmarshalers(
		json.UnmarshalFromFunc(func(*jsontext.Decoder, *OrganizationMembership) error {
			teams = 0
			if orgs++; orgs > membershipsPerPage {
				return errMemberships
			}
			return errors.ErrUnsupported
		}),
		json.UnmarshalFromFunc(func(*jsontext.Decoder, *TeamMembership) error {
			if teams++; teams > maxTeams {
				return errMemberships
			}
			return errors.ErrUnsupported
		}),
	)
}

// grantLimit bounds the grants of one answer, as membershipLimits does for a page.
func grantLimit() *json.Unmarshalers {
	grants := 0
	return json.UnmarshalFromFunc(func(*jsontext.Decoder, *AccessGrant) error {
		if grants++; grants > maxGrants {
			return errAccess
		}
		return errors.ErrUnsupported
	})
}

// validMemberships checks the organizations of all pages together. membershipLimits has
// already bounded the teams of each.
func validMemberships(orgs []OrganizationMembership) bool {
	ids, names := map[string]bool{}, map[string]bool{}
	for _, o := range orgs {
		if !ulidForm.MatchString(o.ID) || !validOrg(o.Name) || ids[o.ID] || names[o.Name] ||
			o.Role != "owner" && o.Role != "member" || o.Source != sourceOperator || o.Teams == nil {
			return false
		}
		ids[o.ID], names[o.Name] = true, true

		// A team belongs to one organization, but two organizations can use the same name.
		teams := map[string]bool{}
		for _, t := range o.Teams {
			if !ulidForm.MatchString(t.ID) || !validOrg(t.Name) || ids[t.ID] || teams[t.Name] || t.Source != sourceOperator {
				return false
			}
			ids[t.ID], teams[t.Name] = true, true
		}
	}
	return true
}

func validAccess(a *AccessExplanation) bool {
	if a.Grants == nil {
		return false
	}
	type grant struct{ teamID, role string }
	seen := map[grant]bool{}
	names, ids := map[string]string{}, map[string]string{}
	strongest := -1
	for _, g := range a.Grants {
		rank := slices.Index(repositoryRoles, g.Role)
		if rank < 0 {
			return false
		}
		strongest = max(strongest, rank)

		key := grant{role: g.Role}
		switch {
		case g.Source == sourceDirect && g.Team == nil:
		case g.Source == sourceTeam && g.Team != nil:
			t := *g.Team
			if !ulidForm.MatchString(t.ID) || !validOrg(t.Name) {
				return false
			}

			// A team can contribute several roles, always under the same unique name.
			if names[t.ID] != "" && names[t.ID] != t.Name || ids[t.Name] != "" && ids[t.Name] != t.ID {
				return false
			}
			names[t.ID], ids[t.Name] = t.Name, t.ID
			if len(names) > maxTeams {
				return false
			}
			key.teamID = t.ID
		default:
			return false
		}
		if seen[key] {
			return false
		}
		seen[key] = true
	}
	if strongest < 0 {
		return a.StrongestRole == nil
	}
	return a.StrongestRole != nil && *a.StrongestRole == repositoryRoles[strongest]
}
