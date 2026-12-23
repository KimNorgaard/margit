package accounts

import (
	"context"
	"fmt"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Version 2 adds the state records of docs/adr/0083-account-suspension.md. A
// live version 2 directory first needs the fenced recovery that starts its
// epoch, so Encode and Decode refuse one.
const schemaVersion2 = 2

// EncodeV2 is Encode for a version 2 directory. Nothing may write its result to
// Key yet.
func EncodeV2(s Signer, c Config, d *margitv1.AccountDirectory) ([]byte, error) {
	return encodeVersion(s, c, d, schemaVersion2)
}

// DecodeV2 is Decode for a version 2 directory. It refuses version 1.
func DecodeV2(ctx context.Context, v Verifier, c Config, b []byte) (*margitv1.AccountDirectory, error) {
	return decodeVersion(ctx, v, c, b, schemaVersion2)
}

// checkStates checks the state records of d, whose header and bindings are
// valid.
func checkStates(d *margitv1.AccountDirectory) error {
	states := d.GetStates()

	// Both versions share one message, so the decoder doesn't report the field
	// as unknown in version 1.
	if d.GetSchemaVersion() == SchemaVersion {
		if len(states) > 0 {
			return fmt.Errorf("%w: state records in version %d", ErrCorrupt, SchemaVersion)
		}
		return nil
	}

	if err := CheckStateCapacity(d.GetBindings()); err != nil {
		return err
	}
	if err := ValidateStates(d.GetBindings(), states); err != nil {
		return err
	}

	// checkHeader accepts no mutation that changes a state record, so the write
	// of this generation can't have changed one.
	for i, s := range states {
		if e := s.GetEventId(); e == d.GetInitEventId() || e == d.GetEventId() {
			return fmt.Errorf("%w: event of state %d doesn't fit %s", ErrCorrupt, i, d.GetMutation())
		}
	}

	// Only a bind has a binding with the latest event. The account it creates
	// can't have been suspended before.
	for _, b := range d.GetBindings() {
		if b.GetEventId() == d.GetEventId() && FindState(states, b.GetAccountId()) != nil {
			return fmt.Errorf("%w: state record of the account that this generation created", ErrCorrupt)
		}
	}
	return nil
}
