package base62

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Alphabet uses URL-safe, case-sensitive Base62 characters (62 symbols).
const Alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

// DomainBits defines a 40-bit integer space: [0, 2^40) = 1,099,511,627,776 unique IDs.
// Because 62^7 = 3,521,614,606,208 > 2^40, every permuted ID maps losslessly to a
// fixed-width 7-character Base62 code with mathematically ZERO collisions.
const (
	DomainBits = 40
	HalfBits   = DomainBits / 2
	HalfMask   = (uint64(1) << HalfBits) - 1
	MaxID      = (uint64(1) << DomainBits) - 1
	CodeLength = 7
)

var (
	ErrIDOutOfRange = errors.New("id outside 40-bit bijective domain")
	ErrInvalidCode  = errors.New("invalid base62 code")
	ErrInvalidAlias = errors.New("custom alias must be 3-32 alphanumeric characters, hyphens, or underscores")
	ErrReserved     = errors.New("custom alias is reserved")

	aliasRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{1,30}[a-zA-Z0-9]$`)

	// Reserved paths that cannot be claimed as custom short codes.
	reservedAliases = map[string]struct{}{
		"api": {}, "healthz": {}, "readyz": {}, "metrics": {},
		"static": {}, "assets": {}, "favicon": {}, "robots": {},
		"dashboard": {}, "analytics": {}, "admin": {}, "docs": {},
		"login": {}, "logout": {}, "signup": {}, "status": {},
	}
)

var decodeTable = buildDecodeTable()

func buildDecodeTable() [256]int {
	var t [256]int
	for i := range t {
		t[i] = -1
	}
	for i := 0; i < len(Alphabet); i++ {
		t[Alphabet[i]] = i
	}
	return t
}

// Codec provides deterministic, bijective (collision-free), non-sequential
// Base62 short codes using a 4-round balanced Feistel permutation.
type Codec struct {
	roundKeys [4]uint64
}

// NewCodec derives four round keys from the given secret seed.
func NewCodec(secret uint64) *Codec {
	return &Codec{
		roundKeys: [4]uint64{
			mix64(secret ^ 0xA24BAED4963EE407),
			mix64(secret ^ 0x9FB21C651E98DF25),
			mix64(secret ^ 0xC13FA9A902A6328F),
			mix64(secret ^ 0x91E10DA5C79E7B1D),
		},
	}
}

// EncodeID permutes id via a 4-round Feistel network and returns a fixed-width
// 7-character Base62 code. For distinct IDs in [0, 2^40), outputs are guaranteed unique.
func (c *Codec) EncodeID(id uint64) (string, error) {
	if id > MaxID {
		return "", fmt.Errorf("%w: %d", ErrIDOutOfRange, id)
	}
	permuted := c.feistelEncrypt(id)
	return EncodeFixed(permuted, CodeLength), nil
}

// DecodeID inverts EncodeID and recovers the original database sequence ID.
func (c *Codec) DecodeID(code string) (uint64, error) {
	val, err := Decode(code)
	if err != nil {
		return 0, err
	}
	if val > MaxID {
		return 0, ErrIDOutOfRange
	}
	return c.feistelDecrypt(val), nil
}

// feistelEncrypt runs 4 balanced Feistel rounds over (left: 20 bits, right: 20 bits).
func (c *Codec) feistelEncrypt(val uint64) uint64 {
	left := (val >> HalfBits) & HalfMask
	right := val & HalfMask
	for i := 0; i < 4; i++ {
		next := left ^ roundFunc(right, c.roundKeys[i])
		left, right = right, next
	}
	return (left << HalfBits) | right
}

// feistelDecrypt exactly inverts feistelEncrypt by applying round keys in reverse.
func (c *Codec) feistelDecrypt(val uint64) uint64 {
	left := (val >> HalfBits) & HalfMask
	right := val & HalfMask
	for i := 3; i >= 0; i-- {
		prev := right ^ roundFunc(left, c.roundKeys[i])
		left, right = prev, left
	}
	return (left << HalfBits) | right
}

// roundFunc provides avalanche diffusion inside the 20-bit Feistel half-block.
func roundFunc(r, key uint64) uint64 {
	return mix64(r^key) & HalfMask
}

// mix64 is the SplitMix64 finalizer for strong bit avalanche.
func mix64(z uint64) uint64 {
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB
	return z ^ (z >> 31)
}

// Encode converts an unsigned integer to its minimal Base62 string.
func Encode(n uint64) string {
	if n == 0 {
		return "0"
	}
	var buf [11]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = Alphabet[n%62]
		n /= 62
	}
	return string(buf[i:])
}

// EncodeFixed converts an unsigned integer to a zero-padded Base62 string of width length.
func EncodeFixed(n uint64, length int) string {
	buf := make([]byte, length)
	for i := length - 1; i >= 0; i-- {
		buf[i] = Alphabet[n%62]
		n /= 62
	}
	return string(buf)
}

// Decode converts a Base62 string back to an unsigned integer.
func Decode(s string) (uint64, error) {
	if s == "" {
		return 0, ErrInvalidCode
	}
	var n uint64
	for i := 0; i < len(s); i++ {
		digit := decodeTable[s[i]]
		if digit < 0 {
			return 0, fmt.Errorf("%w: unexpected char %q", ErrInvalidCode, s[i])
		}
		n = n*62 + uint64(digit)
	}
	return n, nil
}

// ValidateCustomAlias checks format rules and reserved system routes.
func ValidateCustomAlias(alias string) error {
	if !aliasRegex.MatchString(alias) {
		return ErrInvalidAlias
	}
	lower := strings.ToLower(alias)
	if _, blocked := reservedAliases[lower]; blocked {
		return ErrReserved
	}
	// Strip potential file extensions like robots.txt or favicon.ico
	if dot := strings.IndexByte(lower, '.'); dot >= 0 {
		return ErrInvalidAlias
	}
	return nil
}
