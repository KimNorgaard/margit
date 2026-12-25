package push

import "github.com/KimNorgaard/margit/internal/wal"

// IntroducedCommits is introducedCommits, for tests that need the cache and the
// WAL.
var IntroducedCommits = introducedCommits

// IntroducedCommit is what IntroducedCommits returns.
type IntroducedCommit = wal.IntroducedCommit
