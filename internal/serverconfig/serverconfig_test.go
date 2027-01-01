package serverconfig_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/serverconfig"
)

const server = "margit-store"

var schema = map[string]serverconfig.Kind{
	"flag":     serverconfig.Bool,
	"int":      serverconfig.Int,
	"uint":     serverconfig.Uint,
	"string":   serverconfig.String,
	"duration": serverconfig.Duration,
	"list":     serverconfig.Strings,
}

func load(t *testing.T, content string) (map[string][]string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return serverconfig.Load(path, server, schema)
}

func withSettings(s string) string {
	return `{"version":1,"server":"margit-store","settings":` + s + `}`
}

func TestLoad(t *testing.T) {
	for name, tc := range map[string]struct {
		settings string
		want     map[string][]string
	}{
		"none": {`{}`, map[string][]string{}},
		"all kinds": {
			`{"flag":true,"int":-3,"uint":18446744073709551615,"string":"a,\u00e9","duration":"1h30m","list":["a","","a"]}`,
			map[string][]string{
				"flag": {"true"}, "int": {"-3"}, "uint": {"18446744073709551615"},
				"string": {"a,é"}, "duration": {"1h30m"}, "list": {"a", "", "a"},
			},
		},
		"zero values are present": {
			`{"flag":false,"int":0,"uint":0,"string":"","duration":"0","list":[]}`,
			map[string][]string{
				"flag": {"false"}, "int": {"0"}, "uint": {"0"}, "string": {""}, "duration": {"0"}, "list": {},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := load(t, withSettings(tc.settings))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// The exact errors show that none of them repeats content of the file.
func TestLoadRefuses(t *testing.T) {
	const (
		notObject   = "the file must be one valid JSON object"
		duplicate   = "duplicate name"
		version     = "version must be the integer 1"
		unsupported = "unsupported version"
		member      = "unknown member besides version, server and settings"
		wrongServer = "server must be margit-store"
		noSettings  = "settings is required"
		badSettings = "settings must be one valid JSON object"
		unknown     = "unknown setting"
		flag        = "flag must be a boolean"
		integer     = "int must be a 64-bit integer"
		unsigned    = "uint must be an unsigned 64-bit integer"
		text        = "string must be a string"
		duration    = "duration must be a duration string"
		list        = "list must be an array of strings"
	)
	for _, tc := range []struct{ name, content, want string }{
		{"empty", ``, notObject},
		{"not JSON", `hunter2`, notObject},
		{"null", `null`, notObject},
		{"array", `["hunter2"]`, notObject},
		{"comment", `{/* hunter2 */"version":1}`, notObject},
		{"trailing data", withSettings(`{}`) + `"hunter2"`, notObject},
		{"invalid UTF-8", withSettings("{\"string\":\"hunter2\xff\"}"), notObject},
		{"byte order mark", "\ufeff" + withSettings(`{}`), notObject},

		{"duplicate member", `{"version":1,"version":1}`, duplicate},
		{"duplicate setting", withSettings(`{"string":"hunter2","string":"b"}`), duplicate},
		{"escaped duplicate setting", withSettings(`{"string":"a","\u0073tring":"b"}`), duplicate},

		{"no version", `{"server":"margit-store","settings":{}}`, version},
		{"null version", `{"version":null}`, version},
		{"string version", `{"version":"1"}`, version},
		{"later version", `{"version":2,"hunter2":true}`, unsupported},
		{"fractional version", `{"version":1.0}`, unsupported},

		{"unknown member", `{"version":1,"hunter2":1}`, member},
		{"mis-cased member", `{"version":1,"Server":"margit-store","settings":{}}`, member},
		{"no server", `{"version":1,"settings":{}}`, wrongServer},
		{"other server", `{"version":1,"server":"margit-forge","settings":{}}`, wrongServer},
		{"null server", `{"version":1,"server":null,"settings":{}}`, wrongServer},
		{"no settings", `{"version":1,"server":"margit-store"}`, noSettings},
		{"null settings", withSettings(`null`), badSettings},
		{"array of settings", withSettings(`["hunter2"]`), badSettings},

		{"unknown setting", withSettings(`{"hunter2":1}`), unknown},
		{"mis-cased setting", withSettings(`{"String":"a"}`), unknown},
		{"setting with a dash", withSettings(`{"-string":"a"}`), unknown},

		{"null boolean", withSettings(`{"flag":null}`), flag},
		{"string for a boolean", withSettings(`{"flag":"true"}`), flag},
		{"null integer", withSettings(`{"int":null}`), integer},
		{"string for an integer", withSettings(`{"int":"1"}`), integer},
		{"fraction", withSettings(`{"int":1.0}`), integer},
		{"exponent", withSettings(`{"int":1e3}`), integer},
		{"integer out of range", withSettings(`{"int":9223372036854775808}`), integer},
		{"negative unsigned integer", withSettings(`{"uint":-1}`), unsigned},
		{"null string", withSettings(`{"string":null}`), text},
		{"number for a string", withSettings(`{"string":1}`), text},
		{"array for a string", withSettings(`{"string":["hunter2"]}`), text},
		{"null duration", withSettings(`{"duration":null}`), duration},
		{"number for a duration", withSettings(`{"duration":1}`), duration},
		{"malformed duration", withSettings(`{"duration":"hunter2"}`), duration},
		{"null list", withSettings(`{"list":null}`), list},
		{"string for a list", withSettings(`{"list":"hunter2"}`), list},
		{"null in a list", withSettings(`{"list":["hunter2",null]}`), list},
		{"number in a list", withSettings(`{"list":["hunter2",1]}`), list},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := load(t, tc.content)
			if !errors.Is(err, serverconfig.ErrInvalid) || err.Error() != "invalid configuration file: "+tc.want {
				t.Errorf("error %v, want %q", err, tc.want)
			}
			if got != nil {
				t.Errorf("got settings %q with an error", got)
			}
		})
	}
}

func TestLoadSize(t *testing.T) {
	content := withSettings(`{}`)
	content += strings.Repeat(" ", 1<<20-len(content))
	if _, err := load(t, content); err != nil {
		t.Errorf("1 MiB: %v", err)
	}
	_, err := load(t, content+" ")
	if !errors.Is(err, serverconfig.ErrInvalid) || err.Error() != "invalid configuration file: over 1 MiB" {
		t.Errorf("over 1 MiB: %v", err)
	}
}

func TestLoadUnreadable(t *testing.T) {
	dir := t.TempDir()
	for name, path := range map[string]string{
		"missing":   filepath.Join(dir, "hunter2"),
		"directory": dir,
		"no path":   "",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := serverconfig.Load(path, server, schema)
			if !errors.Is(err, serverconfig.ErrRead) || err.Error() != "cannot read the configuration file" {
				t.Errorf("error %v", err)
			}
		})
	}
}
