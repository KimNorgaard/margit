// Package failpoint marks steps at which a crash test stops the process to
// kill it. Builds without the e2e tag can't stop. See
// docs/adr/0059-crash-failpoints.md.
package failpoint

// Hit blocks forever when a crash test armed the point name, and returns
// otherwise. An empty name is no point.
func Hit(name string) {
	if enabled {
		hold(name)
	}
}
