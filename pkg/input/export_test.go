package input

// IsEdgeTrimmed exposes step 2's edge predicate to the external tests, so the
// fuzz invariant checks a returned value's edges against the trim's own rule
// rather than a copy of it.
var IsEdgeTrimmed = isEdgeTrimmed
