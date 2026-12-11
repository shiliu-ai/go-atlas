package id

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// ---- UUID ----

// UUID returns a new random UUID v4 string.
func UUID() string {
	// Inline implementation to avoid extra dependency in this file.
	// Uses crypto/rand for security.
	var u [16]byte
	_, _ = rand.Read(u[:])
	u[6] = (u[6] & 0x0f) | 0x40 // version 4
	u[8] = (u[8] & 0x3f) | 0x80 // variant 10
	return formatUUID(u)
}

var (
	uuidv7Mu     sync.Mutex
	uuidv7LastMs int64
	uuidv7Seq    uint16
)

// UUIDv7 returns a time-ordered UUID v7 string per RFC 9562 §5.7.
//
// The 48-bit Unix millisecond timestamp prefix makes generated IDs roughly
// sortable by creation time and B-tree index friendly, while a 12-bit
// per-millisecond monotonic counter (RFC 9562 §6.2 Method 1) keeps IDs generated
// within the same millisecond strictly ordered. Suitable for distributed
// services without any external coordinator.
func UUIDv7() string {
	var u [16]byte
	_, _ = rand.Read(u[:])

	uuidv7Mu.Lock()
	ms := time.Now().UnixMilli()
	if ms <= uuidv7LastMs {
		uuidv7Seq++
		if uuidv7Seq > 0x0fff {
			// Counter exhausted within the same millisecond: advance logical ms.
			uuidv7LastMs++
			uuidv7Seq = 0
		}
		ms = uuidv7LastMs
	} else {
		uuidv7LastMs = ms
		// Seed sequence in the lower half of the 12-bit space (0..2047) so there
		// is headroom for at least 2048 monotonic calls in the same millisecond.
		uuidv7Seq = binary.BigEndian.Uint16(u[6:8]) & 0x07ff
	}
	seq := uuidv7Seq
	uuidv7Mu.Unlock()

	// 48-bit big-endian Unix timestamp in milliseconds.
	u[0] = byte(ms >> 40)
	u[1] = byte(ms >> 32)
	u[2] = byte(ms >> 24)
	u[3] = byte(ms >> 16)
	u[4] = byte(ms >> 8)
	u[5] = byte(ms)

	// 4-bit version (7) + 12-bit monotonic rand_a.
	u[6] = 0x70 | byte((seq>>8)&0x0f)
	u[7] = byte(seq)

	// 2-bit variant (10) + 62-bit rand_b (already filled by crypto/rand).
	u[8] = (u[8] & 0x3f) | 0x80

	return formatUUID(u)
}

func formatUUID(u [16]byte) string {
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// ---- NanoID ----

const defaultAlphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// NanoID generates a URL-friendly unique ID of the given size.
// Default size is 21 (similar to the original nanoid spec).
func NanoID(size ...int) string {
	n := 21
	if len(size) > 0 && size[0] > 0 {
		n = size[0]
	}

	alphabetLen := byte(len(defaultAlphabet))
	// Rejection threshold: largest multiple of alphabetLen that fits in a byte.
	// Values >= threshold are rejected to eliminate modulo bias.
	threshold := 256 - (256 % int(alphabetLen)) // 256 - (256%62) = 252

	id := make([]byte, n)
	buf := make([]byte, n*2) // over-allocate to reduce rand calls
	for filled := 0; filled < n; {
		_, _ = rand.Read(buf)
		for _, b := range buf {
			if int(b) >= threshold {
				continue
			}
			id[filled] = defaultAlphabet[b%alphabetLen]
			filled++
			if filled == n {
				break
			}
		}
	}
	return string(id)
}

// ---- ShortID ----

// ShortID generates a short, roughly time-sortable unique ID.
// Default length is 16. The first 8 characters encode the current timestamp,
// and the remaining characters are random, providing both uniqueness and sortability.
func ShortID(size ...int) string {
	n := 16
	if len(size) > 0 && size[0] > 0 {
		n = size[0]
	}

	base := len(defaultAlphabet) // 62

	// Encode current timestamp (milliseconds) into the first part.
	ts := time.Now().UnixMilli()
	timePartLen := 8
	if n < timePartLen {
		timePartLen = n
	}

	id := make([]byte, n)
	for i := timePartLen - 1; i >= 0; i-- {
		id[i] = defaultAlphabet[ts%int64(base)]
		ts /= int64(base)
	}

	// Fill the rest with crypto/rand random characters (rejection sampling).
	if n > timePartLen {
		threshold := 256 - (256 % base)
		buf := make([]byte, (n-timePartLen)*2)
		for filled := timePartLen; filled < n; {
			_, _ = rand.Read(buf)
			for _, b := range buf {
				if int(b) >= threshold {
					continue
				}
				id[filled] = defaultAlphabet[int(b)%base]
				filled++
				if filled == n {
					break
				}
			}
		}
	}

	return string(id)
}

// ---- Snowflake ----

const (
	epoch        = int64(1704067200000) // 2024-01-01 00:00:00 UTC in ms
	workerBits   = 10
	sequenceBits = 12
	// MaxWorkerID is the largest valid Snowflake worker ID (10-bit field).
	MaxWorkerID = (1 << workerBits) - 1
	maxSequence = (1 << sequenceBits) - 1
	timeShift   = workerBits + sequenceBits
	workerShift = sequenceBits
)

// Snowflake generates unique 64-bit IDs based on Twitter's Snowflake algorithm.
type Snowflake struct {
	mu       sync.Mutex
	workerID int64
	sequence int64
	lastTime int64
}

// NewSnowflake creates a Snowflake generator.
// workerID must be between 0 and 1023.
func NewSnowflake(workerID int64) (*Snowflake, error) {
	if workerID < 0 || workerID > MaxWorkerID {
		return nil, fmt.Errorf("id: workerID must be between 0 and %d", MaxWorkerID)
	}
	return &Snowflake{workerID: workerID}, nil
}

// Generate returns a new unique snowflake ID.
func (s *Snowflake) Generate() (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UnixMilli() - epoch

	if now < s.lastTime {
		return 0, fmt.Errorf("id: clock moved backwards, refusing to generate")
	}

	if now == s.lastTime {
		s.sequence = (s.sequence + 1) & maxSequence
		if s.sequence == 0 {
			// Wait for next millisecond.
			for now <= s.lastTime {
				now = time.Now().UnixMilli() - epoch
			}
		}
	} else {
		s.sequence = 0
	}

	s.lastTime = now

	id := (now << timeShift) | (s.workerID << workerShift) | s.sequence
	return id, nil
}

// MustGenerate returns a new unique snowflake ID or panics.
func (s *Snowflake) MustGenerate() int64 {
	id, err := s.Generate()
	if err != nil {
		panic(err)
	}
	return id
}

// ---- NumericID ----

const numericEpoch = int64(1577836800000) // 2020-01-01 00:00:00 UTC in ms

var numericSequence uint64

func numericNextSeq() int64 {
	for {
		old := atomic.LoadUint64(&numericSequence)
		next := old + 1
		if next >= 10000 {
			next = 1
		}
		if atomic.CompareAndSwapUint64(&numericSequence, old, next) {
			return int64(next)
		}
	}
}

// NumericID generates a 16-digit int64 ID composed of milliseconds since
// 2020-01-01 and an in-process 4-digit sequence counter.
//
// WARNING: Single-process only — because there is no worker ID, multiple
// service replicas WILL collide under concurrent traffic, and >9999 calls in
// one millisecond wrap around. For distributed services, prefer UUIDv7() or
// pillar/snowflake instead.
func NumericID() int64 {
	ts := time.Now().UnixMilli() - numericEpoch
	return ts*10000 + numericNextSeq()
}
