/*
Copyright 2026 The llm-d Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tlsprofile

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

var (
	ErrLoadLeaf  = errors.New("tlsprofile: load key pair")
	ErrReadCA    = errors.New("tlsprofile: read CA file")
	ErrNoValidCA = errors.New("tlsprofile: no valid CA certificates")
)

// snapshot detaches the Source from caller-owned mutable state
// before closures capture it: mutating the AllowedURIPrefixes
// slice or the Leaf certificate after construction must not widen
// authorization or swap the presented leaf on a live config.
func (s Source) snapshot() Source {
	s.AllowedURIPrefixes = append([]string(nil), s.AllowedURIPrefixes...)
	if s.Leaf != nil {
		leaf := *s.Leaf
		leaf.Certificate = make([][]byte, len(s.Leaf.Certificate))
		for i, der := range s.Leaf.Certificate {
			leaf.Certificate[i] = append([]byte(nil), der...)
		}
		leaf.OCSPStaple = append([]byte(nil), s.Leaf.OCSPStaple...)
		leaf.SignedCertificateTimestamps = make([][]byte, len(s.Leaf.SignedCertificateTimestamps))
		for i, sct := range s.Leaf.SignedCertificateTimestamps {
			leaf.SignedCertificateTimestamps[i] = append([]byte(nil), sct...)
		}
		s.Leaf = &leaf
	}
	return s
}

func (s Source) minVersion() uint16 {
	if s.MinVersion > tls.VersionTLS12 {
		return s.MinVersion
	}
	return tls.VersionTLS12
}

// fileCache reloads a file when its mtime or size changes, and at
// least once per fileCacheMaxAge even when neither changes: a
// same-size rotation with a preserved mtime (cp -p, restored backup)
// would otherwise serve the stale leaf/CA for the process life, and
// revocation-by-removal would silently never land. The minute bound
// keeps per-handshake callbacks cheap while rotation still lands
// without a restart or a watcher goroutine per listener.
const fileCacheMaxAge = time.Minute

type fileStamp struct {
	size    int64
	modNano int64
}

type fileCache[T any] struct {
	mu     sync.Mutex
	paths  []string
	stamps []fileStamp
	value  T
	load   func() (T, error)
	// loadedAt is when value was loaded; now is the clock, injected
	// by tests. A backwards clock jump reloads rather than trusting
	// a negative age.
	loadedAt time.Time
	now      func() time.Time
	// err is the sentinel every load failure carries, including the
	// stat that precedes load: a missing file must surface with the
	// same error identity as an unreadable or invalid one, or
	// callers matching on the sentinel miss the commonest failure.
	err error
}

func (c *fileCache[T]) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *fileCache[T]) get() (T, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	stamps := make([]fileStamp, len(c.paths))
	for i, p := range c.paths {
		fi, err := os.Stat(p)
		if err != nil {
			var zero T
			if c.err != nil {
				return zero, fmt.Errorf("%w: %w", c.err, err)
			}
			return zero, err
		}
		stamps[i] = fileStamp{size: fi.Size(), modNano: fi.ModTime().UnixNano()}
	}
	if c.stamps != nil {
		changed := false
		for i := range stamps {
			if c.stamps[i] != stamps[i] {
				changed = true
			}
		}
		if !changed {
			if age := c.clock().Sub(c.loadedAt); age >= 0 && age < fileCacheMaxAge {
				return c.value, nil
			}
		}
	}
	v, err := c.load()
	if err != nil {
		// Do not commit the stamps: a failed load (e.g. a half-written
		// rotation) must be retried on the next handshake, not cached
		// as current with the stale value served silently.
		var zero T
		return zero, err
	}
	// Re-stat after load: if a rotation landed while load was
	// reading, v may be a torn mix of two generations (new leaf,
	// old key; partial CA bundle AppendCertsFromPEM still accepts).
	// Serve v for this handshake (load already validated it) but
	// do not cache it as current: the next handshake reloads.
	for i, p := range c.paths {
		fi, err := os.Stat(p)
		if err != nil || (fileStamp{size: fi.Size(), modNano: fi.ModTime().UnixNano()}) != stamps[i] {
			c.stamps = nil
			return v, nil
		}
	}
	c.stamps = stamps
	c.value = v
	c.loadedAt = c.clock()
	return v, nil
}

func (s Source) leafCache() *fileCache[*tls.Certificate] {
	return &fileCache[*tls.Certificate]{
		paths: []string{s.CertFile, s.KeyFile},
		err:   ErrLoadLeaf,
		load: func() (*tls.Certificate, error) {
			cert, err := tls.LoadX509KeyPair(s.CertFile, s.KeyFile)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrLoadLeaf, err)
			}
			return &cert, nil
		},
	}
}

func (s Source) poolCache() *fileCache[*x509.CertPool] {
	return &fileCache[*x509.CertPool]{
		paths: []string{s.CAFile},
		err:   ErrReadCA,
		load: func() (*x509.CertPool, error) {
			pem, err := os.ReadFile(s.CAFile) //#nosec -- operator-configured path, validated by the caller
			if err != nil {
				return nil, fmt.Errorf("%w %s: %w", ErrReadCA, s.CAFile, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("%w in %s", ErrNoValidCA, s.CAFile)
			}
			return pool, nil
		},
	}
}

// ticketKeyRing rotates explicit session ticket keys. Explicit keys
// survive the GetConfigForClient clone (auto-generated keys are
// dropped by Clone), but SetSessionTicketKeys turns off Go's
// automatic daily rotation, so without this ring one key would
// encrypt tickets for the process life. A new key is minted every
// ticketKeyInterval, the previous key is kept one interval so
// tickets issued before rotation still decrypt, and older keys are
// dropped: no key is offered for decryption past two intervals
// (copies already handed to tls.Config are the caller's; dropping
// here does not zero those).
// Rotation is checked per handshake in GetConfigForClient; there is
// no goroutine or lifecycle to own. A rand failure keeps the old
// ring and retries on the next handshake.
const ticketKeyInterval = 24 * time.Hour

type ticketKeyRing struct {
	mu        sync.Mutex
	keys      [][32]byte
	rotatedAt time.Time
	now       func() time.Time
	interval  time.Duration
}

func newTicketKey() ([32]byte, error) {
	var key [32]byte
	_, err := rand.Read(key[:])
	return key, err
}

func newTicketKeyRing() (*ticketKeyRing, error) {
	key, err := newTicketKey()
	if err != nil {
		return nil, fmt.Errorf("tlsprofile: session ticket key: %w", err)
	}
	r := &ticketKeyRing{keys: [][32]byte{key}, now: time.Now, interval: ticketKeyInterval}
	r.rotatedAt = r.now()
	return r, nil
}

// current returns a copy of the ring, rotating first if the current
// key has reached its interval. The first key encrypts new tickets;
// every key decrypts.
func (r *ticketKeyRing) current() [][32]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	age := r.now().Sub(r.rotatedAt)
	if age < 0 || age >= r.interval {
		// A backwards clock jump is treated as due, not as a
		// negative age that postpones rotation. After an idle
		// gap of two intervals or more the old key has already
		// lived past its grace window, so it is dropped rather
		// than kept for a third interval.
		if key, err := newTicketKey(); err == nil {
			if age < 2*r.interval {
				r.keys = [][32]byte{key, r.keys[0]}
			} else {
				r.keys = [][32]byte{key}
			}
			r.rotatedAt = r.now()
		}
	}
	return append([][32]byte(nil), r.keys...)
}
