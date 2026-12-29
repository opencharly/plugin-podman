// Package podman serves the driver `podman` of the subsystem `pod` (D-DRV-1): it drives the podman command
// of the account core runs as.
//
// Core calls NewServer in its own process for the copy its binary carries, and cmd/serve starts the
// same server as a process of its own (D-CORE-4, D-PROTO-3).
package podman

import (
	"github.com/opencharly/sdk"
	pb "github.com/opencharly/spec/proto"
)

// NewServer is the plugin's method-table server.
func NewServer() pb.CharlyServer {
	d := newDriver()
	return sdk.NewDriverServer("github.com/opencharly/plugin-podman", word,
		sdk.DriverMethods{Transition: d.transition, Status: d.status, Venue: d.venue, Log: d.log, Copy: d.copy, Console: d.console,
			Admit: d.admit, Realize: d.realize, Activate: d.activate})
}
