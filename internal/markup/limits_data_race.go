//go:build linux && race

package markup

// The memory that the race detector reserves is already over the limit.
const maxData = 1 << 40
