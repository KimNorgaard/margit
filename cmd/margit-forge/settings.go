package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"syscall"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/serverconfig"
	"github.com/KimNorgaard/margit/internal/tracing"
)

// settingsSchema has the kind of every serve flag in a configuration file
// (docs/adr/0142-server-configuration-files.md).
var settingsSchema = map[string]serverconfig.Kind{
	"listen":                   serverconfig.String,
	"admin-listen":             serverconfig.String,
	"storage-url":              serverconfig.String,
	"clone-url":                serverconfig.String,
	"ssh-login-storage-url":    serverconfig.String,
	"public-url":               serverconfig.String,
	"oidc-scopes":              serverconfig.String,
	"oidc-algorithms":          serverconfig.String,
	oidcIssuerFlag:             serverconfig.String,
	"oidc-client-id":           serverconfig.String,
	"oidc-client-secret-file":  serverconfig.String,
	"session-secret-file":      serverconfig.String,
	"login-key-file":           serverconfig.String,
	"csrf-key-file":            serverconfig.String,
	"database-dsn-file":        serverconfig.String,
	"profile-assign-handles":   serverconfig.Bool,
	"profile-handle-claim":     serverconfig.String,
	"profile-handle-format":    serverconfig.String,
	"profile-reserved-handles": serverconfig.String,
	"reviewer-secret-file":     serverconfig.String,
	"forge-credential-file":    serverconfig.String,
	"browser-pull-requests":    serverconfig.Bool,
	"recover-merges":           serverconfig.Bool,
	"api-merges":               serverconfig.Bool,
	"browser-merge":            serverconfig.Bool,
	"automatic-versions":       serverconfig.Bool,
	"storage-public-url":       serverconfig.String,
	"trace-collector":          serverconfig.String,
	"trace-ca-file":            serverconfig.String,
	"trace-cert-file":          serverconfig.String,
	"trace-key-file":           serverconfig.String,
	"trace-percent":            serverconfig.Int,
	"projected-repository":     serverconfig.Strings,
}

// serveConfig holds the values of the serve flags.
type serveConfig struct {
	listen, adminListen string
	urls                *storageURLs
	auth                authConfig
	profiles            profileConfig
	pulls               pullConfig
	tracing             *tracing.Config
	projected           []string
}

func addServeFlags(fs *flag.FlagSet) *serveConfig {
	var c serveConfig
	fs.StringVar(&c.listen, "listen", ":8090", "HTTP listen `address`")
	fs.StringVar(&c.adminListen, "admin-listen", "", "HTTP listen `address` for Prometheus metrics, without authentication, so keep it off the ingress; the default is none")
	c.urls = addStorageFlags(fs)
	addAuthFlags(fs, &c.auth)
	addProfileFlags(fs, &c.profiles)
	addPullFlags(fs, &c.pulls)
	c.tracing = addTraceFlags(fs)
	fs.Func("projected-repository", "repository `ID` enrolled in WAL projection, repeat for each repository on every forge pod", func(id string) error {
		c.projected = append(c.projected, id)
		return nil
	})
	return &c
}

// parseServe sets the flags of c from args and the configuration file. The
// returned context holds the enrolled repositories, and the map has the source of
// every setting.
func parseServe(ctx context.Context, fs *flag.FlagSet, args []string, c *serveConfig) (context.Context, map[string]serverconfig.Source, error) {
	sources, err := serverconfig.Parse(fs, args, "margit-forge", settingsSchema)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return nil, nil, errUsage
	case errors.Is(err, serverconfig.ErrRead):
		return nil, nil, err
	case err != nil:
		_, _ = fmt.Fprintln(fs.Output(), err)
		fs.Usage()
		return nil, nil, errUsage
	}
	ctx, err = collabdb.WithEnrollment(ctx, c.projected)
	if err != nil {
		_, _ = fmt.Fprintln(fs.Output(), "-projected-repository needs distinct canonical ULIDs")
		return nil, nil, errUsage
	}
	return ctx, sources, nil
}

// settingError is a failure of the setting name. Its text leaves out the cause,
// which can quote the setting's value.
type settingError struct {
	name, reason string
	cause        error
}

func (e *settingError) Error() string { return "-" + e.name + ": " + e.reason }

func (e *settingError) Unwrap() error { return e.cause }

// fileError returns the error for a file of the setting name that can't be read.
func fileError(name string, err error) error {
	reason := "can't read the file"
	switch {
	case errors.Is(err, fs.ErrNotExist):
		reason = "no such file"
	case errors.Is(err, fs.ErrPermission):
		reason = "permission denied"
	}
	return &settingError{name, reason, err}
}

func listenError(name string, err error) error {
	reason := "can't listen on the address"
	if errors.Is(err, syscall.EADDRINUSE) {
		reason = "the address is already in use"
	}
	return &settingError{name, reason, err}
}
