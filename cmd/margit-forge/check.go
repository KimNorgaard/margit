package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"strconv"
	"strings"

	"github.com/KimNorgaard/margit/internal/serverconfig"
	"github.com/KimNorgaard/margit/internal/tracing"
)

// configCommand runs the offline commands on the settings of serve
// (docs/adr/0142-server-configuration-files.md).
func configCommand(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "check" && args[0] != "show" {
		_, _ = fmt.Fprintln(stderr, "usage: margit-forge config check|show [flags]")
		return errUsage
	}
	flags := flag.NewFlagSet("margit-forge config "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	sources, skipped, err := checkConfig(ctx, flags, args[1:])
	if err != nil {
		return err
	}
	if args[0] == "show" {
		return showSettings(stdout, flags, sources, skipped)
	}
	_, err = fmt.Fprintf(stdout, "static checks passed\n\nnot checked, so the forge may still fail to start or to serve:\n- %s\n",
		strings.Join(skipped, "\n- "))
	return err
}

// checkConfig adds the flags of serve to flags, sets them from args and makes the
// static checks. It returns the source of every setting and the skipped checks.
//
// The error is errUsage for invalid settings, after printing the reason, and
// another one only for failed reads.
func checkConfig(ctx context.Context, flags *flag.FlagSet, args []string) (map[string]serverconfig.Source, []string, error) {
	c := addServeFlags(flags)
	_, sources, err := parseServe(ctx, flags, args, c)
	if err != nil {
		return nil, nil, err
	}
	signIn, clone, err := checkFlags(flags, &c.auth, c.profiles, &c.pulls, c.urls)
	if err != nil {
		return nil, nil, err
	}

	err = checkLocal(flags, c, signIn)
	var unreadable *fs.PathError
	var dsn *dsnError
	switch {
	case errors.As(err, &unreadable), errors.As(err, &dsn) && dsn.unreadable, errors.Is(err, tracing.ErrRead):
		return nil, nil, err
	case err != nil:
		_, _ = fmt.Fprintln(flags.Output(), err)
		return nil, nil, errUsage
	}
	return sources, skippedChecks(c, signIn, clone), nil
}

// checkLocal makes the checks of serve that follow checkFlags, in the same order,
// up to the first use of the network.
func checkLocal(flags *flag.FlagSet, c *serveConfig, signIn bool) error {
	if err := checkTracing(flags, *c.tracing); err != nil {
		return err
	}

	_, database, err := readProfiles(c.profiles)
	if err != nil {
		return err
	}
	var databasePassword string
	if database != nil {
		databasePassword = database.Password
	}

	if signIn {
		secrets, err := c.auth.readSecrets()
		if err != nil {
			return err
		}
		if _, _, err := c.pulls.read(secrets, databasePassword); err != nil {
			return err
		}
		if err := checkHTTPS("issuer", c.auth.issuer); err != nil {
			return &settingError{"oidc-issuer", "must be an https URL", err}
		}
	}

	if c.adminListen != "" {
		if err := checkListen("admin-listen", c.adminListen); err != nil {
			return err
		}
	}
	return checkListen("listen", c.listen)
}

// checkTracing makes the checks of startTracing without starting the export worker.
func checkTracing(flags *flag.FlagSet, cfg tracing.Config) error {
	enabled, err := tracingEnabled(flags, cfg)
	if err != nil || !enabled {
		return err
	}
	return tracing.Validate(cfg)
}

// checkListen checks the form of a listen address. Host and service names need a
// lookup, so only serve checks them.
func checkListen(name, addr string) error {
	// Package net reads an empty address as any free port.
	if addr == "" {
		return nil
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return &settingError{name, "must be [host]:port", err}
	}
	n, err := strconv.Atoi(port)
	if errors.Is(err, strconv.ErrRange) || n < 0 || n > 65535 {
		return &settingError{name, "the port must be from 0 to 65535", err}
	}
	return nil
}

// skippedChecks names what only a running deployment can show, for the features
// that are on. It holds no values of settings.
func skippedChecks(c *serveConfig, signIn bool, clone string) []string {
	skipped := []string{
		"listeners: that -listen and, if set, -admin-listen resolve and can be bound",
		"storage: that -storage-url is reachable, has a trusted certificate and serves the routes that the settings need",
	}
	add := func(on bool, text string) {
		if on {
			skipped = append(skipped, text)
		}
	}
	p := c.pulls
	add(clone != "" || p.storagePublicURL != "" || c.urls.sshLogin != "",
		"links: that the public storage URLs reach storage and serve the linked pages")
	add(signIn, "sign-in: OIDC discovery, the client and its secret, and that storage has the same issuer and session secret")
	add(signIn, "sign-in keys: that every forge pod has the same login key and the same CSRF key")
	add(c.tracing.Collector != "", "tracing: that the collector is reachable and accepts the client certificate, and that the certificates are within their lifetime")

	database := c.profiles.dsnFile != ""
	add(database, "PostgreSQL: the connection, the credentials and the schema version, which margit-forge database check shows")
	add(database, "PostgreSQL grants: that the serving role can use profiles and every other feature that is on")
	add(p.reviewerSecretFile != "", "pull requests: that storage has the same reviewer secret")
	add(p.forgeCredentialFile != "", "registration: that storage accepts the forge credential for the repositories")
	add(p.forgeCredentialFile != "", "review: that it is enabled in each repository that registers pull requests, and that every storage pod has the marker it was enabled with")
	add(p.automaticVersions, "automatic versions: the automatic_versions permission in storage and the PostgreSQL grants for polling")
	add(p.recoverMerges, "merge recovery: the PostgreSQL grants to recover merges, and that every forge pod has -recover-merges")
	add(p.apiMerges || p.browserMerge, "merges: the PostgreSQL grants to merge, which recovery alone doesn't need, and that every storage pod enforces required checks")
	add(p.browserMerge, "browser merges: that every storage pod has them turned on")

	// Pull requests check the enrollment of every repository, also if the list is empty.
	add(len(c.projected) > 0 || p.reviewerSecretFile != "",
		"projection: that the control rows in PostgreSQL match the enrolled repositories, even if there are none, and that every forge pod enrolls the same ones")
	return skipped
}
