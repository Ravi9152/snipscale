package base62

import (
	"errors"
	"testing"
)

func TestEncodeDecodeRoundTripAndBijection(t *testing.T) {
	codec := NewCodec(0xDEADBEEFCAFEBABE)

	const count = 100_000
	seen := make(map[string]uint64, count)
	for id := uint64(0); id < count; id++ {
		code, err := codec.EncodeID(id)
		if err != nil {
			t.Fatalf("EncodeID(%d) error: %v", id, err)
		}
		if len(code) != CodeLength {
			t.Fatalf("EncodeID(%d) = %q, want length %d", id, code, CodeLength)
		}
		if prev, exists := seen[code]; exists {
			t.Fatalf("COLLISION detected! id=%d and id=%d both produced %q", prev, id, code)
		}
		seen[code] = id

		decoded, err := codec.DecodeID(code)
		if err != nil {
			t.Fatalf("DecodeID(%q) error: %v", code, err)
		}
		if decoded != id {
			t.Fatalf("round-trip mismatch: id=%d -> %q -> %d", id, code, decoded)
		}
	}
}

func TestBoundaryIDs(t *testing.T) {
	codec := NewCodec(0x123456789ABCDEF0)

	for _, id := range []uint64{0, 1, 100001, 1<<20 - 1, 1 << 20, MaxID - 1, MaxID} {
		code, err := codec.EncodeID(id)
		if err != nil {
			t.Fatalf("EncodeID(%d) unexpected error: %v", id, err)
		}
		got, err := codec.DecodeID(code)
		if err != nil || got != id {
			t.Fatalf("boundary round-trip failed for %d: got=%d err=%v", id, got, err)
		}
	}

	if _, err := codec.EncodeID(MaxID + 1); !errors.Is(err, ErrIDOutOfRange) {
		t.Fatalf("expected ErrIDOutOfRange for MaxID+1, got %v", err)
	}
}

func TestNonSequentialOutput(t *testing.T) {
	codec := NewCodec(0x9E3779B97F4A7C15)
	c1, _ := codec.EncodeID(100001)
	c2, _ := codec.EncodeID(100002)
	c3, _ := codec.EncodeID(100003)
	if c1 == c2 || c2 == c3 {
		t.Fatalf("expected unique codes: %s %s %s", c1, c2, c3)
	}
	// Verify prefix isn't trivially shared like naive sequential Base62.
	if c1[:4] == c2[:4] && c2[:4] == c3[:4] {
		t.Fatalf("sequential IDs appear clustered: %s %s %s", c1, c2, c3)
	}
}

func TestValidateCustomAlias(t *testing.T) {
	valid := []string{"redis-gh", "go_docs", "Launch2027", "abc"}
	for _, a := range valid {
		if err := ValidateCustomAlias(a); err != nil {
			t.Errorf("expected alias %q valid, got %v", a, err)
		}
	}

	invalid := []string{"ab", "api", "metrics", "healthz", "-bad", "bad-", "has space", "foo.bar", "a@b"}
	for _, a := range invalid {
		if err := ValidateCustomAlias(a); err == nil {
			t.Errorf("expected alias %q invalid, got nil", a)
		}
	}
}

func BenchmarkEncodeID(b *testing.B) {
	codec := NewCodec(0x9E3779B97F4A7C15)
	for i := 0; i < b.N; i++ {
		_, _ = codec.EncodeID(uint64(i) & MaxID)
	}
}
