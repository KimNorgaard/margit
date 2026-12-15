//go:build !e2e

package failpoint

const enabled = false

func hold(string) {}
