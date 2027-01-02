// Package serverconfig decodes the configuration files of margit-store and
// margit-forge. See docs/adr/0142-server-configuration-files.md.
package serverconfig

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"time"
)

// maxSize is the most bytes a configuration file can have.
const maxSize = 1 << 20

var (
	// ErrRead means the file can't be opened or read.
	ErrRead = errors.New("cannot read the configuration file")

	// ErrInvalid means the content of the file is invalid.
	ErrInvalid = errors.New("invalid configuration file")
)

// Kind is the type of a setting. Its value completes the error for a setting of
// another type.
type Kind string

// The kinds of settings. Int and Uint are 64-bit JSON integers, and Duration is
// a string that time.ParseDuration accepts.
const (
	Bool     Kind = "a boolean"
	Int      Kind = "a 64-bit integer"
	Uint     Kind = "an unsigned 64-bit integer"
	String   Kind = "a string"
	Duration Kind = "a duration string"
	Strings  Kind = "an array of strings"
)

// Load reads the configuration file of server at path. The schema maps the name
// of each setting to its kind.
//
// The result has an entry for each setting in the file, also for one that is
// false, zero or empty. An entry holds the setting's value as flag arguments,
// one per element for Strings and exactly one for every other kind.
//
// The path can name the wrong file, such as one with credentials. Errors
// therefore hold only fixed text and setting names from the schema, and don't
// wrap the errors of the decoder or the file system.
func Load(path, server string, schema map[string]Kind) (map[string][]string, error) {
	f, err := os.Open(path) // #nosec G304 -- The path comes only from the operator's -config flag.
	if err != nil {
		return nil, ErrRead
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, ErrRead
	}
	if len(b) > maxSize {
		return nil, invalid("over 1 MiB")
	}
	return decode(b, server, schema)
}

func decode(b []byte, server string, schema map[string]Kind) (map[string][]string, error) {
	file, err := object("the file", b)
	if err != nil {
		return nil, err
	}

	// The version comes first, because another version can have other members.
	switch v := file["version"]; {
	case v.Kind() != jsontext.KindNumber:
		return nil, invalid("version must be the integer 1")
	case string(v) != "1":
		return nil, invalid("unsupported version")
	}
	for name := range file {
		if name != "version" && name != "server" && name != "settings" {
			return nil, invalid("unknown member besides version, server and settings")
		}
	}
	if s, ok := str(file["server"]); !ok || s != server {
		return nil, invalid("server must be " + server)
	}
	if file["settings"] == nil {
		return nil, invalid("settings is required")
	}
	raw, err := object("settings", file["settings"])
	if err != nil {
		return nil, err
	}

	settings := make(map[string][]string, len(raw))
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		kind, ok := schema[name]
		if !ok {
			return nil, invalid("unknown setting")
		}
		args, ok := arguments(raw[name], kind)
		if !ok {
			return nil, invalid(name + " must be " + string(kind))
		}
		settings[name] = args
	}
	return settings, nil
}

// object returns the members of the JSON object b. The decoder refuses
// duplicate names at any depth, invalid UTF-8, comments and trailing data.
func object(what string, b []byte) (map[string]jsontext.Value, error) {
	var m map[string]jsontext.Value
	err := json.Unmarshal(b, &m)
	switch {
	case errors.Is(err, jsontext.ErrDuplicateName):
		return nil, invalid("duplicate name")
	case err != nil || m == nil: // A null leaves the map nil.
		return nil, invalid(what + " must be one valid JSON object")
	}
	return m, nil
}

// arguments returns v as flag arguments, and false if it isn't of the kind.
func arguments(v jsontext.Value, kind Kind) ([]string, bool) {
	s, ok := string(v), false
	switch kind {
	case Bool:
		ok = s == "true" || s == "false"
	case Int:
		_, err := strconv.ParseInt(s, 10, 64)
		ok = err == nil
	case Uint:
		_, err := strconv.ParseUint(s, 10, 64)
		ok = err == nil
	case String:
		s, ok = str(v)
	case Duration:
		if s, ok = str(v); ok {
			_, err := time.ParseDuration(s)
			ok = err == nil
		}
	case Strings:
		return list(v)
	}
	return []string{s}, ok
}

func list(v jsontext.Value) ([]string, bool) {
	var elems []jsontext.Value
	if v.Kind() != jsontext.KindBeginArray || json.Unmarshal(v, &elems) != nil {
		return nil, false
	}
	out := make([]string, len(elems))
	for i, e := range elems {
		var ok bool
		if out[i], ok = str(e); !ok {
			return nil, false
		}
	}
	return out, true
}

// str checks the kind itself, because Unmarshal reads a null as "".
func str(v jsontext.Value) (string, bool) {
	var s string
	ok := v.Kind() == jsontext.KindString && json.Unmarshal(v, &s) == nil
	return s, ok
}

func invalid(reason string) error {
	return fmt.Errorf("%w: %s", ErrInvalid, reason)
}
