package wal

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/KimNorgaard/margit/internal/manifest"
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

// RegisterAutomaticVersion commits r on top of snap for the forge client clientID. One
// CAS writes the entry, the version and the source move, and raises the manifest to
// version 5 if it is older. requestID is the ULID of the HTTP request, the same for each
// call that the request makes.
//
// The caller has checked the forge credential of clientID for repoID. Against snap
// itself, it has checked everything that register.Registrar decides about an automatic
// version, including that no person registered the version ID. Nothing here checks that
// again. An automatic version with the same ID, or one for the same or a later source
// move, gives reviewindex.ErrRegistered, also in a manifest at the size cap.
//
// A registration that would grow the manifest past MaxManifestSize gives
// ErrManifestTooLarge and uploads nothing. That says nothing about another call for the
// same registration.
//
// It never retries. ErrConflict means that this call committed nothing and never will,
// so the caller checks everything again on a newer snapshot. After ErrUnknownOutcome the
// version can be registered or still appear. reads are those of the caller's checks, or
// nil. See docs/adr/0112-automatic-pull-request-versions.md.
func (w *Writer) RegisterAutomaticVersion(ctx context.Context, clientID, requestID, repoID string, snap manifest.Snapshot, r *margitv1.RegisterAutomaticVersion, reads *ReviewReads) (manifest.Snapshot, error) { //nolint:revive // argument-limit: as RegisterVersion, with the client and request in place of the actor.
	a := Actor{Subject: forgePrefix + clientID, RequestID: requestID}
	return w.register(ctx, a, repoID, snap, &margitv1.Entry{Body: &margitv1.Entry_RegisterAutomaticVersion{RegisterAutomaticVersion: r}}, reads)
}

// entryBodies are the fields of Entry that can hold its body.
var entryBodies = (&margitv1.Entry{}).ProtoReflect().Descriptor().Oneofs().ByName("body").Fields()

// checkStoredAutomatic returns an error if the encoded entry b holds a
// RegisterAutomaticVersion of another wire type, or one next to another body or a
// second one. A decoder keeps only one body, so the entry could pass for another one
// and hide a version ID that is in use.
func checkStoredAutomatic(b []byte) error {
	automatic, bodies := false, 0
	err := eachField(b, func(num protowire.Number, typ protowire.Type, _ []byte) error {
		if entryBodies.ByNumber(num) != nil {
			bodies++
		}
		if num != registerAutomaticField {
			return nil
		}
		automatic = true
		if typ != protowire.BytesType {
			return errors.New("wrong wire type")
		}
		return nil
	})
	if err == nil && automatic && bodies > 1 {
		err = errors.New("the entry has more than one body")
	}
	return err
}

// CheckAutomaticVersion returns an error if e, an entry in the log of m, registers an
// automatic version and m has a schema version whose index can't hold one. The first
// automatic version raises the manifest for good, so such a log is damaged. The error
// completes a sentence that starts with the entry.
func CheckAutomaticVersion(m *margitv1.Manifest, e *margitv1.Entry) error {
	if v := m.GetSchemaVersion(); e.GetRegisterAutomaticVersion() != nil && v < manifest.AutomaticSchemaVersion {
		return fmt.Errorf("registers an automatic version, and manifest version %d can't have one", v)
	}
	return nil
}
