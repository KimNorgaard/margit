package wal

import (
	"errors"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// registerAutomaticField is the field number of RegisterAutomaticVersion in Entry.
const registerAutomaticField = 28

// checkRegisterAutomaticVersion returns an error unless r makes a valid automatic
// version record and e names its forge client and no person or token. It doesn't
// check that the previous version, the move or the commits exist. See
// docs/adr/0112-automatic-pull-request-versions.md.
func checkRegisterAutomaticVersion(e *margitv1.Entry, r *margitv1.RegisterAutomaticVersion) error {
	v := r.GetVersion()
	if _, err := reviewindex.AutomaticVersionRecord(r.GetPullRequestId(), r.GetVersionId(), e.GetSeq(), v); err != nil {
		return err
	}
	switch {
	case e.GetActor() != forgePrefix+v.GetForgeClientId():
		return errors.New("the entry's actor isn't the forge client of the version")
	case e.GetActorTokenId() != "" || e.GetActorAccountId() != "":
		return errors.New("the entry has a token ID or an account ID, and an automatic version has neither")
	case !ulid.Valid(e.GetRequestId()):
		return errors.New("invalid request ID")
	}
	return nil
}

// refuseStoredAutomatic returns an error if the encoded entry b holds a
// RegisterAutomaticVersion, even a valid one, one of another wire type or one
// that a later body replaces.
//
// No manifest version that this code reads can have such an entry. Before a
// reader accepts one, WAL read has to hide its actor and body, verify has to
// replay it, and every version lookup has to find its record.
func refuseStoredAutomatic(b []byte) error {
	return eachField(b, func(num protowire.Number, _ protowire.Type, _ []byte) error {
		if num == registerAutomaticField {
			return errors.New("automatic versions aren't supported")
		}
		return nil
	})
}
