package main

import "cuelang.org/go/cue"

// cueCapsulePath resolves the `capsule` field for the loader. Lives in
// its own file so we don't drag the cue package into other unrelated
// helpers.
func cueCapsulePath() cue.Path { return cue.ParsePath("capsule") }
