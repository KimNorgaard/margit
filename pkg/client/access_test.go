package client

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const (
	accessOrgID   = "01JAAAAAAAAAAAAAAAAAAAAAAA"
	accessOrgID2  = "01JBBBBBBBBBBBBBBBBBBBBBBB"
	accessTeamID  = "01JCCCCCCCCCCCCCCCCCCCCCCC"
	accessTeamID2 = "01JDDDDDDDDDDDDDDDDDDDDDDD"
	accessAccount = "01JEEEEEEEEEEEEEEEEEEEEEEE"

	memberTeam  = `{"id":"` + accessTeamID + `","name":"platform","source":"operator"}`
	memberTeam2 = `{"id":"` + accessTeamID2 + `","name":"platform","source":"operator"}`

	directReader = `{"role":"reader","source":"direct"}`
	teamReader   = `{"role":"reader","source":"team","team":{"id":"` + accessTeamID + `","name":"platform"}}`
	teamWriter   = `{"role":"writer","source":"team","team":{"id":"` + accessTeamID + `","name":"platform"}}`
)

func memberOrg(id, name, role string, teams ...string) string {
	return `{"id":"` + id + `","name":"` + name + `","role":"` + role + `","source":"operator","teams":[` + strings.Join(teams, ",") + `]}`
}

func memberships(orgs ...string) string {
	return `{"organizations":[` + strings.Join(orgs, ",") + `]}`
}

// accessJSON takes strongest as JSON, such as `"reader"` or null.
func accessJSON(strongest string, grants ...string) string {
	return `{"strongest_role":` + strongest + `,"grants":[` + strings.Join(grants, ",") + `]}`
}

// numberedTeam gives each n its own team as the JSON members id and name.
func numberedTeam(n int) string {
	return fmt.Sprintf(`"id":"01JTEAM%019d","name":"team-%d"`, n, n)
}

// memberTeams returns n teams, numbered from first.
func memberTeams(first, n int) []string {
	teams := make([]string, 0, n)
	for i := range n {
		teams = append(teams, `{`+numberedTeam(first+i)+`,"source":"operator"}`)
	}
	return teams
}

// everyGrant returns all three roles, granted directly and through each of n teams.
func everyGrant(n int) []string {
	grants := make([]string, 0, (1+n)*len(repositoryRoles))
	for _, role := range repositoryRoles {
		grants = append(grants, `{"role":"`+role+`","source":"direct"}`)
		for i := range n {
			grants = append(grants, `{"role":"`+role+`","source":"team","team":{`+numberedTeam(i)+`}}`)
		}
	}
	return grants
}

func explain(t *testing.T, c *Client) (*AccessExplanation, error) {
	t.Helper()
	return c.ExplainAccess(t.Context(), "acme", "app", accessAccount)
}

func TestMemberships(t *testing.T) {
	for name, tt := range map[string]struct {
		body string
		want []OrganizationMembership
	}{
		"none": {memberships(), []OrganizationMembership{}},
		"owner and member": {
			memberships(memberOrg(accessOrgID, "acme", "owner", memberTeam), memberOrg(accessOrgID2, "other", "member", memberTeam2)),
			[]OrganizationMembership{
				{ID: accessOrgID, Name: "acme", Role: "owner", Source: "operator", Teams: []TeamMembership{{accessTeamID, "platform", "operator"}}},
				{ID: accessOrgID2, Name: "other", Role: "member", Source: "operator", Teams: []TeamMembership{{accessTeamID2, "platform", "operator"}}},
			},
		},
		"no teams, unknown member": {
			strings.Replace(memberships(memberOrg(accessOrgID, "acme", "member")), `"role"`, `"later":1,"role"`, 1),
			[]OrganizationMembership{{ID: accessOrgID, Name: "acme", Role: "member", Source: "operator", Teams: []TeamMembership{}}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, rec, n := serve(t, http.StatusOK, tt.body, nil)
			got, err := c.Memberships(t.Context())
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v, %v, want %+v", got, err, tt.want)
			}
			if n.Load() != 1 || rec.method != http.MethodGet || rec.path != "/-/api/v1/caller/memberships?limit=30" || rec.auth != "Bearer mgt_x" || rec.body != "" {
				t.Errorf("%d requests, last %+v", n.Load(), rec)
			}
		})
	}
}

func TestMembershipsRefused(t *testing.T) {
	org := memberOrg(accessOrgID, "acme", "member", memberTeam)
	for name, body := range map[string]string{
		"not JSON":           `acme`,
		"truncated":          `{"organizations":[`,
		"null":               `null`,
		"no list":            `{}`,
		"null list":          `{"organizations":null}`,
		"null organization":  memberships("null"),
		"organization ID":    memberships(strings.Replace(org, accessOrgID, "acme", 1)),
		"organization name":  memberships(strings.Replace(org, `"acme"`, `"Acme"`, 1)),
		"role":               memberships(strings.Replace(org, `"member"`, `"admin"`, 1)),
		"no role":            memberships(strings.Replace(org, `"role"`, `"x"`, 1)),
		"source":             memberships(strings.Replace(org, `"operator"`, `"x"`, 1)),
		"no source":          memberships(strings.Replace(org, `"source"`, `"x"`, 1)),
		"no teams":           memberships(strings.Replace(org, `"teams"`, `"x"`, 1)),
		"null team":          memberships(memberOrg(accessOrgID, "acme", "member", "null")),
		"team ID":            memberships(strings.Replace(org, accessTeamID, "x", 1)),
		"team name":          memberships(strings.Replace(org, `"platform"`, `""`, 1)),
		"team source":        memberships(memberOrg(accessOrgID, "acme", "member", strings.Replace(memberTeam, "operator", "x", 1))),
		"repeated ID":        memberships(org, memberOrg(accessOrgID, "other", "member")),
		"repeated name":      memberships(org, memberOrg(accessOrgID2, "acme", "member")),
		"repeated team name": memberships(memberOrg(accessOrgID, "acme", "member", memberTeam, memberTeam2)),
		"team in two":        memberships(org, memberOrg(accessOrgID2, "other", "member", memberTeam)),
	} {
		c, _, _ := serve(t, http.StatusOK, body, nil)
		if got, err := c.Memberships(t.Context()); !errors.Is(err, errMemberships) || got != nil {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

// membershipsNext is the Link header of a page with more after it, from cursor.
func membershipsNext(cursor string) string {
	return `</-/api/v1/caller/memberships?cursor=` + cursor + `&limit=30>; rel="next"`
}

// pagedMemberships calls Memberships with a server on which page returns the status, body
// and Link header for a cursor. It also returns the cursors of all requests in order.
func pagedMemberships(t *testing.T, page func(cursor string) (status int, body, link string)) ([]OrganizationMembership, []string, error) {
	t.Helper()
	var cursors []string
	c := New("https://git.example", static("mgt_x"), &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		cursor := r.URL.Query().Get("cursor")
		cursors = append(cursors, cursor)
		status, body, link := page(cursor)
		h := http.Header{}
		if link != "" {
			h.Set("Link", link)
		}
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
	orgs, err := c.Memberships(t.Context())
	return orgs, cursors, err
}

func TestMembershipsTwoPages(t *testing.T) {
	first := memberships(memberOrg(accessOrgID, "acme", "owner", memberTeam))
	for name, tt := range map[string]struct {
		second string
		want   error
	}{
		"distinct":          {memberships(memberOrg(accessOrgID2, "other", "member", memberTeam2)), nil},
		"repeated ID":       {memberships(memberOrg(accessOrgID, "other", "member")), errMemberships},
		"repeated name":     {memberships(memberOrg(accessOrgID2, "acme", "member")), errMemberships},
		"repeated team":     {memberships(memberOrg(accessOrgID2, "other", "member", memberTeam)), errMemberships},
		"team ID of an org": {memberships(memberOrg(accessTeamID, "other", "member")), errMemberships},
		"no list":           {`{}`, errMemberships},
	} {
		orgs, cursors, err := pagedMemberships(t, func(cursor string) (int, string, string) {
			if cursor == "" {
				return http.StatusOK, first, membershipsNext("b")
			}
			return http.StatusOK, tt.second, ""
		})
		if !errors.Is(err, tt.want) || !reflect.DeepEqual(cursors, []string{"", "b"}) {
			t.Errorf("%s: %v after the cursors %q, want %v", name, err, cursors, tt.want)
		}
		if tt.want != nil && orgs != nil {
			t.Errorf("%s: got %+v with an error", name, orgs)
		}
		if tt.want == nil && (len(orgs) != 2 || orgs[0].ID != accessOrgID || orgs[1].ID != accessOrgID2) {
			t.Errorf("%s: got %+v", name, orgs)
		}
	}

	orgs, _, err := pagedMemberships(t, func(cursor string) (int, string, string) {
		if cursor == "" {
			return http.StatusOK, first, membershipsNext("b")
		}
		return http.StatusInternalServerError, "", ""
	})
	if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != http.StatusInternalServerError || orgs != nil {
		t.Errorf("unavailable second page: %+v, %v", orgs, err)
	}
}

func TestMembershipsLinkRefused(t *testing.T) {
	link := membershipsNext("b")
	for name, tt := range map[string]struct {
		next map[string]string // the link by the cursor of the page
		want []string
	}{
		"repeated cursor":  {map[string]string{"": link, "b": link}, []string{"", "b"}},
		"cycle":            {map[string]string{"": link, "b": membershipsNext("c"), "c": link}, []string{"", "b", "c"}},
		"empty cursor":     {map[string]string{"": membershipsNext("")}, []string{""}},
		"no next relation": {map[string]string{"": strings.Replace(link, `"next"`, `"prev"`, 1)}, []string{""}},
		"no target":        {map[string]string{"": `rel="next"`}, []string{""}},
		"other endpoint":   {map[string]string{"": strings.Replace(link, "memberships", "x", 1)}, []string{""}},
		"other host":       {map[string]string{"": strings.Replace(link, "</", "<https://other.example/", 1)}, []string{""}},
		"other limit":      {map[string]string{"": strings.Replace(link, "=30", "=100", 1)}, []string{""}},
		"extra parameter":  {map[string]string{"": strings.Replace(link, "&", "&x=1&", 1)}, []string{""}},
	} {
		orgs, cursors, err := pagedMemberships(t, func(cursor string) (int, string, string) {
			return http.StatusOK, memberships(), tt.next[cursor]
		})
		if !errors.Is(err, ErrLink) || err.Error() != ErrLink.Error() || orgs != nil || !reflect.DeepEqual(cursors, tt.want) {
			t.Errorf("%s: %+v, %v after the cursors %q", name, orgs, err, cursors)
		}
	}
}

// The limit holds for all Link headers of a page together. Every page has the same link, so
// one within the limit is followed once.
func TestMembershipsLinkLimit(t *testing.T) {
	link := membershipsNext("b")
	rest := strings.Repeat("x", membershipsLinkLimit-len(link+","))
	for name, tt := range map[string]struct {
		rest     string
		requests int
	}{
		"at the limit":   {rest, 2},
		"over the limit": {rest + "x", 1},
	} {
		c, _, n := serve(t, http.StatusOK, memberships(), http.Header{"Link": {link, tt.rest}})
		orgs, err := c.Memberships(t.Context())
		if !errors.Is(err, ErrLink) || orgs != nil || int(n.Load()) != tt.requests {
			t.Errorf("%s: %+v, %v after %d requests, want ErrLink after %d", name, orgs, err, n.Load(), tt.requests)
		}
	}
}

// The limits on bytes and pages hold for all pages together.
func TestMembershipsTotalLimits(t *testing.T) {
	half := memberships() + strings.Repeat(" ", membershipsLimit/2-len(memberships()))
	for name, tt := range map[string]struct {
		body            string
		pages, requests int
		want            error
	}{
		"bytes at the limit":   {half, 2, 2, nil},
		"bytes over the limit": {half, 3, 3, ErrTooLarge},
		"pages at the limit":   {memberships(), 100, 100, nil},
		"pages over the limit": {memberships(), 101, 100, ErrTooLarge},
	} {
		n := 0
		orgs, cursors, err := pagedMemberships(t, func(string) (int, string, string) {
			if n++; n == tt.pages {
				return http.StatusOK, tt.body, ""
			}
			return http.StatusOK, tt.body, membershipsNext(fmt.Sprint(n))
		})
		if !errors.Is(err, tt.want) || (orgs == nil) != (tt.want != nil) || len(cursors) != tt.requests {
			t.Errorf("%s: %+v, %v after %d requests, want %v after %d", name, orgs, err, len(cursors), tt.want, tt.requests)
		}
	}
}

func TestMembershipsPageSize(t *testing.T) {
	for n, want := range map[int]error{30: nil, 31: errMemberships} {
		var orgs []string
		for i := range n {
			orgs = append(orgs, memberOrg(fmt.Sprintf("01JACME%019d", i), fmt.Sprintf("org-%d", i), "member"))
		}
		c, _, _ := serve(t, http.StatusOK, memberships(orgs...), nil)
		if got, err := c.Memberships(t.Context()); !errors.Is(err, want) || want == nil && len(got) != n || want != nil && got != nil {
			t.Errorf("%d organizations on a page: got %d, %v, want %v", n, len(got), err, want)
		}
	}
}

// Each list stops at the first item over its limit, before it decodes the rest.
func TestInspectionDecodeLimits(t *testing.T) {
	many := strings.Repeat("{},", 10000) + "{}"
	for name, tt := range map[string]struct {
		head   string
		limit  int
		limits *json.Unmarshalers
		out    any
		want   error
	}{
		"organizations": {`[`, 30, membershipLimits(), &[]OrganizationMembership{}, errMemberships},
		"teams":         {`[{},{"teams":[`, 97, membershipLimits(), &[]OrganizationMembership{}, errMemberships},
		"grants":        {`[`, 294, grantLimit(), &[]AccessGrant{}, errAccess},
	} {
		dec := jsontext.NewDecoder(strings.NewReader(tt.head + many))
		err := json.UnmarshalDecode(dec, tt.out, json.WithUnmarshalers(tt.limits))
		got, most := dec.InputOffset(), int64(len(tt.head)+3*tt.limit)
		if !errors.Is(err, tt.want) || got > most {
			t.Errorf("%s: %v after %d bytes, want %v after at most %d", name, err, got, tt.want, most)
		}
	}
}

func TestExplainAccess(t *testing.T) {
	team := &AccessTeam{ID: accessTeamID, Name: "platform"}
	direct := AccessGrant{Role: "reader", Source: "direct"}
	inherited := AccessGrant{Role: "writer", Source: "team", Team: team}
	for name, tt := range map[string]struct {
		body string
		want AccessExplanation
	}{
		"direct and team":        {accessJSON(`"writer"`, directReader, teamWriter), AccessExplanation{new("writer"), []AccessGrant{direct, inherited}}},
		"direct grant removed":   {accessJSON(`"writer"`, teamWriter), AccessExplanation{new("writer"), []AccessGrant{inherited}}},
		"team grant removed":     {accessJSON(`"reader"`, directReader), AccessExplanation{new("reader"), []AccessGrant{direct}}},
		"final grant removed":    {accessJSON("null"), AccessExplanation{nil, []AccessGrant{}}},
		"two roles from a team":  {accessJSON(`"writer"`, teamWriter, teamReader), AccessExplanation{new("writer"), []AccessGrant{inherited, {"reader", "team", team}}}},
		"direct and null team":   {accessJSON(`"reader"`, strings.Replace(directReader, "}", `,"team":null}`, 1)), AccessExplanation{new("reader"), []AccessGrant{direct}}},
		"unknown member ignored": {`{"later":1,` + accessJSON("null")[1:], AccessExplanation{nil, []AccessGrant{}}},
	} {
		t.Run(name, func(t *testing.T) {
			c, rec, n := serve(t, http.StatusOK, tt.body, nil)
			got, err := explain(t, c)
			if err != nil || !reflect.DeepEqual(got, &tt.want) {
				t.Errorf("got %+v, %v, want %+v", got, err, tt.want)
			}
			if n.Load() != 1 || rec.method != http.MethodGet || rec.path != "/-/api/v1/repos/acme/app/access/"+accessAccount || rec.auth != "Bearer mgt_x" || rec.body != "" {
				t.Errorf("%d requests, last %+v", n.Load(), rec)
			}
		})
	}
}

func TestExplainAccessRefused(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":              `acme`,
		"null":                  `null`,
		"empty object":          `{}`,
		"no grants":             `{"strongest_role":null}`,
		"null grants":           `{"strongest_role":null,"grants":null}`,
		"no strongest role":     `{"grants":[]}`,
		"empty strongest role":  accessJSON(`""`),
		"role without grants":   accessJSON(`"reader"`),
		"grants without role":   accessJSON("null", directReader),
		"strongest too weak":    accessJSON(`"reader"`, directReader, teamWriter),
		"strongest too strong":  accessJSON(`"admin"`, directReader, teamWriter),
		"null grant":            accessJSON(`"reader"`, directReader, "null"),
		"unknown role":          accessJSON(`"owner"`, strings.Replace(directReader, "reader", "owner", 1)),
		"unknown source":        accessJSON(`"reader"`, strings.Replace(directReader, "direct", "public", 1)),
		"no source":             accessJSON(`"reader"`, `{"role":"reader"}`),
		"direct with team":      accessJSON(`"writer"`, strings.Replace(teamWriter, `"team"`, `"direct"`, 1)),
		"team without team":     accessJSON(`"reader"`, strings.Replace(directReader, "direct", "team", 1)),
		"team ID":               accessJSON(`"writer"`, strings.Replace(teamWriter, accessTeamID, "x", 1)),
		"team name":             accessJSON(`"writer"`, strings.Replace(teamWriter, "platform", "Platform", 1)),
		"repeated direct grant": accessJSON(`"reader"`, directReader, directReader),
		"repeated team grant":   accessJSON(`"writer"`, teamWriter, teamWriter),
		"team with two names":   accessJSON(`"writer"`, teamWriter, strings.Replace(teamReader, "platform", "other", 1)),
		"two teams, one name":   accessJSON(`"writer"`, teamWriter, strings.Replace(teamReader, accessTeamID, accessTeamID2, 1)),
	} {
		c, _, _ := serve(t, http.StatusOK, body, nil)
		if got, err := explain(t, c); !errors.Is(err, errAccess) || got != nil {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

// The cap counts the teams of each organization on their own, and a team with several
// roles on a repository once.
func TestInspectionTeamLimit(t *testing.T) {
	first := memberOrg(accessOrgID, "acme", "member", memberTeams(0, 97)...)
	for n, allowed := range map[int]bool{97: true, 98: false} {
		c, _, _ := serve(t, http.StatusOK, memberships(first, memberOrg(accessOrgID2, "other", "owner", memberTeams(97, n)...)), nil)
		orgs, err := c.Memberships(t.Context())
		if allowed && (err != nil || len(orgs) != 2 || len(orgs[0].Teams) != 97 || len(orgs[1].Teams) != n) {
			t.Errorf("%d teams in an organization: %d organizations, %v", n, len(orgs), err)
		}
		if !allowed && (!errors.Is(err, errMemberships) || orgs != nil) {
			t.Errorf("%d teams in an organization: %d organizations, %v, want errMemberships", n, len(orgs), err)
		}

		// All roles of 98 teams are over maxGrants too, so one role of each tests the
		// number of teams alone.
		every := everyGrant(n)
		for strongest, grants := range map[string][]string{`"reader"`: every[1 : n+1], `"admin"`: every} {
			c, _, _ = serve(t, http.StatusOK, accessJSON(strongest, grants...), nil)
			access, err := explain(t, c)
			if allowed && (err != nil || len(access.Grants) != len(grants)) {
				t.Errorf("%d grants from %d teams: %+v, %v", len(grants), n, access, err)
			}
			if !allowed && (!errors.Is(err, errAccess) || access != nil) {
				t.Errorf("%d grants from %d teams: %+v, %v, want errAccess", len(grants), n, access, err)
			}
		}
	}
}

func TestExplainAccessRequest(t *testing.T) {
	c, _, n := serve(t, http.StatusOK, accessJSON("null"), nil)
	for _, tt := range []struct {
		org, repo, account string
		want               error
	}{
		{"acme", "app", "", ErrAccountRequest},
		{"acme", "app", "../refs", ErrAccountRequest},
		{"acme", "app", strings.ToLower(accessAccount), ErrAccountRequest},
		{"Acme", "app", accessAccount, ErrName},
		{"acme", "..", accessAccount, ErrName},
		{"acme", "app.git", accessAccount, ErrName},
	} {
		if got, err := c.ExplainAccess(t.Context(), tt.org, tt.repo, tt.account); !errors.Is(err, tt.want) || got != nil {
			t.Errorf("%+v: %+v, %v", tt, got, err)
		}
	}
	if n.Load() != 0 {
		t.Error("an invalid request reached storage")
	}
}

// Neither a failure nor an oversized answer may look like an empty result.
func TestInspectionUnavailable(t *testing.T) {
	for name, call := range map[string]struct {
		empty string
		limit int
		get   func(*Client) (any, bool, error)
	}{
		"memberships": {memberships(), membershipsLimit, func(c *Client) (any, bool, error) {
			got, err := c.Memberships(t.Context())
			return got, got == nil, err
		}},
		"access": {accessJSON("null"), accessLimit, func(c *Client) (any, bool, error) {
			got, err := explain(t, c)
			return got, got == nil, err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			// Even a body that reads as an empty result doesn't count without a 200.
			for _, status := range []int{
				http.StatusAccepted, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
				http.StatusInternalServerError, http.StatusServiceUnavailable,
			} {
				c, _, _ := serve(t, status, call.empty, nil)
				got, none, err := call.get(c)
				if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != status || !none {
					t.Errorf("status %d: %+v, %v", status, got, err)
				}
			}

			full := call.empty + strings.Repeat(" ", call.limit-len(call.empty))
			c, _, _ := serve(t, http.StatusOK, full, nil)
			if got, none, err := call.get(c); err != nil || none {
				t.Errorf("at the limit: %+v, %v", got, err)
			}
			c, _, _ = serve(t, http.StatusOK, full+" ", nil)
			if got, none, err := call.get(c); !errors.Is(err, ErrTooLarge) || !none {
				t.Errorf("over the limit: %+v, %v", got, err)
			}

			// The connection ends before the announced length.
			c, _, _ = serve(t, http.StatusOK, call.empty, http.Header{"Content-Length": {"1000"}})
			if got, none, err := call.get(c); err == nil || !none {
				t.Errorf("cut short: %+v, %v", got, err)
			}
		})
	}
}
