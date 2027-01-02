package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/serverconfig"
)

// shown is the output of config show.
type shown struct {
	Settings map[string]map[string]any `json:"settings"`
	Skipped  []string                  `json:"skipped"`
}

func decodeShown(t *testing.T, out string) shown {
	t.Helper()
	var got shown
	if err := json.Unmarshal([]byte(out), &got, json.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("%v in %q", err, out)
	}
	return got
}

// wantShown returns the settings of config show, in which only those in changed
// differ from a default that can be shown.
func wantShown(changed map[string]map[string]any) map[string]map[string]any {
	want := map[string]map[string]any{}
	for name := range settingsSchema {
		want[name] = setting("default", "[redacted]", "[redacted]")
	}
	for _, name := range []string{"profile-assign-handles", "browser-pull-requests", "recover-merges", "api-merges", "browser-merge", "automatic-versions"} {
		want[name] = setting("default", false, false)
	}
	want["trace-percent"] = setting("default", 1.0, 1.0)
	maps.Copy(want, changed)
	return want
}

func setting(source string, def, effective any) map[string]any {
	return map[string]any{"source": source, "default": def, "effective": effective}
}

func TestConfigShow(t *testing.T) {
	const storage = "-storage-url=https://git.example.com"
	hidden := func(source string) map[string]any { return setting(source, "[redacted]", "[redacted]") }

	// The flags in trace set every trace setting, with 100 percent.
	trace, _ := traceCollector(t, false)
	file := map[string]any{"oidc-scopes": "openid,email", "listen": "127.0.0.1:1", "trace-percent": 1}
	full := map[string]map[string]any{"trace-percent": setting("command line", 1.0, 100.0)}
	for name, v := range collaborationArgs(t, "127.0.0.1:1") {
		switch settingsSchema[name] {
		case serverconfig.Bool:
			file[name] = v == "true"
			full[name] = setting("file", false, true)
		case serverconfig.Strings:
			file[name] = []string{v}
			full[name] = hidden("file")
		case serverconfig.Int, serverconfig.Uint:
			file[name] = jsontext.Value(v)
			full[name] = hidden("file")
		case serverconfig.String, serverconfig.Duration:
			file[name] = v
			full[name] = hidden("file")
		default:
			t.Fatalf("%s has no known kind", name)
		}
	}
	full["oidc-scopes"], full["listen"] = hidden("file"), hidden("file")
	for _, name := range []string{"trace-collector", "trace-ca-file", "trace-cert-file", "trace-key-file"} {
		full[name] = hidden("command line")
	}
	full["api-merges"] = setting("command line", false, false)
	full["csrf-key-file"] = hidden("command line")

	for name, tt := range map[string]struct {
		args []string
		want map[string]map[string]any
	}{
		"defaults": {[]string{storage}, map[string]map[string]any{"storage-url": hidden("command line")}},
		"explicit defaults": {
			[]string{settingsFile(t, map[string]any{"storage-url": "https://git.example.com", "recover-merges": false, "clone-url": "", "projected-repository": []string{}}), "-api-merges=false", "-admin-listen="},
			map[string]map[string]any{
				"storage-url":          hidden("file"),
				"recover-merges":       setting("file", false, false),
				"clone-url":            hidden("file"),
				"projected-repository": hidden("file"),
				"api-merges":           setting("command line", false, false),
				"admin-listen":         hidden("command line"),
			},
		},
		"file and flags": {
			slices.Concat([]string{settingsFile(t, file), "-api-merges=false", "-csrf-key-file=" + writeFile(t, keyText(6))}, trace),
			full,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr, checked strings.Builder
			if err := run(t.Context(), append([]string{"config", "show"}, tt.args...), &stdout, &stderr); err != nil || stderr.Len() > 0 {
				t.Fatalf("err %v, stderr %q", err, stderr.String())
			}
			out := stdout.String()
			got := decodeShown(t, out)
			if want := wantShown(tt.want); !reflect.DeepEqual(got.Settings, want) {
				for name := range want {
					if !reflect.DeepEqual(got.Settings[name], want[name]) {
						t.Errorf("%s is %v, want %v", name, got.Settings[name], want[name])
					}
				}
				t.Errorf("got %d settings, want %d", len(got.Settings), len(want))
			}

			if err := run(t.Context(), append([]string{"config", "check"}, tt.args...), &checked, &stderr); err != nil {
				t.Fatal(err)
			}
			if _, list, _ := strings.Cut(checked.String(), ":\n- "); list != strings.Join(got.Skipped, "\n- ")+"\n" {
				t.Errorf("skipped %q, but config check has %q", got.Skipped, list)
			}

			for _, arg := range tt.args {
				if _, v, _ := strings.Cut(arg, "="); len(v) > len("false") && strings.Contains(out, v) {
					t.Errorf("the output shows %q", v)
				}
			}
			for _, value := range []string{"sentinel", "example.com", "127.0.0.1", "8090", "openid", testAccount, keyText(5), keyText(6)} {
				if strings.Contains(out, value) {
					t.Errorf("the output shows %q", value)
				}
			}
		})
	}
}

// The values don't pass the checks of serve, so this calls showSettings itself.
func TestConfigShowValues(t *testing.T) {
	fs := flag.NewFlagSet("", flag.ContinueOnError)
	c := addServeFlags(fs)
	_, sources, err := parseServe(t.Context(), fs, []string{"-trace-percent=0", "-browser-merge"}, c)
	if err != nil {
		t.Fatal(err)
	}
	fs.Int("sentinel", 12345, "")
	sources["sentinel"] = serverconfig.Default

	var out strings.Builder
	if err := showSettings(&out, fs, sources, nil); err != nil {
		t.Fatal(err)
	}
	want := wantShown(map[string]map[string]any{
		"trace-percent": setting("command line", 1.0, 0.0),
		"browser-merge": setting("command line", false, true),
		"sentinel":      setting("default", "[redacted]", "[redacted]"),
	})
	if got := decodeShown(t, out.String()); !reflect.DeepEqual(got.Settings, want) {
		t.Errorf("got %v, want %v", got.Settings, want)
	}
	if !strings.Contains(out.String(), `"skipped": []`) {
		t.Errorf("no empty list of skipped checks in %q", out.String())
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestConfigShowWriteError(t *testing.T) {
	var stderr strings.Builder
	err := run(t.Context(), []string{"config", "show", "-storage-url=https://git.example.com"}, failingWriter{}, &stderr)
	if err == nil || errors.Is(err, errUsage) {
		t.Errorf("err %v, want a write error", err)
	}
}
