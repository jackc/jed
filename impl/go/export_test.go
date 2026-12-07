package jed

// Test-only hooks for the external jed_test package, whose tests may import packages that import
// jed (the inet host-type extension) — an import cycle for package jed's own tests.

// NewInMemoryWithPageSizeForTest is newInMemoryWithPageSize.
var NewInMemoryWithPageSizeForTest = newInMemoryWithPageSize

// ToImageForTest serializes db's committed state to a from-scratch image (toImage).
func ToImageForTest(db *Database, pageSize uint32, txid uint64) ([]byte, error) {
	return db.toImage(pageSize, txid)
}

// simHostTypes registers the simulation's host types (the inet and layouts extensions, the
// `host_inet` and `host_layouts` knobs — simulation-testing.md) on every simulated opening's
// environment. Set by sim_hosttypes_test.go in jed_test, since package jed cannot import them.
var simHostTypes func(*EnvironmentBuilder) error

// SetSimHostTypesForTest installs simHostTypes.
func SetSimHostTypesForTest(register func(*EnvironmentBuilder) error) { simHostTypes = register }
