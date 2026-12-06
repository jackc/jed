package jed

// Test-only hooks for the external jed_test package, whose tests may import packages that import
// jed (the inet host-type extension) — an import cycle for package jed's own tests.

// NewInMemoryWithPageSizeForTest is newInMemoryWithPageSize.
var NewInMemoryWithPageSizeForTest = newInMemoryWithPageSize

// ToImageForTest serializes db's committed state to a from-scratch image (toImage).
func ToImageForTest(db *Database, pageSize uint32, txid uint64) ([]byte, error) {
	return db.toImage(pageSize, txid)
}
