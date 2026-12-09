package input

// IsEdgeTrimmed exposes step 2's edge predicate to the external tests, so the
// fuzz invariant checks a returned value's edges against the trim's own rule
// rather than a copy of it.
var IsEdgeTrimmed = isEdgeTrimmed

// TrimEdgesKeepingBidiPairs exposes Body's pair-keeping trim, so a test can
// check that it never takes a partner in from another paragraph
// (go-common#170): Body's balance check would refuse such a stretch anyway, so
// the trim's own paragraph rule is not visible through Body.
var TrimEdgesKeepingBidiPairs = trimEdgesKeepingBidiPairs
