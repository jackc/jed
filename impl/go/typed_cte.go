package jed

// A producer owns the arrays it allocated, independent of the number
// of block headers that later point at them. Keep at most 64 KiB of
// numeric storage per set. One slot holds only its most recent width.
type ctePayloads struct {
	lanes [32]interface{ clear() }
	used  int
}

// One nonblocking checkout per materialized producer, never per block.
// Bound idle storage across all databases and sessions.
var idleCTEPayloads = make(chan *ctePayloads, 8)

func takeCTEPayloads() *ctePayloads {
	select {
	case p := <-idleCTEPayloads:
		return p
	default:
		return new(ctePayloads)
	}
}

func (p *ctePayloads) reset() {
	for _, lane := range p.lanes[:p.used] {
		lane.clear()
	}
	p.used = 0
}

func (p *ctePayloads) release() {
	p.reset()
	select {
	case idleCTEPayloads <- p:
	default:
	}
}

type cteNumber interface {
	int16 | int32 | int64 | float32 | float64
}

type cteLane[T cteNumber] [typedBatchRows]T

func (v *cteLane[T]) clear() { clear(v[:]) }

func cteColumn[T cteNumber](p *ctePayloads) []T {
	if p == nil || p.used == len(p.lanes) {
		return make([]T, typedBatchRows)
	}
	v, ok := p.lanes[p.used].(*cteLane[T])
	if !ok {
		v = new(cteLane[T])
		p.lanes[p.used] = v
	}
	p.used++
	return v[:]
}
