package gc

// WithReviewBatch sets how many candidates g holds at a time, and returns g.
func (g *GC) WithReviewBatch(n int) *GC {
	g.reviewBatch = n
	return g
}

// WithFirstRange makes each pass over review nodes start at range i, and
// returns g.
func (g *GC) WithFirstRange(i int) *GC {
	g.firstRange = func(int) int { return i }
	return g
}
