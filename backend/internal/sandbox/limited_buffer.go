package sandbox

import (
	"bytes"
	"fmt"
)

const DefaultMaxOutputBytes = 1 << 20 // 1 MiB cap per stream to prevent OOM DoS

// limitedBuffer caps captured stdout/stderr bytes while draining excess output cleanly.
type limitedBuffer struct {
	limit     int
	buf       bytes.Buffer
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	if limit <= 0 {
		limit = DefaultMaxOutputBytes
	}
	return &limitedBuffer{limit: limit}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	if !b.truncated {
		return b.buf.String()
	}
	return b.buf.String() + fmt.Sprintf("\n...[output truncated at %d bytes]", b.limit)
}
