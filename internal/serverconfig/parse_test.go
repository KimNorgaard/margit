package serverconfig_test

import (
	"bytes"
	"errors"
	"flag"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/serverconfig"
)

type values struct {
	Flag     bool
	Int      int
	Uint     uint64
	String   string
	Duration time.Duration
	List     []string
	Once     string
}

var defaults = values{Flag: true, Int: 1, Uint: 2, String: "default", Duration: time.Hour}

// newFlags has one flag per kind, and one that refuses a second value as
// -push-cert-seed-file does.
func newFlags() (*flag.FlagSet, *values, *bytes.Buffer) {
	var v values
	var out bytes.Buffer
	fs := flag.NewFlagSet("test serve", flag.ContinueOnError)
	fs.SetOutput(&out)
	fs.BoolVar(&v.Flag, "flag", defaults.Flag, "")
	fs.IntVar(&v.Int, "int", defaults.Int, "")
	fs.Uint64Var(&v.Uint, "uint", defaults.Uint, "")
	fs.StringVar(&v.String, "string", defaults.String, "")
	fs.DurationVar(&v.Duration, "duration", defaults.Duration, "")
	fs.Func("list", "", func(s string) error {
		v.List = append(v.List, s)
		return nil
	})
	fs.Func("once", "", func(s string) error {
		if s == "" || v.Once != "" {
			return errors.New("refused " + s)
		}
		v.Once = s
		return nil
	})
	return fs, &v, &out
}

func parseSchema() map[string]serverconfig.Kind {
	s := maps.Clone(schema)
	s["once"] = serverconfig.String
	return s
}

func writeConfig(t *testing.T, settings string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(withSettings(settings)), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParse(t *testing.T) {
	const (
		file = serverconfig.File
		cli  = serverconfig.CommandLine
	)
	type sources = map[string]serverconfig.Source
	for name, tc := range map[string]struct {
		settings string // No -config if empty.
		args     []string
		want     values
		sources  sources // Without the defaults.
		unseen   string  // The setting that Visit misses.
	}{
		"defaults":   {want: defaults},
		"empty file": {settings: `{}`, want: defaults},
		"flags only": {
			args:    []string{"-flag=false", "--int", "3", "-list=a", "-list=b", "-string=x", "-string=y"},
			want:    values{Int: 3, Uint: 2, String: "y", Duration: time.Hour, List: []string{"a", "b"}},
			sources: sources{"flag": cli, "int": cli, "list": cli, "string": cli},
		},
		"file only": {
			settings: `{"flag":false,"int":-3,"uint":4,"string":"x","duration":"1m","list":["a","","a"],"once":"o"}`,
			want:     values{Int: -3, Uint: 4, String: "x", Duration: time.Minute, List: []string{"a", "", "a"}, Once: "o"},
			sources:  sources{"flag": file, "int": file, "uint": file, "string": file, "duration": file, "list": file, "once": file},
		},
		"zero values in the file": {
			settings: `{"flag":false,"int":0,"uint":0,"string":"","duration":"0","list":[]}`,
			want:     values{},
			sources:  sources{"flag": file, "int": file, "uint": file, "string": file, "duration": file, "list": file},
			unseen:   "list",
		},
		"explicit defaults in the file": {
			settings: `{"flag":true,"int":1}`,
			want:     defaults,
			sources:  sources{"flag": file, "int": file},
		},
		"flags override the file": {
			settings: `{"flag":false,"int":3,"uint":4,"string":"x","list":["a","b"],"once":"o"}`,
			args:     []string{"-flag", "-int=1", "-string=", "-list=c", "-once=p"},
			want:     values{Flag: true, Int: 1, Uint: 4, Duration: time.Hour, List: []string{"c"}, Once: "p"},
			sources:  sources{"flag": cli, "int": cli, "uint": file, "string": cli, "list": cli, "once": cli},
		},
		"flag overrides an empty list": {
			settings: `{"list":[]}`,
			args:     []string{"-list=c"},
			want:     values{Flag: true, Int: 1, Uint: 2, String: "default", Duration: time.Hour, List: []string{"c"}},
			sources:  sources{"list": cli},
		},
	} {
		t.Run(name, func(t *testing.T) {
			// The position of -config doesn't change the precedence.
			for _, last := range []bool{false, true} {
				args := tc.args
				if tc.settings != "" {
					config := []string{"--config", writeConfig(t, tc.settings)}
					if last {
						args = slices.Concat(args, config)
					} else {
						args = slices.Concat(config, args)
					}
				}
				fs, got, out := newFlags()
				gotSources, err := serverconfig.Parse(fs, args, server, parseSchema())
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(*got, tc.want) {
					t.Errorf("got %+v, want %+v", *got, tc.want)
				}

				want := sources{}
				for name := range parseSchema() {
					want[name] = serverconfig.Default
				}
				maps.Copy(want, tc.sources)
				if !maps.Equal(gotSources, want) {
					t.Errorf("sources %v, want %v", gotSources, want)
				}

				visited := map[string]bool{}
				fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
				for name, source := range want {
					if set := source != serverconfig.Default && name != tc.unseen; visited[name] != set {
						t.Errorf("visited -%s: %v, want %v", name, visited[name], set)
					}
				}
				if out.Len() > 0 {
					t.Errorf("printed %q", out)
				}
			}
		})
	}
}

// The exact errors show that none of them repeats an argument or a setting.
func TestParseRefuses(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "hunter2")
	const (
		usage   = "invalid command line: "
		unknown = usage + "unknown flag or missing value"
		value   = usage + "invalid or repeated value for -"
		file    = "invalid configuration file: "
	)
	for _, tc := range []struct {
		name, settings string
		args           []string
		is             error
		want           string
	}{
		{"unknown flag", "", []string{"-hunter2"}, serverconfig.ErrUsage, unknown},
		{"bad flag syntax", "", []string{"---hunter2"}, serverconfig.ErrUsage, unknown},
		{"missing value", "", []string{"-int"}, serverconfig.ErrUsage, unknown},
		{"bad integer", "", []string{"-int=hunter2"}, serverconfig.ErrUsage, value + "int"},
		{"bad boolean", "", []string{"-flag=hunter2"}, serverconfig.ErrUsage, value + "flag"},
		{"refused value", "", []string{"-once=a", "-once=hunter2"}, serverconfig.ErrUsage, value + "once"},
		{"argument", "", []string{"hunter2"}, serverconfig.ErrUsage, usage + "unexpected argument"},
		{"argument before the file", "", []string{"-config", missing, "hunter2"}, serverconfig.ErrUsage, usage + "unexpected argument"},
		{"separate boolean", "", []string{"-flag", "false"}, serverconfig.ErrUsage, usage + "unexpected argument"},
		{"help after --", "", []string{"--", "--help"}, serverconfig.ErrUsage, usage + "unexpected argument"},
		{"empty path", "", []string{"-config="}, serverconfig.ErrUsage, value + "config"},
		{"two paths", "", []string{"-config", missing, "-config", missing}, serverconfig.ErrUsage, value + "config"},
		{"missing file", "", []string{"-config", missing}, serverconfig.ErrRead, "cannot read the configuration file"},

		{"config in the file", `{"config":"hunter2"}`, nil, serverconfig.ErrInvalid, file + "unknown setting"},
		{"overridden wrong type", `{"int":"hunter2"}`, []string{"-int=1"}, serverconfig.ErrInvalid, file + "int must be a 64-bit integer"},
		{"setting the flag refuses", `{"once":""}`, nil, serverconfig.ErrInvalid, file + "once has an invalid value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := tc.args
			if tc.settings != "" {
				args = append([]string{"-config", writeConfig(t, tc.settings)}, args...)
			}
			fs, _, out := newFlags()
			got, err := serverconfig.Parse(fs, args, server, parseSchema())
			if !errors.Is(err, tc.is) || err.Error() != tc.want {
				t.Errorf("error %v, want %q", err, tc.want)
			}
			if got != nil {
				t.Errorf("got sources %v with an error", got)
			}
			if out.Len() > 0 {
				t.Errorf("printed %q", out)
			}

			// The caller prints the usage after its own message.
			fs.Usage()
			if !strings.HasPrefix(out.String(), "Usage of test serve:\n") || strings.Contains(out.String(), "hunter2") {
				t.Errorf("usage %q", out)
			}
		})
	}
}

func TestParseHelp(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	for _, help := range []string{"-h", "-help", "--help"} {
		fs, _, out := newFlags()
		_, err := serverconfig.Parse(fs, []string{"-int=3", "-config", missing, help}, server, parseSchema())
		if !errors.Is(err, flag.ErrHelp) {
			t.Errorf("%s: error %v", help, err)
		}
		got := out.String()
		if strings.Count(got, "Usage of test serve:\n") != 1 || !strings.Contains(got, "-config file") ||
			!strings.Contains(got, `(default "default")`) || strings.Contains(got, "panic") {
			t.Errorf("%s: printed %q", help, got)
		}
	}
}

// Only flag.NewFlagSet sets Usage.
func TestParseHelpNilUsage(t *testing.T) {
	for name, heading := range map[string]string{"": "Usage:\n", "test serve": "Usage of test serve:\n"} {
		var fs flag.FlagSet
		var out bytes.Buffer
		fs.Init(name, flag.ContinueOnError)
		fs.SetOutput(&out)
		_, err := serverconfig.Parse(&fs, []string{"-config", "hunter2", "-h"}, server, nil)
		if !errors.Is(err, flag.ErrHelp) {
			t.Errorf("%q: error %v", name, err)
		}
		got := out.String()
		if !strings.HasPrefix(got, heading+"  -config file\n") || strings.Contains(got, "hunter2") {
			t.Errorf("%q: printed %q", name, got)
		}
	}
}
