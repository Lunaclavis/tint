package tint

import "sync"

type buffer []byte

var bufferPool = sync.Pool{
	New: func() any {
		b := make(buffer, 0, 1<<10)
		return (*buffer)(&b)
	},
}

func newBuffer() *buffer {
	return bufferPool.Get().(*buffer)
}

func (b *buffer) release() {
	// To reduce peak allocation, return only smaller buffers to the pool.
	const maxBufferSize int = 16 << 10
	if cap(*b) > maxBufferSize {
		return
	}
	*b = (*b)[:0]
	bufferPool.Put(b)
}

func (b *buffer) write(bytes []byte) (int, error) {
	*b = append(*b, bytes...)
	return len(bytes), nil
}

func (b *buffer) writeByte(char byte) error {
	*b = append(*b, char)
	return nil
}

func (b *buffer) writeString(str string) (int, error) {
	*b = append(*b, str...)
	return len(str), nil
}
