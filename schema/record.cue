// What the driver `podman` records of a deployment it realized, in the state root (D-PODMAN-7).
//
// params/cue_types_gen.go is generated from this file; params/params_test.go holds the two together.

package schema

import "github.com/opencharly/spec/schema"

// #Record — the record a realization writes: its revision (D-PODMAN-2), whether it is only `admitted`, which it
// is until `activate` makes it the active one (D-PODMAN-7), the longest `stop_timeout` of the
// stack's services where one states it (D-PODMAN-7), and the `isolation` its driver granted, which no method
// of this driver writes while it serves no `grant`.
#Record: {
	revision!:     schema.#Digest
	admitted?:     bool
	stop_timeout?: schema.#Duration
	isolation?:    schema.#IsolationWord
}
