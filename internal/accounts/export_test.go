package accounts

import (
	"time"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// SchemaVersion2 is the schema version of EncodeV2 and DecodeV2.
const SchemaVersion2 = schemaVersion2

// ConfirmSignIn is the decision that Resolver.Confirm makes from a directory.
var ConfirmSignIn = confirmSignIn

// NewTestCredentialChecker returns a checker that shares r and reads the
// directories that load returns, because no Repository loads version 2 yet. As
// Repository.Load does, it refuses a generation below the highest one r had
// confirmed before the read. It doesn't add the ones it reads to r.
func NewTestCredentialChecker(r *Repository, load func() (*margitv1.AccountDirectory, error), clock func() time.Time) *CredentialChecker {
	return &CredentialChecker{repo: r, now: clock, load: func() (Snapshot, error) {
		highest, err := r.state()
		if err != nil {
			return Snapshot{}, err
		}
		d, err := load()
		if err != nil {
			return Snapshot{}, err
		}
		return Snapshot{gen: Generation{Directory: d}}, checkRollback(d, highest)
	}}
}
