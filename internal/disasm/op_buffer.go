package disasm

import "sync"

// Decoded operations contain only scalars. Reuse their backing arrays across
// functions, without keeping data from a particular executable alive.
const maxPooledOps = 8192

type opBuffer[T any] struct {
	pool sync.Pool
}

// AArch64 has one instruction per four bytes. The same estimate on x86
// avoids most repeated growth when decoding unusually large functions.
func reserveOps[T any](ops []T, code []byte) []T {
	if n := len(code) / 4; n > cap(ops) {
		return make([]T, 0, max(n, 256))
	}
	return ops[:0]
}

func (b *opBuffer[T]) get() *[]T {
	if buf, ok := b.pool.Get().(*[]T); ok {
		return buf
	}
	return new([]T)
}

func (b *opBuffer[T]) put(buf *[]T, ops []T) {
	if cap(ops) <= maxPooledOps && cap(ops) > cap(*buf) {
		*buf = ops[:0]
	}
	b.pool.Put(buf)
}
