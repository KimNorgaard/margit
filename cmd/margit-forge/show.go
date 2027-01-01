package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"flag"
	"fmt"
	"io"

	"github.com/KimNorgaard/margit/internal/serverconfig"
)

// shownSettings has the settings whose values config show can print. They must be
// booleans or integers that reveal no secret, path, URL or address.
var shownSettings = map[string]bool{
	"profile-assign-handles": true,
	"browser-pull-requests":  true,
	"recover-merges":         true,
	"api-merges":             true,
	"browser-merge":          true,
	"automatic-versions":     true,
	"trace-percent":          true,
}

type shownSetting struct {
	Source    serverconfig.Source `json:"source"`
	Default   jsontext.Value      `json:"default"`
	Effective jsontext.Value      `json:"effective"`
}

// showSettings prints the settings in sources, with their values from flags, and
// the skipped checks as one JSON object.
func showSettings(w io.Writer, flags *flag.FlagSet, sources map[string]serverconfig.Source, skipped []string) error {
	settings := make(map[string]shownSetting, len(sources))
	for name, source := range sources {
		redacted := jsontext.Value(`"[redacted]"`)
		s := shownSetting{source, redacted, redacted}
		if shownSettings[name] {
			// The text of a boolean or integer flag is also its JSON form.
			f := flags.Lookup(name)
			s.Default, s.Effective = jsontext.Value(f.DefValue), jsontext.Value(f.Value.String())
		}
		settings[name] = s
	}
	b, err := json.Marshal(struct {
		Settings map[string]shownSetting `json:"settings"`
		Skipped  []string                `json:"skipped"`
	}{settings, skipped}, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", b)
	return err
}
