/*
Copyright 2025 The llm-d Authors.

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

package usage

import (
	"bytes"
	"hash/fnv"
	"io"
	"net/http"
	"strings"
	"testing"
)

// hashSink discards the body while hashing it, so a benchmark row can
// prove the forwarded bytes are verbatim past the cap. B/op then measures
// the writer's own buffering, not a recorder retaining the whole body.
type hashSink struct {
	header http.Header
	hash   hash64
	n      int64
}

type hash64 interface {
	io.Writer
	Sum64() uint64
}

func (s *hashSink) Header() http.Header {
	if s.header == nil {
		s.header = http.Header{}
	}
	return s.header
}
func (s *hashSink) Write(p []byte) (int, error) {
	s.n += int64(len(p))
	return s.hash.Write(p)
}
func (s *hashSink) WriteHeader(int) {}
func (s *hashSink) Flush()           {}
func (s *hashSink) ReadFrom(src io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{s}, src)
}

func spillBenchBody(size int) []byte {
	prefix := `{"choices":[],"pad":"`
	suffix := `","usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":0}}}`
	return []byte(prefix + strings.Repeat("a", size-len(prefix)-len(suffix)) + suffix)
}

// BenchmarkUsageSpillHeap prices the non-streaming collect cap: bodies
// past 32MiB must forward verbatim with buffering bounded near the cap,
// while below-cap and at-cap controls keep the rewrite (and its cost).
// Past-cap rows fail unless every byte arrives unchanged and the usage
// observer stays silent; control rows fail unless the rewrite lands.
func BenchmarkUsageSpillHeap(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"control_64KiB", 64 << 10},
		{"control_8MiB", 8 << 20},
		{"control_atcap_32MiB", 32 << 20},
		{"past_cap_64MiB", 64 << 20},
	} {
		body := spillBenchBody(tc.size)
		wantHash := fnv.New64a()
		_, _ = wantHash.Write(body)
		pastCap := tc.size > 32<<20
		for _, via := range []string{"write", "readfrom"} {
			b.Run(tc.name+"_"+via, func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(body)))
				for b.Loop() {
					observed := 0
					sink := &hashSink{hash: fnv.New64a()}
					cached := 7
					writer, finalize := NewResponseWriter(sink, Options{
						CachedTokens: &cached,
						OnUsage:      func(map[string]any) { observed++ },
					}, false)
					if via == "write" {
						for off := 0; off < len(body); off += 32 << 10 {
							end := min(off+32<<10, len(body))
							if _, err := writer.Write(body[off:end]); err != nil {
								b.Fatal(err)
							}
						}
					} else if _, err := writer.(io.ReaderFrom).ReadFrom(struct{ io.Reader }{bytes.NewReader(body)}); err != nil {
						b.Fatal(err)
					}
					if err := finalize(); err != nil {
						b.Fatal(err)
					}
					b.ReportMetric(float64(observed), "observer_calls/op")
					if pastCap {
						// Head: verbatim + silent observer. Base:
						// rewritten + observed. Either is a complete
						// forward; a mix is a defect on both sides.
						verbatim := sink.n == int64(len(body)) && sink.hash.Sum64() == wantHash.Sum64()
						if verbatim != (observed == 0) {
							b.Fatalf("past-cap forward inconsistent: verbatim=%v observer=%d forwarded=%d of %d", verbatim, observed, sink.n, len(body))
						}
					} else if observed != 1 {
						b.Fatalf("control observer called %d times, want 1", observed)
					}
				}
			})
		}
	}
}
