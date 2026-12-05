package jed

// memDB builds a fresh in-memory database, wrapping CreateMemory with the infallible-in-memory
// convenience that is deliberately NOT part of the public core API (spec/design/api.md §2.1.1): with
// default options an in-memory create cannot fail, so its always-nil error is unwrapped here. This is the test suite
// being the "caller who wants an infallible in-memory handle" the spec describes — a test helper,
// never public surface.
func memDB() *Database {
	return memDBIn(nil)
}

// memDBIn is memDB over env (nil ⇒ a fresh empty environment).
func memDBIn(env *Environment) *Database {
	db, err := CreateMemory(MemoryOptions{Environment: env})
	if err != nil {
		panic("CreateMemory with default options is infallible: " + err.Error())
	}
	return db
}

// mustSession keeps tests with known-valid options concise. Configuration error
// tests call Database.Session directly.
func mustSession(db *Database, opts SessionOptions) *Session {
	s, err := db.Session(opts)
	if err != nil {
		panic(err)
	}
	return s
}
