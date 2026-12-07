package jed_test

import (
	jed "github.com/jackc/jed/impl/go"
	"github.com/jackc/jed/impl/go/hostext/inet"
	"github.com/jackc/jed/impl/go/hostext/layouts"
)

// Every simulated opening registers the inet and layouts extensions, so a trace generated with the
// `host_inet` knob can use inet / cidr columns and one generated with the `host_layouts` knob icase /
// bounded(n) / step64(n) columns (simulation-testing.md, host-types.md §11, §11.1).
func init() {
	jed.SetSimHostTypesForTest(func(b *jed.EnvironmentBuilder) error {
		if err := inet.Register(b); err != nil {
			return err
		}
		return layouts.Register(b)
	})
}
