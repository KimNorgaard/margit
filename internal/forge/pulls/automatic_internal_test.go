package pulls

import (
	"errors"
	"testing"
)

// versionRow is a row for scan with only the columns that tell the kinds of versions
// apart.
type versionRow struct {
	account, subject string
	automatic        bool
	registration     string
	opened           bool // an automatic version of a pull request with a registered opening
}

func (r versionRow) Scan(dest ...any) error {
	const account, subject, automatic, registration, opened = 11, 12, 19, 20, 21
	if len(dest) != opened+1 {
		return errors.New("scan reads another number of columns")
	}
	for i, value := range map[int]string{account: r.account, subject: r.subject, registration: r.registration} {
		p, ok := dest[i].(*string)
		if !ok {
			return errors.New("a column isn't text")
		}
		*p = value
	}
	for i, value := range map[int]bool{automatic: r.automatic, opened: r.opened} {
		p, ok := dest[i].(*bool)
		if !ok {
			return errors.New("a column isn't a boolean")
		}
		*p = value
	}
	return nil
}

func TestScanVersionKinds(t *testing.T) {
	const account, subject = "01JF0000000000000000000000", "oidc-0123456789abcdef0123456789abcdef:alice"
	for name, tt := range map[string]struct {
		row        versionRow
		registered bool
		want       error
	}{
		"unregistered":                       {versionRow{account, subject, false, "", false}, false, nil},
		"registered by a person":             {versionRow{account, subject, false, statePublished, false}, true, nil},
		"pending":                            {versionRow{account, subject, false, statePending, false}, false, nil},
		"automatic":                          {versionRow{"", "", true, "", true}, true, nil},
		"automatic, unregistered opening":    {versionRow{"", "", true, "", false}, false, nil},
		"automatic with an author":           {versionRow{account, subject, true, "", true}, false, errInconsistent},
		"automatic with a subject":           {versionRow{"", subject, true, "", true}, false, errInconsistent},
		"no author":                          {versionRow{"", "", false, statePublished, false}, false, errInconsistent},
		"automatic and by a person":          {versionRow{"", "", true, statePublished, true}, false, errInconsistent},
		"automatic and pending for a person": {versionRow{"", "", true, statePending, true}, false, errInconsistent},
	} {
		got, err := scan(tt.row)
		if !errors.Is(err, tt.want) || got.Registered != tt.registered {
			t.Errorf("%s: got registered %t, %v, want %t, %v", name, got.Registered, err, tt.registered, tt.want)
		}
		if err == nil && (got.Version.automatic != tt.row.automatic || got.Version.Author != Actor{AccountID: tt.row.account, Subject: tt.row.subject}) {
			t.Errorf("%s: got %+v", name, got.Version)
		}
	}
}
