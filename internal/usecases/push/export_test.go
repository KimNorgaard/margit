package push

import "github.com/KimNorgaard/margit/internal/wal"

// IntroducedCommits is introducedCommits, for tests that need the cache and the
// WAL.
var IntroducedCommits = introducedCommits

// Review is what Commit passes to the WAL.
var Review = review

// IntroducedCommit is what IntroducedCommits returns.
type IntroducedCommit = wal.IntroducedCommit
