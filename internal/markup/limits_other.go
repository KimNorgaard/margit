//go:build !linux

package markup

// limitProcess does nothing, because margit supports only Linux in production.
func limitProcess() error { return nil }
