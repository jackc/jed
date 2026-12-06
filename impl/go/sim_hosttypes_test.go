package jed_test

import (
	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/inet"
)

// Every simulated opening registers the inet extension, so a trace generated with the `host_inet`
// knob can use inet / cidr columns (simulation-testing.md, host-types.md §11).
func init() { jed.SetSimHostTypesForTest(inet.Register) }
