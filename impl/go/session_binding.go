package jed

import "sync"

// SessionKey associates a host value of type T with a session. Create a key once and
// share it between the helper that binds the value and the kernels that use it. Copies
// of a key identify the same value. The zero key is invalid.
type SessionKey[T any] struct {
	slot *sessionSlot[T]
}

// A slot's address gives the key its identity. The function field ensures the slot
// has nonzero size even for a key without an initializer.
type sessionSlot[T any] struct {
	init func() T
}

// NewSessionKey returns a fresh key that is absent until bound in [SessionOptions].
func NewSessionKey[T any]() SessionKey[T] {
	return SessionKey[T]{slot: &sessionSlot[T]{}}
}

// NewSessionKeyWithInitializer returns a fresh key whose first read in each session
// calls initialize unless the host supplied a binding. The initializer must return a
// value without reentering jed. A nil initializer behaves like [NewSessionKey].
func NewSessionKeyWithInitializer[T any](initialize func() T) SessionKey[T] {
	return SessionKey[T]{slot: &sessionSlot[T]{init: initialize}}
}

// SessionBinding is a value supplied to a session by [SessionKey.Bind].
type SessionBinding struct {
	slot  any // *sessionSlot[T]
	value any // *T, including when T is an interface holding nil
}

// Bind associates value with the key for use in [SessionOptions]. Values are copied
// by assignment. Reusing a binding shares any referenced objects across sessions.
func (k SessionKey[T]) Bind(value T) SessionBinding {
	if k.slot == nil {
		return SessionBinding{}
	}
	return SessionBinding{slot: k.slot, value: &value}
}

// A cursor may outlive its session. Keep the table and the lock for first reads
// together so cursors and their session always see the same initialized values.
type sessionBindings struct {
	mu     sync.Mutex
	values map[any]any
}

func newSessionBindings(bindings []SessionBinding) (*sessionBindings, error) {
	b := &sessionBindings{}
	if len(bindings) != 0 {
		b.values = make(map[any]any, len(bindings))
	}
	for _, binding := range bindings {
		if binding.slot == nil {
			return nil, newError(InvalidParameterValue, "invalid session binding")
		}
		if _, ok := b.values[binding.slot]; ok {
			return nil, newError(InvalidParameterValue, "duplicate session binding")
		}
		b.values[binding.slot] = binding.value
	}
	return b, nil
}

// Get returns the executing session's value and whether it is present, initializing
// it once if the key has an initializer. Bindings survive rollback. A STABLE kernel
// must keep results independent of mutable state. Observable changes require VOLATILE.
// An IMMUTABLE kernel fails with 38004, a prepare hook or type input with 0A000.
func (k SessionKey[T]) Get(ctx *HostContext) (T, bool, error) {
	var zero T
	if err := ctx.checkSessionBinding(); err != nil {
		return zero, false, err
	}
	if k.slot == nil {
		return zero, false, ctx.fail(newError(InvalidParameterValue, "invalid session key"))
	}
	b := ctx.db.session.bindings
	b.mu.Lock()
	defer b.mu.Unlock()
	if p, ok := b.values[k.slot]; ok {
		return *p.(*T), true, nil
	}
	if k.slot.init == nil {
		return zero, false, nil
	}
	if ctx.speculative {
		return zero, false, ctx.abandon()
	}
	value := k.slot.init()
	if b.values == nil {
		b.values = make(map[any]any)
	}
	b.values[k.slot] = &value
	return value, true, nil
}

func (c *HostContext) checkSessionBinding() error {
	if c.prep != nil {
		return c.fail(c.notInPrepare("read session bindings"))
	}
	if c.input != nil {
		return c.fail(newError(FeatureNotSupported, c.who()+" cannot read session bindings"))
	}
	if err := c.needs(hostReadsStable, "session bindings"); err != nil {
		return err
	}
	if c.db == nil || c.db.session.bindings == nil {
		return c.fail(newError(FeatureNotSupported, c.who()+" cannot read session bindings"))
	}
	return nil
}
