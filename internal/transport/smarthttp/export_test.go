package smarthttp

// SetMaxPush lowers the push body limit until the returned function runs.
func SetMaxPush(n int64) (restore func()) {
	old := maxPush
	maxPush = n
	return func() { maxPush = old }
}
