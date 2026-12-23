//go:build e2e

package failpoint

import "os"

const enabled = true

// hold blocks when name is in MARGIT_FAILPOINT, after it created the file that
// MARGIT_FAILPOINT_HELD names. It returns when it can't create the file, so a
// test arms the point in a running process by creating the file's directory.
func hold(name string) {
	if name == "" || os.Getenv("MARGIT_FAILPOINT") != name {
		return
	}
	if err := os.WriteFile(os.Getenv("MARGIT_FAILPOINT_HELD"), nil, 0o600); /* #nosec G703 -- Only e2e builds hold this file, and the test that starts the process sets the path. */ err != nil {
		return
	}
	select {}
}
