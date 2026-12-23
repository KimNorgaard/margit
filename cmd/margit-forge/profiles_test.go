package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/profiles"
)

const (
	testAccount  = "01JF0000000000000000000000"
	otherAccount = "01JF0000000000000000000001"
)

func mustOpenProfiles(t *testing.T, c profileConfig) *profileStore {
	t.Helper()
	p, err := openProfiles(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.db.Close() })
	return p
}

func TestOpenProfilesOff(t *testing.T) {
	if p, err := openProfiles(profileConfig{}); p != nil || err != nil {
		t.Errorf("got %v, %v, want profiles off", p, err)
	}
}

func TestOpenProfilesRefuses(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	dsn := writeFile(t, "postgres://sentinel:sentinel@127.0.0.1:1/sentinel?sslmode=disable")
	for name, tt := range map[string]struct {
		config profileConfig
		want   string
	}{
		"claim without DSN":      {profileConfig{claim: "name"}, "need a database"},
		"format without DSN":     {profileConfig{format: profiles.Full}, "need a database"},
		"reserved without DSN":   {profileConfig{reserved: []string{"ops"}}, "need a database"},
		"assign without DSN":     {profileConfig{assign: true}, "need a database"},
		"format without claim":   {profileConfig{dsnFile: dsn, format: profiles.Full}, "need a handle claim"},
		"reserved without claim": {profileConfig{dsnFile: dsn, reserved: []string{"ops"}}, "need a handle claim"},
		"claim without format":   {profileConfig{dsnFile: dsn, claim: "name"}, "unknown handle format"},
		"bad reserved name":      {profileConfig{dsnFile: dsn, claim: "name", format: profiles.Full, reserved: []string{"--"}}, "can't be a handle"},
		"missing file":           {profileConfig{dsnFile: filepath.Join(t.TempDir(), "sentinel")}, "no such file"},
		"DSN as file":            {profileConfig{dsnFile: "postgres://sentinel:sentinel@127.0.0.1/sentinel"}, "no such file"},
		"unsafe DSN":             {profileConfig{dsnFile: writeFile(t, "postgres://sentinel:sentinel@db.example.com/sentinel")}, "sslmode=verify-full"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := openProfiles(tt.config)
			if err == nil {
				t.Fatal("no error")
			}
			if !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "sentinel") {
				t.Errorf("got %q, want %q and no sentinel", err, tt.want)
			}
		})
	}
}

// Nothing listens on the DSN's port, so a connection attempt fails.
func TestOpenProfilesWithoutDatabase(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	c := profileConfig{dsnFile: writeFile(t, "postgres://forge@127.0.0.1:1/forge?sslmode=disable")}

	off := mustOpenProfiles(t, c)
	if got, err := off.assign(t.Context(), testAccount, nil); !errors.Is(err, errAssignmentOff) {
		t.Errorf("assign while off: got %q, %v, want errAssignmentOff", got, err)
	}

	c.assign = true
	on := mustOpenProfiles(t, c)
	if got, err := on.assign(t.Context(), testAccount, nil); err == nil || errors.Is(err, errAssignmentOff) {
		t.Errorf("assign: got %q, %v, want a connection error", got, err)
	}
	if n := on.db.Stats().MaxOpenConnections; n != profileMaxConns {
		t.Errorf("the pool allows %d connections, want %d", n, profileMaxConns)
	}
}

func TestProfileSettings(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	_, file := newTestDatabase(t)
	claims := map[string]any{"email": "kn@netic.dk", "email_verified": true}
	c := profileConfig{dsnFile: file, claim: "email", format: profiles.Full, assign: true}

	// Neither opening the store nor using it creates the schema.
	on := mustOpenProfiles(t, c)
	if got, err := on.assign(t.Context(), testAccount, claims); !errors.Is(err, collabdb.ErrMissing) {
		t.Fatalf("before bootstrap: got %q, %v, want ErrMissing", got, err)
	}
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}

	c.reserved = []string{"KN"}
	c.format = profiles.LocalPart
	reserved := mustOpenProfiles(t, c)
	if got, err := reserved.assign(t.Context(), otherAccount, claims); err != nil || got != profiles.DefaultHandle(otherAccount) {
		t.Errorf("reserved handle: got %q, %v, want the default handle", got, err)
	}
	if got, err := on.assign(t.Context(), testAccount, claims); err != nil || got != "kn_netic_dk" {
		t.Errorf("assign: got %q, %v, want kn_netic_dk", got, err)
	}

	// With assignment off, existing profiles can be read and none is added.
	c.assign = false
	off := mustOpenProfiles(t, c)
	if got, err := profiles.Lookup(t.Context(), off.db, testAccount); err != nil || got != "kn_netic_dk" {
		t.Errorf("lookup while off: got %q, %v, want kn_netic_dk", got, err)
	}
	const newAccount = "01JF0000000000000000000002"
	if got, err := off.assign(t.Context(), newAccount, claims); !errors.Is(err, errAssignmentOff) {
		t.Errorf("assign while off: got %q, %v, want errAssignmentOff", got, err)
	}
	if got, err := profiles.Lookup(t.Context(), off.db, newAccount); !errors.Is(err, profiles.ErrNotFound) {
		t.Errorf("new account after assign while off: got %q, %v, want ErrNotFound", got, err)
	}
}
