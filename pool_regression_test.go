package ddio

import "testing"

func TestMemoryPoolIndependentBuffers(t *testing.T) {
	pool := NewBufferPool(12, 10)
	read, ok := pool.AllocBuffer(1)
	if !ok {
		t.Fatal("failed to allocate read buffer")
	}
	read = append(read, "request"...)
	write, ok := pool.AllocBuffer(1)
	if !ok {
		t.Fatal("failed to allocate write buffer")
	}
	write = append(write, "reply!!"...)
	if string(read) != "request" {
		t.Fatalf("writing %q changed the live read buffer to %q", write, read)
	}
}

func TestMemoryPoolReusesFirstBlock(t *testing.T) {
	pool := NewBufferPool(12, 6)
	var first []byte
	for i := 0; i < 64; i++ {
		buf, ok := pool.AllocBuffer(1)
		if !ok {
			t.Fatalf("only allocated %d of 64 blocks", i)
		}
		if i == 0 {
			first = buf
		}
	}
	pool.FreeBuffer(&first)
	if _, ok := pool.AllocBuffer(1); !ok {
		t.Fatal("could not reuse the first block while all other blocks were busy")
	}
}

func TestMemoryPoolRecoversFullCapacity(t *testing.T) {
	pool := NewBufferPool(12, 6)
	var blocks [64][]byte
	for round := 1; round <= 2; round++ {
		for i := range blocks {
			buf, ok := pool.AllocBuffer(1)
			if !ok {
				t.Fatalf("round %d: only allocated %d of %d blocks", round, i, len(blocks))
			}
			blocks[i] = buf
		}
		if _, ok := pool.AllocBuffer(1); ok {
			t.Fatalf("round %d: allocation succeeded on full pool", round)
		}
		for i := range blocks {
			pool.FreeBuffer(&blocks[i])
		}
	}
}
