package jed

// A producer or join chain owns the arrays it allocated, independent
// of how many block headers borrow them. Bound each set to 64 KiB of
// numbers and eight text header arrays. Byte bodies have separate owners.
type columnBuffers struct {
	lanes    [32]interface{ clear() }
	used     int
	headers  [8]*[typedBatchRows][]byte
	textUsed int
}

// One nonblocking checkout per owner, never per block.
// Bound idle storage across all databases and sessions.
var idleColumnBuffers = make(chan *columnBuffers, 8)

func takeColumnBuffers() *columnBuffers {
	select {
	case p := <-idleColumnBuffers:
		return p
	default:
		return new(columnBuffers)
	}
}

func (p *columnBuffers) reset() {
	for _, lane := range p.lanes[:p.used] {
		lane.clear()
	}
	p.used = 0
	for _, h := range p.headers[:p.textUsed] {
		clear(h[:])
	}
	p.textUsed = 0
}

func (p *columnBuffers) textHeaders() *[typedBatchRows][]byte {
	if p == nil || p.textUsed == len(p.headers) {
		return new([typedBatchRows][]byte)
	}
	i := p.textUsed
	p.textUsed++
	if p.headers[i] == nil {
		p.headers[i] = new([typedBatchRows][]byte)
	}
	return p.headers[i]
}

func (p *columnBuffers) release() {
	p.reset()
	select {
	case idleColumnBuffers <- p:
	default:
	}
}

type columnNumber interface {
	int16 | int32 | int64 | float32 | float64
}

type numericLane[T columnNumber] [typedBatchRows]T

func (v *numericLane[T]) clear() { clear(v[:]) }

func numericColumn[T columnNumber](p *columnBuffers) []T {
	if p == nil || p.used == len(p.lanes) {
		return make([]T, typedBatchRows)
	}
	v, ok := p.lanes[p.used].(*numericLane[T])
	if !ok {
		v = new(numericLane[T])
		p.lanes[p.used] = v
	}
	p.used++
	return v[:]
}
