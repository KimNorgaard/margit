package client

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
)

func inspectionClient(body []byte) *Client {
	return New("https://git.example", static("mgt_x"), &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})})
}

// FuzzMemberships checks that an accepted answer holds only complete, distinct
// organizations and teams within the cap, and that an error holds no text from it.
func FuzzMemberships(f *testing.F) {
	org := memberOrg(accessOrgID, "acme", "owner", memberTeam)
	for _, seed := range []string{
		memberships(),
		memberships(org),
		memberships(org, memberOrg(accessOrgID2, "other", "member", memberTeam2)),
		memberships(org, org),
		memberships(org, memberOrg(accessOrgID2, "other", "member", memberTeam)),
		memberships(memberOrg(accessOrgID, "acme", "member", memberTeam, memberTeam2)),
		memberships(memberOrg(accessOrgID, "acme", "member", memberTeams(0, 97)...)),
		memberships(memberOrg(accessOrgID, "acme", "member", memberTeams(0, 98)...)),
		memberships(strings.Replace(org, `"owner"`, `"admin"`, 1)),
		memberships(strings.Replace(org, `"operator"`, `"idp"`, 1)),
		memberships(strings.Replace(org, `"teams"`, `"x"`, 1)),
		memberships("null"),
		`{"organizations":null}`,
		`{"organizations":[],"organizations":[]}`,
		memberships() + `{}`,
		`null`,
		``,
	} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, body []byte) {
		orgs, err := inspectionClient(body).Memberships(t.Context())
		if err != nil {
			// The whole text has to match, because a wrapped error could quote the response.
			if orgs != nil || err.Error() != errMemberships.Error() && err.Error() != ErrTooLarge.Error() {
				t.Fatalf("body %q gave %+v, %v", body, orgs, err)
			}
			return
		}
		if orgs == nil || len(orgs) > 30 {
			t.Fatalf("body %q gave %d organizations and no error", body, len(orgs))
		}

		seen := map[string]bool{}
		unique := func(key string) bool {
			repeated := seen[key]
			seen[key] = true
			return !repeated
		}
		for _, o := range orgs {
			if !ulidForm.MatchString(o.ID) || !validOrg(o.Name) || !unique("id "+o.ID) || !unique("org "+o.Name) ||
				o.Role != "owner" && o.Role != "member" || o.Source != "operator" || o.Teams == nil || len(o.Teams) > 97 {
				t.Fatalf("body %q gave the organization %+v", body, o)
			}
			for _, team := range o.Teams {
				if !ulidForm.MatchString(team.ID) || !validOrg(team.Name) || team.Source != "operator" ||
					!unique("id "+team.ID) || !unique("team "+o.ID+" "+team.Name) {
					t.Fatalf("body %q gave the team %+v", body, team)
				}
			}
		}
	})
}

// FuzzExplainAccess checks that an accepted answer holds only distinct grants with a known
// source, from teams within the cap, and the strongest role among them. It also checks that
// an error holds no text from the answer.
func FuzzExplainAccess(f *testing.F) {
	for _, seed := range []string{
		accessJSON("null"),
		accessJSON(`"reader"`, directReader),
		accessJSON(`"writer"`, directReader, teamWriter),
		accessJSON(`"writer"`, teamReader, teamWriter),
		accessJSON(`"reader"`, directReader, teamWriter),
		accessJSON(`"reader"`),
		accessJSON("null", directReader),
		accessJSON(`"reader"`, directReader, directReader),
		accessJSON(`"writer"`, teamWriter, teamWriter),
		accessJSON(`"writer"`, teamWriter, strings.Replace(teamReader, "platform", "other", 1)),
		accessJSON(`"writer"`, teamWriter, strings.Replace(teamReader, accessTeamID, accessTeamID2, 1)),
		accessJSON(`"writer"`, strings.Replace(teamWriter, `"team"`, `"direct"`, 1)),
		accessJSON(`"reader"`, strings.Replace(directReader, "direct", "team", 1)),
		accessJSON(`"owner"`, strings.Replace(directReader, "reader", "owner", 1)),
		accessJSON(`"admin"`, everyGrant(97)...),
		accessJSON(`"admin"`, everyGrant(98)...),
		`{"grants":[]}`,
		`{"strongest_role":null,"grants":null}`,
		accessJSON("null") + `{}`,
		`null`,
		``,
	} {
		f.Add([]byte(seed))
	}
	ranks := map[string]int{"reader": 1, "writer": 2, "admin": 3}

	f.Fuzz(func(t *testing.T, body []byte) {
		got, err := inspectionClient(body).ExplainAccess(t.Context(), "acme", "app", accessAccount)
		if err != nil {
			// The whole text has to match, because a wrapped error could quote the response.
			if got != nil || err.Error() != errAccess.Error() && err.Error() != ErrTooLarge.Error() {
				t.Fatalf("body %q gave %+v, %v", body, got, err)
			}
			return
		}
		if got == nil || got.Grants == nil {
			t.Fatalf("body %q gave %+v and no error", body, got)
		}

		strongest := 0
		grants, names, ids := map[string]bool{}, map[string]string{}, map[string]string{}
		for _, g := range got.Grants {
			key := g.Role
			if g.Team != nil {
				key += " " + g.Team.ID
				if !ulidForm.MatchString(g.Team.ID) || !validOrg(g.Team.Name) {
					t.Fatalf("body %q gave the team %+v", body, *g.Team)
				}
				if name, ok := names[g.Team.ID]; ok && name != g.Team.Name {
					t.Fatalf("body %q gave team %s two names", body, g.Team.ID)
				}
				if id, ok := ids[g.Team.Name]; ok && id != g.Team.ID {
					t.Fatalf("body %q gave two teams the name %s", body, g.Team.Name)
				}
				names[g.Team.ID], ids[g.Team.Name] = g.Team.Name, g.Team.ID
			}
			if ranks[g.Role] == 0 || grants[key] || g.Source != "direct" && g.Source != "team" || (g.Source == "team") != (g.Team != nil) {
				t.Fatalf("body %q gave the grant %+v", body, g)
			}
			grants[key] = true
			strongest = max(strongest, ranks[g.Role])
		}
		if len(names) > 97 {
			t.Fatalf("accepted grants from %d teams", len(names))
		}
		if (got.StrongestRole == nil) != (strongest == 0) || got.StrongestRole != nil && ranks[*got.StrongestRole] != strongest {
			t.Fatalf("body %q gave the wrong strongest role", body)
		}
	})
}
