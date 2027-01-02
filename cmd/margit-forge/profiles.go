package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/profiles"
	"github.com/KimNorgaard/margit/internal/transport/webui"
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

func addProfileFlags(fs *flag.FlagSet, c *profileConfig) {
	fs.StringVar(&c.dsnFile, "database-dsn-file", "", "`file` with the PostgreSQL URL of the collaboration database, which turns profiles on and needs sign-in")
	fs.BoolVar(&c.assign, "profile-assign-handles", false, "create profiles at sign-in; keep it off after a database restore until the lost handles are back")
	fs.Func("profile-handle-claim", "ID token `claim` that new handles are made from (default none, which makes handles that reveal no claim)", func(s string) error {
		// Handles are permanent, so a claim that never matches must not go unnoticed.
		if s == "" || strings.TrimSpace(s) != s {
			return errors.New("must be a claim name without spaces around it")
		}
		c.claim = s
		return nil
	})
	fs.Func("profile-handle-format", "`part` of the claim to use, full or local-part, required with -profile-handle-claim", func(s string) error {
		f := profiles.Format(s)
		if f != profiles.Full && f != profiles.LocalPart {
			return errors.New("must be full or local-part")
		}
		c.format = f
		return nil
	})
	fs.Func("profile-reserved-handles", "comma-separated `handles` that no claim can take, besides admin and margit", func(s string) error {
		c.reserved = strings.Split(s, ",")
		return nil
	})
}

// profileStore reads profiles through db and creates them only through assign.
// The owner closes db.
type profileStore struct {
	db      *sql.DB
	handles *profiles.Handles
	canAdd  bool

	// password is the one that db signs in with, for comparison with other secrets.
	password string
}

// openProfiles returns nil if profiles are off. It reads the DSN file but opens
// no connection, so an unavailable database or a schema that needs a migration
// shows up only when a profile is used.
func openProfiles(c profileConfig) (*profileStore, error) {
	handles, cfg, err := readProfiles(c)
	if err != nil || cfg == nil {
		return nil, err
	}
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(profileMaxConns)
	return &profileStore{db: db, handles: handles, canAdd: c.assign, password: cfg.Password}, nil
}

// readProfiles checks the settings and reads the DSN file. It opens no database
// handle, because even an unused one starts a goroutine. Without an error, the
// results are nil only if profiles are off.
func readProfiles(c profileConfig) (*profiles.Handles, *pgx.ConnConfig, error) {
	hasClaimSettings := c.format != "" || len(c.reserved) > 0
	switch {
	case c.dsnFile == "" && (c.claim != "" || hasClaimSettings || c.assign):
		return nil, nil, errors.New("profile settings need a database DSN file")
	case c.dsnFile == "":
		return nil, nil, nil
	case c.claim == "" && hasClaimSettings:
		return nil, nil, errors.New("the handle format and reserved handles need a handle claim")
	case c.claim != "" && c.format == "":
		return nil, nil, errors.New("-profile-handle-claim needs -profile-handle-format")
	}

	// A bad setting fails here even while assignment is off, so that turning it
	// on again brings no new errors.
	handles, err := profiles.NewHandles(c.claim, c.format, c.reserved)
	if err != nil {
		return nil, nil, &settingError{"profile-reserved-handles", "a name in it can't be a handle", err}
	}
	cfg, err := readDSN(c.dsnFile)
	if err != nil {
		return nil, nil, err
	}
	return handles, cfg, nil
}

// show turns on the profiles of the web UI.
func (p *profileStore) show(auth *webui.Auth) {
	auth.AssignProfile, auth.LookupProfile, auth.LookupProfiles = p.assignAtSignIn, p.lookup, p.lookupAll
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

// assignAtSignIn implements webui.Auth.AssignProfile. While assignment is off it
// does nothing.
func (p *profileStore) assignAtSignIn(ctx context.Context, accountID string, claims map[string]any) error {
	_, err := p.assign(ctx, accountID, claims)
	if err == nil || errors.Is(err, errAssignmentOff) {
		return nil
	}
	return databaseError(ctx, err)
}

// lookup implements webui.Auth.LookupProfile. It works while assignment is off
// too.
func (p *profileStore) lookup(ctx context.Context, accountID string) (string, error) {
	handle, err := profiles.Lookup(ctx, p.db, accountID)
	if errors.Is(err, profiles.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", databaseError(ctx, err)
	}
	return handle, nil
}

// lookupAll implements webui.Auth.LookupProfiles, as lookup does LookupProfile.
func (p *profileStore) lookupAll(ctx context.Context, accountIDs []string) (map[string]string, error) {
	handles, err := profiles.LookupAll(ctx, p.db, accountIDs)
	if err != nil {
		return nil, databaseError(ctx, err)
	}
	return handles, nil
}
