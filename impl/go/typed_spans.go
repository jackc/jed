package jed

// Most columns share only one or two buffers per block. A reference
// holds the offset and a four-bit buffer index above a twelve-bit size.
// Zero size is NULL, one is present empty text.
type textSpan struct {
	offset uint16
	tag    uint16
}

func (r textSpan) size() int  { return int(r.tag & 0xfff) }
func (r textSpan) chunk() int { return int(r.tag >> 12) }

type textSpans struct {
	chunks  [16][]byte
	n       int
	payload int64 // sum of all appended lengths, including repeated spans
	refs    [typedBatchRows]textSpan
}

func (s *textSpans) at(i int) []byte {
	ref := s.refs[i]
	if ref.tag == 0 {
		return nil
	}
	start := int(ref.offset)
	end := start + ref.size() - 1
	return s.chunks[ref.chunk()][start:end:end]
}

func (c *batchColumn) textAt(i int) []byte {
	if c.text != nil {
		return c.text[i]
	}
	if c.spans == nil {
		return nil
	}
	return c.spans.at(i)
}

// Retained columns append in row order. Switch just this column to
// ordinary headers when a large value or a scattered gather needs them.
func (c *batchColumn) plainText(at int) *[typedBatchRows][]byte {
	if c.text == nil {
		c.text = new([typedBatchRows][]byte)
		if s := c.spans; s != nil {
			for i := range at {
				c.text[i] = s.at(i)
			}
			c.spans = nil
		}
	}
	return c.text
}

// A chunk may also be used by other columns. Only its initialized,
// capacity-limited spans are ever exposed to readers.
func (c *batchColumn) addSpan(at int, chunk []byte, start, n int) {
	if c.spans == nil {
		c.spans = new(textSpans)
		// Empty text always names the zero-length prefix of buffer zero.
		// Keep it non-nil even if the entire column is empty.
		c.spans.chunks[0] = []byte{}
	}
	s := c.spans
	if n == 0 {
		s.refs[at] = textSpan{tag: 1}
		return
	}
	if s.n == 0 || &s.chunks[s.n-1][0] != &chunk[0] {
		if s.n == len(s.chunks) {
			end := start + n
			c.plainText(at)[at] = chunk[start:end:end]
			return
		}
		s.chunks[s.n] = chunk
		s.n++
	}
	s.refs[at] = textSpan{uint16(start), uint16((s.n-1)<<12 | (n + 1))}
	s.payload += int64(n)
}

// A relation shares the unused suffix across columns and blocks.
type retainedText struct {
	chunk []byte
}

func (t *retainedText) store(c *batchColumn, at int, src []byte) {
	if src == nil {
		c.nulls[at/8] |= 0x80 >> (at % 8)
		return
	}
	n := len(src)
	if n > maxBufferedText {
		dst := make([]byte, n)
		copy(dst, src)
		c.plainText(at)[at] = dst
		return
	}
	if cap(t.chunk)-len(t.chunk) < n {
		size := 4096
		if t.chunk == nil {
			size = max(n, typedBatchRows)
		} else if n >= 256 {
			// At this width a full column can exhaust sixteen 4 KiB
			// buffers. Larger chunks keep dense wide columns compact.
			size = 32 << 10
		} else if cap(t.chunk) >= 4096 {
			size = min(2*cap(t.chunk), 32<<10)
		}
		t.chunk = make([]byte, 0, size)
	}
	start := len(t.chunk)
	t.chunk = append(t.chunk, src...)
	if c.text == nil {
		c.addSpan(at, t.chunk[:cap(t.chunk)], start, n)
	} else if n == 0 {
		c.text[at] = []byte{}
	} else {
		c.text[at] = t.chunk[start:len(t.chunk):len(t.chunk)]
	}
}

func (c *batchColumn) borrowText(at int, src *batchColumn, i int) {
	if s := src.spans; c.text == nil && s != nil {
		ref := s.refs[i]
		chunk := s.chunks[ref.chunk()]
		c.addSpan(at, chunk, int(ref.offset), ref.size()-1)
		return
	}
	c.plainText(at)[at] = src.textAt(i)
}
