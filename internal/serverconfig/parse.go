package serverconfig

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
)

// ErrUsage means the command line is invalid.
var ErrUsage = errors.New("invalid command line")

// Source is where the value of a setting comes from.
type Source string

// The sources of settings, from the lowest precedence to the highest.
const (
	Default     Source = "default"
	File        Source = "file"
	CommandLine Source = "command line"
)

const configFlag = "config"

// Parse adds -config to fs, parses args and sets the flags that only the
// configuration file of server has. It returns the source of every setting in
// the schema, whose names must be flags of fs.
//
// Afterwards fs.Visit visits the flags from both sources, also those set to
// their default. It can't visit an empty list from the file, which only the
// returned sources show.
//
// For -h and -help, Parse prints the usage and returns flag.ErrHelp. It prints
// nothing for other errors, which are ErrUsage, ErrRead or ErrInvalid and hold
// only fixed text and names of known flags. After an error, fs can be partly set.
//
// The error handling of fs must be flag.ContinueOnError.
func Parse(fs *flag.FlagSet, args []string, server string, schema map[string]Kind) (map[string]Source, error) {
	var path string
	fs.Func(configFlag, "JSON `file` with settings, which flags on the command line override", func(s string) error {
		if s == "" || path != "" {
			return errors.New("specify one nonempty path")
		}
		path = s
		return nil
	})
	if err := parseArgs(fs, args); err != nil {
		return nil, err
	}

	sources := make(map[string]Source, len(schema))
	for name := range schema {
		sources[name] = Default
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name != configFlag {
			sources[f.Name] = CommandLine
		}
	})
	if path == "" {
		return sources, nil
	}

	settings, err := Load(path, server, schema)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(settings)) {
		// Some flags append or refuse a second value, so an overridden setting
		// must never reach its flag.
		if sources[name] == CommandLine {
			continue
		}
		for _, arg := range settings[name] {
			if fs.Set(name, arg) != nil {
				return nil, invalid(name + " has an invalid value")
			}
		}
		sources[name] = File
	}
	return sources, nil
}

// parseArgs is fs.Parse with errors that don't repeat args.
func parseArgs(fs *flag.FlagSet, args []string) error {
	// fs.Parse prints its errors, which quote the arguments.
	out, usage := fs.Output(), fs.Usage
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}

	// Its errors name the flag only in their text, so the values record it.
	var refused string
	fs.VisitAll(func(f *flag.Flag) { f.Value = &recorder{f.Value, f.Name, &refused} })
	err := fs.Parse(args)
	fs.VisitAll(func(f *flag.Flag) {
		if r, ok := f.Value.(*recorder); ok {
			f.Value = r.Value
		}
	})
	fs.SetOutput(out)
	fs.Usage = usage

	switch {
	case errors.Is(err, flag.ErrHelp):
		printUsage(fs)
		return flag.ErrHelp
	case refused != "":
		return fmt.Errorf("%w: invalid or repeated value for -%s", ErrUsage, refused)
	case err != nil:
		return fmt.Errorf("%w: unknown flag or missing value", ErrUsage)
	case fs.NArg() > 0:
		return fmt.Errorf("%w: unexpected argument", ErrUsage)
	}
	return nil
}

// printUsage calls fs.Usage. If that is nil, as in a zero FlagSet, it prints the
// default usage of package flag, which doesn't export it.
func printUsage(fs *flag.FlagSet) {
	if fs.Usage != nil {
		fs.Usage()
		return
	}
	if fs.Name() == "" {
		_, _ = fmt.Fprintln(fs.Output(), "Usage:")
	} else {
		_, _ = fmt.Fprintf(fs.Output(), "Usage of %s:\n", fs.Name())
	}
	fs.PrintDefaults()
}

// recorder stores the name of its flag in refused when the flag refuses a value.
type recorder struct {
	flag.Value
	name    string
	refused *string
}

func (r *recorder) Set(s string) error {
	err := r.Value.Set(s)
	if err != nil {
		*r.refused = r.name
	}
	return err
}

// IsBoolFlag lets a boolean flag stand without a value.
func (r *recorder) IsBoolFlag() bool {
	b, ok := r.Value.(interface{ IsBoolFlag() bool })
	return ok && b.IsBoolFlag()
}
