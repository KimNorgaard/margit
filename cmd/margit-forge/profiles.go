package main

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/profiles"
)

// profileMaxConns bounds one pod's share of the server's connection limit.
const profileMaxConns = 10

// errAssignmentOff means the operator has not turned on handle assignment.
var errAssignmentOff = errors.New("handle assignment is off")

// profileConfig holds the profile settings. Profiles are off when all are
// empty.
type profileConfig struct {
	dsnFile string

	// Without a claim every new profile gets its default handle.
	claim    string
	format   profiles.Format
	reserved []string

	// assign allows new handles. It is off by default, because a restored
	// database can lack handles that were already given out.
	assign bool
}

// profileStore reads profiles through db and creates them only through assign.
// The owner closes db.
type profileStore struct {
	db      *sql.DB
	handles *profiles.Handles
	canAdd  bool
}

// openProfiles returns nil if profiles are off. It reads the DSN file but opens
// no connection, so an unavailable database or a schema that needs a migration
// shows up only when a profile is used.
func openProfiles(c profileConfig) (*profileStore, error) {
	hasClaimSettings := c.format != "" || len(c.reserved) > 0
	switch {
	case c.dsnFile == "" && (c.claim != "" || hasClaimSettings || c.assign):
		return nil, errors.New("profile settings need a database DSN file")
	case c.dsnFile == "":
		return nil, nil
	case c.claim == "" && hasClaimSettings:
		return nil, errors.New("the handle format and reserved handles need a handle claim")
	}

	// A bad setting fails here even while assignment is off, so that turning it
	// on again brings no new errors.
	handles, err := profiles.NewHandles(c.claim, c.format, c.reserved)
	if err != nil {
		return nil, err
	}
	cfg, err := readDSN(c.dsnFile)
	if err != nil {
		return nil, err
	}
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(profileMaxConns)
	return &profileStore{db: db, handles: handles, canAdd: c.assign}, nil
}

// assign is profiles.Handles.Assign, or errAssignmentOff without using the
// database. Other errors can name the database's host and user, so the caller
// must not log their text.
func (p *profileStore) assign(ctx context.Context, accountID string, claims map[string]any) (string, error) {
	if !p.canAdd {
		return "", errAssignmentOff
	}
	return p.handles.Assign(ctx, p.db, accountID, claims)
}
