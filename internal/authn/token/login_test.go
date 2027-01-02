package token

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func login(expires time.Time) *margitv1.LoginState {
	return &margitv1.LoginState{SchemaVersion: LoginSchemaVersion, State: "s", Nonce: "n", CodeVerifier: "v", ExpiresAt: timestamppb.New(expires)}
}

func TestLogin(t *testing.T) {
	old, next := key(t, 1), key(t, 2)
	s, err := SealLogin(old, login(now.Add(LoginLifetime)))
	if err != nil {
		t.Fatal(err)
	}

	// A login started on one key ends after a rotation to the next.
	ls, err := OpenLogin(Keys{old.ID: old, next.ID: next}, s, now)
	if err != nil {
		t.Fatal(err)
	}
	if ls.GetState() != "s" || ls.GetNonce() != "n" || ls.GetCodeVerifier() != "v" {
		t.Errorf("login %v", ls)
	}

	// A login started on a pod whose clock runs MaxSkew ahead.
	ahead, err := SealLogin(old, login(now.Add(LoginLifetime+MaxSkew)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLogin(Keys{old.ID: old}, ahead, now); err != nil {
		t.Errorf("clock skew: %v", err)
	}
}

// A login state of exactly maxLogin bytes opens.
func TestOpenLoginLongest(t *testing.T) {
	k := key(t, 1)
	for n := 1; ; n++ {
		ls := login(now.Add(LoginLifetime))
		ls.State = strings.Repeat("s", n)
		s, err := SealLogin(k, ls)
		if err != nil {
			t.Fatal(err)
		}
		if len(s) < maxLogin {
			continue
		}
		if len(s) > maxLogin {
			t.Fatalf("no state length gives a login state of %d bytes", maxLogin)
		}
		if _, err := OpenLogin(Keys{k.ID: k}, s, now); err != nil {
			t.Fatalf("a login state of %d bytes: %v", maxLogin, err)
		}
		return
	}
}

// approvalLogin returns the state of a sign-in for an approval, with the longest
// names and random values.
func approvalLogin(expires time.Time) *margitv1.LoginState {
	random := strings.Repeat("r", 43)
	return &margitv1.LoginState{
		SchemaVersion: 2, State: random, Nonce: random, CodeVerifier: random,
		ExpiresAt: timestamppb.New(expires),
		Org:       strings.Repeat("o", 39), Repo: strings.Repeat("r", 100),
		RepoId:        "01JF0000000000000000000001",
		PullRequestId: "01JF0000000000000000000002",
		VersionId:     "01JF0000000000000000000003",
	}
}

// mergeLogin returns the state of a sign-in for a merge, with the longest names
// and random values.
func mergeLogin(expires, deadline time.Time) *margitv1.LoginState {
	random := strings.Repeat("r", 43)
	mt := mergeTicket(deadline)
	mt.Org, mt.Repo = strings.Repeat("o", 39), strings.Repeat("r", 100)
	mt.ForgeClientId = strings.Repeat("c", 64)
	return &margitv1.LoginState{
		SchemaVersion: 3, State: random, Nonce: random, CodeVerifier: random,
		ExpiresAt: timestamppb.New(expires), MergeTicket: mt,
	}
}

func sshLogin(expires time.Time) *margitv1.LoginState {
	ls := login(expires)
	ls.SchemaVersion, ls.SshEpoch = 4, "01JF0000000000000000000001"
	return ls
}

func TestSSHLogin(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	ls := sshLogin(now.Add(LoginLifetime))
	s, err := SealSSHLogin(k, ls, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{now.Add(-MaxSkew), now.Add(LoginLifetime - 1)} {
		if got, err := OpenSSHLogin(keys, s, at); err != nil || !proto.Equal(got, ls) {
			t.Errorf("open at %v: got %v, %v", at, got, err)
		}
	}
	for _, at := range []time.Time{now.Add(-MaxSkew - 1), now.Add(LoginLifetime)} {
		if _, err := OpenSSHLogin(keys, s, at); !errors.Is(err, ErrInvalid) {
			t.Errorf("open at %v: %v", at, err)
		}
	}
	if _, err := SealSSHLogin(k, ls, now.Add(-1)); !errors.Is(err, ErrInvalid) {
		t.Errorf("sealed with leeway: %v", err)
	}
	for name, change := range map[string]func(*margitv1.LoginState){
		"epoch":     func(ls *margitv1.LoginState) { ls.SshEpoch = "bad" },
		"version":   func(ls *margitv1.LoginState) { ls.Org = "acme" },
		"ticket":    func(ls *margitv1.LoginState) { ls.MergeTicket = &margitv1.MergeTicket{} },
		"expired":   func(ls *margitv1.LoginState) { ls.ExpiresAt = timestamppb.New(now) },
		"timestamp": func(ls *margitv1.LoginState) { ls.GetExpiresAt().Nanos = -1 },
		"unknown":   func(ls *margitv1.LoginState) { ls.ProtoReflect().SetUnknown(unknown()) },
		"too long":  func(ls *margitv1.LoginState) { ls.State = strings.Repeat("x", maxLogin) },
	} {
		bad := proto.CloneOf(ls)
		change(bad)
		_, seal := SealSSHLogin(k, bad, now)
		_, open := OpenSSHLogin(keys, loginCookie(t, k, bad), now)
		if !errors.Is(seal, ErrInvalid) || !errors.Is(open, ErrInvalid) {
			t.Errorf("%s: sealed with %v, opened with %v", name, seal, open)
		}
	}
}

// refPolicyLogin returns the state of a sign-in to edit branch protection, with
// the longest names and random values.
func refPolicyLogin(expires time.Time) *margitv1.LoginState {
	ls := approvalLogin(expires)
	ls.SchemaVersion, ls.PullRequestId, ls.VersionId = 5, "", ""
	return ls
}

func TestRefPolicyLogin(t *testing.T) {
	old, next := key(t, 1), key(t, 2)
	keys := Keys{old.ID: old, next.ID: next}
	want := refPolicyLogin(now.Add(LoginLifetime))
	s := loginCookie(t, old, want)
	for name, tc := range map[string]struct {
		at   time.Time
		want string
	}{
		"over clock skew": {now.Add(-MaxSkew - 1), "login expires too late"},
		"clock skew":      {now.Add(-MaxSkew), ""},
		"last moment":     {now.Add(LoginLifetime - 1), ""},
		"expired":         {now.Add(LoginLifetime), "login expired"},
	} {
		got, err := OpenRefPolicyLogin(keys, s, tc.at)
		if tc.want == "" && (err != nil || !proto.Equal(got, want)) {
			t.Errorf("%s: got %v, %v, want %v", name, got, err, want)
		}
		if tc.want != "" && (got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: got %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}

	body := marshal(t, want)
	envelope := func(change func(*margitv1.SignedToken)) string {
		signed := &margitv1.SignedToken{Token: body, Mac: &margitv1.Signature{Algorithm: Algorithm, KeyId: old.ID, Value: old.macWith(loginPrefix, body)}}
		change(signed)
		return encoding.EncodeToString(marshal(t, signed))
	}
	for name, s := range map[string]string{
		"unknown key":               loginCookie(t, key(t, 3), want),
		"other MAC domain":          sign(t, old, body, old.macWith(confirmationPrefix, body)),
		"flipped MAC":               envelope(func(s *margitv1.SignedToken) { s.GetMac().GetValue()[0] ^= 1 }),
		"algorithm":                 envelope(func(s *margitv1.SignedToken) { s.GetMac().Algorithm = "HMAC-SHA-256" }),
		"unknown field in envelope": envelope(func(s *margitv1.SignedToken) { s.ProtoReflect().SetUnknown(unknown()) }),
		"unknown field in MAC":      envelope(func(s *margitv1.SignedToken) { s.GetMac().ProtoReflect().SetUnknown(unknown()) }),
		"line break":                s[:10] + "\n" + s[10:],
		"empty":                     "",
	} {
		if got, err := OpenRefPolicyLogin(keys, s, now); got != nil || !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v, %v, want ErrInvalid", name, got, err)
		}
	}
}

// A cookie of exactly maxLogin bytes opens, and a longer one doesn't.
func TestRefPolicyLoginSize(t *testing.T) {
	k := key(t, 1)
	longest := 0
	for n := 43; ; n++ {
		ls := refPolicyLogin(now.Add(LoginLifetime))
		ls.State = strings.Repeat("s", n)
		s := loginCookie(t, k, ls)
		_, err := OpenRefPolicyLogin(Keys{k.ID: k}, s, now)
		if len(s) > maxLogin {
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "cookie length") {
				t.Errorf("%d bytes: %v, want ErrInvalid", len(s), err)
			}
			break
		}
		if err != nil {
			t.Fatalf("%d bytes: %v", len(s), err)
		}
		longest = len(s)
	}
	if longest != maxLogin {
		t.Errorf("longest login state has %d bytes, want %d", longest, maxLogin)
	}
}

func TestRefPolicyLoginFields(t *testing.T) {
	k := key(t, 1)
	for name, tc := range map[string]struct {
		change func(*margitv1.LoginState)
		want   string
	}{
		"no schema version":       {func(ls *margitv1.LoginState) { ls.SchemaVersion = 0 }, "login schema version 0"},
		"next schema version":     {func(ls *margitv1.LoginState) { ls.SchemaVersion = 6 }, "login schema version 6"},
		"unknown field":           {func(ls *margitv1.LoginState) { ls.ProtoReflect().SetUnknown(unknown()) }, "unknown field"},
		"unknown field in expiry": {func(ls *margitv1.LoginState) { ls.GetExpiresAt().ProtoReflect().SetUnknown(unknown()) }, "unknown field"},
		"no state":                {func(ls *margitv1.LoginState) { ls.State = "" }, "empty login state field"},
		"no nonce":                {func(ls *margitv1.LoginState) { ls.Nonce = "" }, "empty login state field"},
		"no verifier":             {func(ls *margitv1.LoginState) { ls.CodeVerifier = "" }, "empty login state field"},
		"no expiry":               {func(ls *margitv1.LoginState) { ls.ExpiresAt = nil }, "invalid expiry"},
		"invalid expiry":          {func(ls *margitv1.LoginState) { ls.GetExpiresAt().Nanos = 1e9 }, "invalid expiry"},
		"no org":                  {func(ls *margitv1.LoginState) { ls.Org = "" }, "organization"},
		"invalid org":             {func(ls *margitv1.LoginState) { ls.Org = "Acme" }, "organization"},
		"reserved org":            {func(ls *margitv1.LoginState) { ls.Org = "api" }, "organization"},
		"no repo":                 {func(ls *margitv1.LoginState) { ls.Repo = "" }, `repository ""`},
		"every repo":              {func(ls *margitv1.LoginState) { ls.Repo = "*" }, `repository "*"`},
		"repo with .git":          {func(ls *margitv1.LoginState) { ls.Repo = "app.git" }, `repository "app.git"`},
		"no repository ID":        {func(ls *margitv1.LoginState) { ls.RepoId = "" }, "repository ID"},
		"lowercase repository ID": {func(ls *margitv1.LoginState) { ls.RepoId = strings.ToLower(ls.GetRepoId()) }, "repository ID"},
		"pull request ID":         {func(ls *margitv1.LoginState) { ls.PullRequestId = otherULID }, "names a version"},
		"version ID":              {func(ls *margitv1.LoginState) { ls.VersionId = otherULID }, "names a version"},
		"empty merge ticket":      {func(ls *margitv1.LoginState) { ls.MergeTicket = &margitv1.MergeTicket{} }, "holds a merge ticket"},
		"merge ticket":            {func(ls *margitv1.LoginState) { ls.MergeTicket = mergeTicket(now.Add(15 * time.Minute)) }, "holds a merge ticket"},
		"SSH epoch":               {func(ls *margitv1.LoginState) { ls.SshEpoch = otherULID }, "SSH login epoch"},
	} {
		ls := refPolicyLogin(now.Add(LoginLifetime))

		// Short names leave room for a whole merge ticket within maxLogin.
		ls.Org, ls.Repo = "acme", "app"
		tc.change(ls)
		got, err := OpenRefPolicyLogin(Keys{k.ID: k}, loginCookie(t, k, ls), now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: opened %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}
}

// loginCookie returns ls with a valid MAC by k, whatever ls holds.
func loginCookie(tb testing.TB, k Key, ls *margitv1.LoginState) string {
	tb.Helper()
	body := marshal(tb, ls)
	return sign(tb, k, body, k.macWith(loginPrefix, body))
}

func TestApprovalLogin(t *testing.T) {
	old, next := key(t, 1), key(t, 2)
	keys := Keys{old.ID: old, next.ID: next}
	want := approvalLogin(now.Add(LoginLifetime))
	s, err := SealApprovalLogin(old, want)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := OpenApprovalLogin(keys, s, now); err != nil || !proto.Equal(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}
	if _, err := OpenApprovalLogin(keys, s, now.Add(LoginLifetime)); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "expired") {
		t.Errorf("expired: %v, want ErrInvalid", err)
	}
	if _, err := SealApprovalLogin(Key{}, want); !errors.Is(err, ErrInvalid) {
		t.Errorf("zero key: %v, want ErrInvalid", err)
	}
}

func TestMergeLogin(t *testing.T) {
	old, next := key(t, 1), key(t, 2)
	keys := Keys{old.ID: old, next.ID: next}

	// A timestamp is longest with 999,999,999 nanoseconds.
	want := mergeLogin(now.Add(LoginLifetime-1), now.Add(15*time.Minute-1))
	s, err := SealMergeLogin(old, want, now)
	if err != nil {
		t.Fatal(err)
	}

	// The size that ADR 0092 calculates for the longest names.
	if len(s) != 943 {
		t.Errorf("%d bytes, want 943", len(s))
	}
	if got, err := OpenMergeLogin(keys, s, now); err != nil || !proto.Equal(got, want) {
		t.Errorf("got %v, %v, want %v", got, err, want)
	}
	if _, err := OpenMergeLogin(keys, s, now.Add(LoginLifetime)); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "login expired") {
		t.Errorf("expired: %v, want ErrInvalid", err)
	}
	if _, err := SealMergeLogin(Key{}, want, now); !errors.Is(err, ErrInvalid) {
		t.Errorf("zero key: %v, want ErrInvalid", err)
	}
}

// A login state can't outlive the merge. Both directions allow the deadline that
// OpenMergeTicket allows.
func TestMergeLoginDeadline(t *testing.T) {
	k := key(t, 1)
	for name, tc := range map[string]struct {
		ahead time.Duration
		want  string
	}{
		"now":             {0, "deadline passed"},
		"last moment":     {1, ""},
		"17 minutes":      {MaxMergeDeadline + MaxSkew, ""},
		"over 17 minutes": {MaxMergeDeadline + MaxSkew + 1, "too far ahead"},
	} {
		ls := mergeLogin(now.Add(LoginLifetime), now.Add(tc.ahead))
		_, sealErr := SealMergeLogin(k, ls, now)
		_, openErr := OpenMergeLogin(Keys{k.ID: k}, loginCookie(t, k, ls), now)
		for _, err := range []error{sealErr, openErr} {
			if tc.want == "" && err != nil || tc.want != "" && (!errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("%s: sealed with %v, opened with %v, want %q", name, sealErr, openErr, tc.want)
			}
		}
	}
}

// A pod seals a login of at most LoginLifetime by its own clock. Only a reader
// allows MaxSkew on top, so a cookie that a pod seals is valid at once.
func TestMergeLoginLifetime(t *testing.T) {
	k := key(t, 1)
	for name, tc := range map[string]struct {
		ahead      time.Duration
		seal, open string
	}{
		"past":            {-1, "login expired", "login expired"},
		"now":             {0, "login expired", "login expired"},
		"last moment":     {1, "", ""},
		"10 minutes":      {LoginLifetime, "", ""},
		"over 10 minutes": {LoginLifetime + 1, "login expires too late", ""},
		"11 minutes":      {LoginLifetime + MaxSkew, "login expires too late", ""},
		"over 11 minutes": {LoginLifetime + MaxSkew + 1, "login expires too late", "login expires too late"},
		"merge deadline":  {15 * time.Minute, "login expires too late", "login expires too late"},
	} {
		ls := mergeLogin(now.Add(tc.ahead), now.Add(15*time.Minute))
		s, sealErr := SealMergeLogin(k, ls, now)
		if tc.seal == "" && sealErr != nil || tc.seal != "" && (s != "" || !errors.Is(sealErr, ErrInvalid) || !strings.Contains(sealErr.Error(), tc.seal)) {
			t.Errorf("%s: sealed %q, %v, want %q", name, s, sealErr, tc.seal)
		}
		got, openErr := OpenMergeLogin(Keys{k.ID: k}, loginCookie(t, k, ls), now)
		if tc.open == "" && openErr != nil || tc.open != "" && (got != nil || !errors.Is(openErr, ErrInvalid) || !strings.Contains(openErr.Error(), tc.open)) {
			t.Errorf("%s: opened %v, %v, want %q", name, got, openErr, tc.open)
		}
	}
}

// Pods of two releases share these cookies, so this one builds each version
// without the message types and constants that define the format.
func TestLoginFormat(t *testing.T) {
	str := func(b []byte, n protowire.Number, v string) []byte {
		return protowire.AppendString(protowire.AppendTag(b, n, protowire.BytesType), v)
	}
	num := func(b []byte, n protowire.Number, v uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(b, n, protowire.VarintType), v)
	}
	at := func(ts *timestamppb.Timestamp) string {
		return string(num(num(nil, 1, uint64(ts.GetSeconds())), 2, uint64(ts.GetNanos())))
	}
	k := key(t, 1)
	keys := Keys{k.ID: k}
	merge := mergeLogin(now.Add(LoginLifetime-1), now.Add(15*time.Minute-1))
	approval := approvalLogin(now.Add(LoginLifetime - 1))
	ordinary := &margitv1.LoginState{
		SchemaVersion: 1, State: merge.GetState(), Nonce: merge.GetNonce(), CodeVerifier: merge.GetCodeVerifier(), ExpiresAt: merge.GetExpiresAt(),
	}

	ssh := proto.CloneOf(ordinary)
	ssh.SchemaVersion, ssh.SshEpoch = 4, "01JF0000000000000000000001"

	common := func(version uint64) []byte {
		b := str(str(str(num(nil, 1, version), 2, merge.GetState()), 3, merge.GetNonce()), 4, merge.GetCodeVerifier())
		return str(b, 5, at(merge.GetExpiresAt()))
	}

	// names appends org, repo and the three IDs from field n on.
	names := func(b []byte, n protowire.Number) []byte {
		for _, v := range []string{
			strings.Repeat("o", 39), strings.Repeat("r", 100),
			"01JF0000000000000000000001", "01JF0000000000000000000002", "01JF0000000000000000000003",
		} {
			b = str(b, n, v)
			n++
		}
		return b
	}
	mt := str(str(names(num(nil, 1, 1), 2), 7, "01JF0000000000000000000004"), 8, strings.Repeat("c", 64))
	mt = str(str(mt, 9, at(merge.GetMergeTicket().GetDeadline())), 10, strings.Repeat("\x05", 48))

	for name, tc := range map[string]struct {
		body []byte
		open func(Keys, string, time.Time) (*margitv1.LoginState, error)
		want *margitv1.LoginState
	}{
		"ordinary": {common(1), OpenLogin, ordinary},
		"approval": {names(common(2), 6), OpenApprovalLogin, approval},
		"merge":    {str(common(3), 11, string(mt)), OpenMergeLogin, merge},
		"SSH":      {str(common(4), 12, ssh.GetSshEpoch()), OpenSSHLogin, ssh},
		"ref policy": {
			str(str(str(common(5), 6, strings.Repeat("o", 39)), 7, strings.Repeat("r", 100)), 8, "01JF0000000000000000000001"),
			OpenRefPolicyLogin, refPolicyLogin(now.Add(LoginLifetime - 1)),
		},
	} {
		cookie := sign(t, k, tc.body, k.macWith("margit.v1.LoginState\x00", tc.body))
		if got, err := tc.open(keys, cookie, now); err != nil || !proto.Equal(got, tc.want) {
			t.Errorf("%s: got %v, %v, want %v", name, got, err, tc.want)
		}
	}
}

// The five kinds of sign-in share a cookie and a MAC domain, so only the schema
// version keeps them apart. A sign-in to edit branch protection has no writer yet.
func TestLoginKindsNotInterchangeable(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	type kind struct {
		name  string
		state *margitv1.LoginState
		seal  func(Key, *margitv1.LoginState) (string, error)
		open  func(Keys, string, time.Time) (*margitv1.LoginState, error)
	}
	kinds := []kind{
		{"ordinary", login(now.Add(LoginLifetime)), SealLogin, OpenLogin},
		{"approval", approvalLogin(now.Add(LoginLifetime)), SealApprovalLogin, OpenApprovalLogin},
		{"merge", mergeLogin(now.Add(LoginLifetime), now.Add(15*time.Minute)), func(k Key, ls *margitv1.LoginState) (string, error) {
			return SealMergeLogin(k, ls, now)
		}, OpenMergeLogin},
		{"SSH", sshLogin(now.Add(LoginLifetime)), func(k Key, ls *margitv1.LoginState) (string, error) {
			return SealSSHLogin(k, ls, now)
		}, OpenSSHLogin},
		{"ref policy", refPolicyLogin(now.Add(LoginLifetime)), nil, OpenRefPolicyLogin},
	}
	for i, reader := range kinds {
		mixed := proto.CloneOf(reader.state)
		if mixed.GetSshEpoch() == "" {
			mixed.SshEpoch = "01JF0000000000000000000001"
		} else {
			mixed.SshEpoch = ""
		}
		if reader.seal != nil {
			if _, err := reader.seal(k, mixed); !errors.Is(err, ErrInvalid) {
				t.Errorf("%s with wrong epoch: sealed with %v", reader.name, err)
			}
		}
		if _, err := reader.open(keys, loginCookie(t, k, mixed), now); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s with wrong epoch: opened with %v", reader.name, err)
		}
		for j, other := range kinds {
			if i == j {
				continue
			}
			want := fmt.Sprintf("login schema version %d", j+1)
			if reader.seal != nil {
				if s, err := reader.seal(k, other.state); s != "" || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), want) {
					t.Errorf("%s sealed as %s: %q, %v, want %q", other.name, reader.name, s, err, want)
				}
			}
			if ls, err := reader.open(keys, loginCookie(t, k, other.state), now); ls != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), want) {
				t.Errorf("%s opened as %s: %v, %v, want %q", other.name, reader.name, ls, err, want)
			}
		}
	}
}

// The low 32 bits of the stored version are a version that a reader knows. No
// reader opens it, even if the state also holds a version in range.
func TestLoginVersionOver32Bits(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	version := func(v uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), v)
	}
	cookie := func(parts ...[]byte) string {
		body := slices.Concat(parts...)
		return sign(t, k, body, k.macWith(loginPrefix, body))
	}
	expires := now.Add(LoginLifetime)
	kinds := []struct {
		name  string
		state *margitv1.LoginState
		open  func(Keys, string, time.Time) (*margitv1.LoginState, error)
	}{
		{"ordinary", login(expires), OpenLogin},
		{"approval", approvalLogin(expires), OpenApprovalLogin},
		{"merge", mergeLogin(expires, now.Add(15*time.Minute)), OpenMergeLogin},
		{"SSH", sshLogin(expires), OpenSSHLogin},
		{"ref policy", refPolicyLogin(expires), OpenRefPolicyLogin},
	}
	for _, kind := range kinds {
		v := uint64(kind.state.GetSchemaVersion())
		kind.state.SchemaVersion = 0
		rest, err := proto.Marshal(kind.state)
		if err != nil {
			t.Fatal(err)
		}

		// The same state opens with its version in range, even if that occurs twice.
		for name, s := range map[string]string{
			"once":  cookie(version(v), rest),
			"twice": cookie(version(v), rest, version(v)),
		} {
			if ls, err := kind.open(keys, s, now); err != nil || uint64(ls.GetSchemaVersion()) != v {
				t.Errorf("%s, version in range %s: %v, %v", kind.name, name, ls, err)
			}
		}

		for _, over := range []uint64{1<<32 + v, 1<<63 + v} {
			want := fmt.Sprintf("login schema version %d", over)
			for name, s := range map[string]string{
				"only":   cookie(version(over), rest),
				"first":  cookie(version(over), version(v), rest),
				"second": cookie(version(v), rest, version(over)),
			} {
				for _, reader := range kinds {
					if ls, err := reader.open(keys, s, now); ls != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), want) {
						t.Errorf("%s, %s, opened as %s: %v, %v, want %q", kind.name, name, reader.name, ls, err, want)
					}
				}
			}
		}
	}
}

// Both directions refuse an ordinary login and a sign-in for an approval that
// hold a merge ticket, even an empty one.
func TestLoginWithMergeTicket(t *testing.T) {
	k := key(t, 1)
	for name, mt := range map[string]*margitv1.MergeTicket{"empty": {}, "valid": mergeTicket(now.Add(15 * time.Minute))} {
		ordinary, approval := login(now.Add(LoginLifetime)), approvalLogin(now.Add(LoginLifetime))
		ordinary.MergeTicket, approval.MergeTicket = mt, mt
		_, sealLogin := SealLogin(k, ordinary)
		_, openLogin := OpenLogin(Keys{k.ID: k}, loginCookie(t, k, ordinary), now)
		_, sealApproval := SealApprovalLogin(k, approval)
		_, openApproval := OpenApprovalLogin(Keys{k.ID: k}, loginCookie(t, k, approval), now)
		for call, err := range map[string]error{
			"SealLogin": sealLogin, "OpenLogin": openLogin, "SealApprovalLogin": sealApproval, "OpenApprovalLogin": openApproval,
		} {
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "holds a merge ticket") {
				t.Errorf("%s: %s = %v, want ErrInvalid", name, call, err)
			}
		}
	}
}

// Both directions refuse a sign-in for a merge with an invalid field.
// TestMergeTicketFields has every rule for the ticket itself.
func TestMergeLoginFields(t *testing.T) {
	k := key(t, 1)
	for name, tc := range map[string]struct {
		change func(*margitv1.LoginState)
		want   string
	}{
		"schema version":          {func(ls *margitv1.LoginState) { ls.SchemaVersion = 4 }, "login schema version 4"},
		"unknown field":           {func(ls *margitv1.LoginState) { ls.ProtoReflect().SetUnknown(unknown()) }, "login state: unknown field"},
		"unknown field in expiry": {func(ls *margitv1.LoginState) { ls.GetExpiresAt().ProtoReflect().SetUnknown(unknown()) }, "login state: unknown field"},
		"no state":                {func(ls *margitv1.LoginState) { ls.State = "" }, "empty login state field"},
		"no nonce":                {func(ls *margitv1.LoginState) { ls.Nonce = "" }, "empty login state field"},
		"no verifier":             {func(ls *margitv1.LoginState) { ls.CodeVerifier = "" }, "empty login state field"},
		"no expiry":               {func(ls *margitv1.LoginState) { ls.ExpiresAt = nil }, "invalid expiry"},
		"invalid expiry":          {func(ls *margitv1.LoginState) { ls.GetExpiresAt().Nanos = 1e9 }, "invalid expiry"},
		"org to approve":          {func(ls *margitv1.LoginState) { ls.Org = "acme" }, "names a version"},
		"repo to approve":         {func(ls *margitv1.LoginState) { ls.Repo = "app" }, "names a version"},
		"repository to approve":   {func(ls *margitv1.LoginState) { ls.RepoId = otherULID }, "names a version"},
		"pull request to approve": {func(ls *margitv1.LoginState) { ls.PullRequestId = otherULID }, "names a version"},
		"version to approve":      {func(ls *margitv1.LoginState) { ls.VersionId = otherULID }, "names a version"},
		"no ticket":               {func(ls *margitv1.LoginState) { ls.MergeTicket = nil }, "merge ticket: schema version 0"},
		"empty ticket":            {func(ls *margitv1.LoginState) { ls.MergeTicket = &margitv1.MergeTicket{} }, "merge ticket: schema version 0"},
		"ticket version":          {func(ls *margitv1.LoginState) { ls.GetMergeTicket().SchemaVersion = 2 }, "merge ticket: schema version 2"},
		"unknown field in ticket": {func(ls *margitv1.LoginState) { ls.GetMergeTicket().ProtoReflect().SetUnknown(unknown()) }, "merge ticket: unknown field"},
		"ticket without digest":   {func(ls *margitv1.LoginState) { ls.GetMergeTicket().RequestDigest = nil }, "request digest"},
	} {
		ls := mergeLogin(now.Add(LoginLifetime), now.Add(15*time.Minute))
		tc.change(ls)
		if s, err := SealMergeLogin(k, ls, now); s != "" || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: sealed %q, %v, want ErrInvalid with %q", name, s, err, tc.want)
		}
		got, err := OpenMergeLogin(Keys{k.ID: k}, loginCookie(t, k, ls), now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: opened %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}
}

// Both directions refuse an ordinary login that names any part of a version to
// approve.
func TestOrdinaryLoginTarget(t *testing.T) {
	const id = "01JF0000000000000000000009"
	k := key(t, 1)
	for name, change := range map[string]func(*margitv1.LoginState){
		"org":             func(ls *margitv1.LoginState) { ls.Org = "acme" },
		"repo":            func(ls *margitv1.LoginState) { ls.Repo = "app" },
		"repository ID":   func(ls *margitv1.LoginState) { ls.RepoId = id },
		"pull request ID": func(ls *margitv1.LoginState) { ls.PullRequestId = id },
		"version ID":      func(ls *margitv1.LoginState) { ls.VersionId = id },
	} {
		ls := login(now.Add(LoginLifetime))
		change(ls)
		if s, err := SealLogin(k, ls); s != "" || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "names a version") {
			t.Errorf("%s: sealed %q, %v, want ErrInvalid", name, s, err)
		}
		got, err := OpenLogin(Keys{k.ID: k}, loginCookie(t, k, ls), now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "names a version") {
			t.Errorf("%s: opened %v, %v, want ErrInvalid", name, got, err)
		}
	}
}

// Both directions refuse a sign-in that doesn't name one version in full.
func TestApprovalLoginFields(t *testing.T) {
	const lower = "01jf0000000000000000000009"
	k := key(t, 1)
	for name, tc := range map[string]struct {
		change func(*margitv1.LoginState)
		want   string
	}{
		"schema version":     {func(ls *margitv1.LoginState) { ls.SchemaVersion = 3 }, "schema version 3"},
		"no state":           {func(ls *margitv1.LoginState) { ls.State = "" }, "empty login state field"},
		"no nonce":           {func(ls *margitv1.LoginState) { ls.Nonce = "" }, "empty login state field"},
		"no verifier":        {func(ls *margitv1.LoginState) { ls.CodeVerifier = "" }, "empty login state field"},
		"no org":             {func(ls *margitv1.LoginState) { ls.Org = "" }, "organization"},
		"invalid org":        {func(ls *margitv1.LoginState) { ls.Org = "Acme" }, "organization"},
		"no repo":            {func(ls *margitv1.LoginState) { ls.Repo = "" }, "repository"},
		"every repo":         {func(ls *margitv1.LoginState) { ls.Repo = "*" }, "repository"},
		"no repository ID":   {func(ls *margitv1.LoginState) { ls.RepoId = "" }, "repository ID"},
		"repository ID":      {func(ls *margitv1.LoginState) { ls.RepoId = lower }, "repository ID"},
		"no pull request ID": {func(ls *margitv1.LoginState) { ls.PullRequestId = "" }, "pull request ID"},
		"pull request ID":    {func(ls *margitv1.LoginState) { ls.PullRequestId = lower }, "pull request ID"},
		"no version ID":      {func(ls *margitv1.LoginState) { ls.VersionId = "" }, "version ID"},
		"version ID":         {func(ls *margitv1.LoginState) { ls.VersionId = lower }, "version ID"},
	} {
		ls := approvalLogin(now.Add(LoginLifetime))
		tc.change(ls)
		if s, err := SealApprovalLogin(k, ls); s != "" || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: sealed %q, %v, want ErrInvalid with %q", name, s, err, tc.want)
		}
		got, err := OpenApprovalLogin(Keys{k.ID: k}, loginCookie(t, k, ls), now)
		if got != nil || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: opened %v, %v, want ErrInvalid with %q", name, got, err, tc.want)
		}
	}
}

func TestOpenLoginRefused(t *testing.T) {
	k := key(t, 1)
	keys := Keys{k.ID: k}
	seal := func(ls *margitv1.LoginState) string { return loginCookie(t, k, ls) }
	with := func(f func(*margitv1.LoginState)) string {
		ls := login(now.Add(LoginLifetime))
		f(ls)
		return seal(ls)
	}
	good := seal(login(now.Add(LoginLifetime)))
	raw, _ := encoding.DecodeString(good)
	var signed margitv1.SignedToken
	if err := proto.Unmarshal(raw, &signed); err != nil {
		t.Fatal(err)
	}
	signed.GetMac().GetValue()[0] ^= 1
	flipped, _ := proto.Marshal(&signed)
	tok, _, err := Issue(k, alice, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	other, err := SealLogin(key(t, 2), login(now.Add(LoginLifetime)))
	if err != nil {
		t.Fatal(err)
	}

	for name, s := range map[string]string{
		"flipped MAC":    encoding.EncodeToString(flipped),
		"unknown key":    other,
		"access token":   strings.TrimPrefix(tok, Prefix),
		"expired":        seal(login(now)),
		"expires late":   seal(login(now.Add(LoginLifetime + MaxSkew + time.Second))),
		"schema version": with(func(ls *margitv1.LoginState) { ls.SchemaVersion = 2 }),
		"empty state":    with(func(ls *margitv1.LoginState) { ls.State = "" }),
		"empty nonce":    with(func(ls *margitv1.LoginState) { ls.Nonce = "" }),
		"empty verifier": with(func(ls *margitv1.LoginState) { ls.CodeVerifier = "" }),
		"over 1 KiB":     with(func(ls *margitv1.LoginState) { ls.State = strings.Repeat("s", maxLogin) }),
		"line break":     good[:10] + "\n" + good[10:],
		"not base64":     "!!!",
		"not a protobuf": encoding.EncodeToString([]byte{0xff}),
		"empty":          "",
	} {
		if _, err := OpenLogin(keys, s, now); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}

	// A MAC under another algorithm name, and one by a Key with no secret.
	body, _ := proto.Marshal(login(now.Add(LoginLifetime)))
	craft := func(k Key, alg string) string {
		b, _ := proto.Marshal(&margitv1.SignedToken{Token: body, Mac: &margitv1.Signature{Algorithm: alg, KeyId: k.ID, Value: k.macWith(loginPrefix, body)}})
		return encoding.EncodeToString(b)
	}
	if _, err := OpenLogin(keys, craft(k, "HMAC-SHA-256"), now); !errors.Is(err, ErrInvalid) {
		t.Errorf("algorithm: %v", err)
	}
	zero := Key{ID: k.ID}
	if _, err := OpenLogin(Keys{zero.ID: zero}, craft(zero, Algorithm), now); !errors.Is(err, ErrInvalid) {
		t.Errorf("zero key: %v", err)
	}

	if _, err := SealLogin(Key{}, login(now)); !errors.Is(err, ErrInvalid) {
		t.Errorf("zero key: %v", err)
	}
}

// FuzzOpenLogin opens each input as a cookie, and as the login state of a
// cookie with a valid MAC, which no input could reach otherwise.
func FuzzOpenLogin(f *testing.F) {
	k, err := NewKey(make([]byte, 48))
	if err != nil {
		f.Fatal(err)
	}
	s, err := SealLogin(k, login(now.Add(time.Minute)))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(s)
	f.Add("")
	for _, ls := range []*margitv1.LoginState{
		sshLogin(now.Add(time.Minute)), refPolicyLogin(now.Add(time.Minute)),
		mergeLogin(now.Add(time.Minute), now.Add(time.Minute)), mergeLogin(now.Add(LoginLifetime+MaxSkew), now.Add(15*time.Minute)), approvalLogin(now.Add(time.Minute)), login(now.Add(time.Minute)), login(now), login(now.Add(2 * LoginLifetime)),
		{SchemaVersion: LoginSchemaVersion},
		{SchemaVersion: LoginSchemaVersion + 1},
	} {
		b, err := proto.Marshal(ls)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(string(b))
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, cookie := range []string{s, sign(t, k, []byte(s), k.macWith(loginPrefix, []byte(s)))} {
			ls, err := OpenLogin(Keys{k.ID: k}, cookie, now)
			if err == nil && (ls.GetState() == "" || ls.GetNonce() == "" || ls.GetCodeVerifier() == "" || !now.Before(ls.GetExpiresAt().AsTime())) {
				t.Fatalf("opened %v", ls)
			}

			ssh, sshErr := OpenSSHLogin(Keys{k.ID: k}, cookie, now)
			if sshErr == nil && (err == nil || ssh.GetSchemaVersion() != 4) {
				t.Fatalf("opened as SSH: %v", ssh)
			}

			refPolicy, refPolicyErr := OpenRefPolicyLogin(Keys{k.ID: k}, cookie, now)
			if refPolicyErr == nil && (err == nil || sshErr == nil || refPolicy.GetSchemaVersion() != 5) {
				t.Fatalf("opened as ref policy: %v", refPolicy)
			}

			// The same holds for a sign-in for a merge as for an approval below, except
			// that sealing doesn't allow MaxSkew on the expiry.
			merge, mergeErr := OpenMergeLogin(Keys{k.ID: k}, cookie, now)
			if mergeErr == nil {
				if _, approvalErr := OpenApprovalLogin(Keys{k.ID: k}, cookie, now); err == nil || approvalErr == nil {
					t.Fatalf("opened as two kinds: %v", merge)
				}
				late := merge.GetExpiresAt().AsTime().After(now.Add(LoginLifetime))
				if _, err := SealMergeLogin(k, merge, now); (err != nil) != late {
					t.Fatalf("opened %v, and SealMergeLogin = %v, want an error only for a late expiry", merge, err)
				}
			}

			// Whatever opens as a sign-in for an approval can be sealed as one, and
			// never opens as an ordinary login.
			approval, approvalErr := OpenApprovalLogin(Keys{k.ID: k}, cookie, now)
			if approvalErr != nil {
				continue
			}
			if err == nil {
				t.Fatalf("opened as both kinds: %v", approval)
			}
			if _, err := SealApprovalLogin(k, approval); err != nil {
				t.Fatalf("opened %v, which SealApprovalLogin refuses: %v", approval, err)
			}
		}
	})
}
