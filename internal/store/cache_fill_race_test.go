package store

import (
	"context"
	"testing"
)

// gateBackend lets a get read the stored object, then holds it until the test
// releases it, so a write can land between a cache miss's GET and its fill.
type gateBackend struct {
	*memoryBackend
	read    chan struct{}
	release chan struct{}
}

func (g *gateBackend) get(ctx context.Context, key string) (*rawObject, error) {
	obj, err := g.memoryBackend.get(ctx, key)
	if g.read != nil {
		close(g.read)
		g.read = nil
		<-g.release
	}
	return obj, err
}

// TestReadFillDoesNotOverwriteNewerWrite: a cache-miss Read that fetched the
// old sidecar and fills after a concurrent WriteConditional cached the new one
// must not put the old one back, or every reader (and the next CAS) sees it.
func TestReadFillDoesNotOverwriteNewerWrite(t *testing.T) {
	for _, name := range []string{"write", "delete", "create"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			gb := &gateBackend{memoryBackend: newMemoryBackend()}
			s := &Store{backend: gb}
			err := s.initCache(16)
			if err != nil {
				t.Fatal(err)
			}
			var oldTag string
			if name != "create" { // create races the negative-cache fill of a miss
				oldTag, err = s.WriteConditional(ctx, "site", "meta.json", `{"v":1}`, "application/json", nil, "")
				if err != nil {
					t.Fatal(err)
				}
				s.cache.Remove("site/meta.json")
			}

			read := make(chan struct{})
			gb.read, gb.release = read, make(chan struct{})
			done := make(chan struct{})
			go func() {
				_, _ = s.Read(ctx, "site", "meta.json")
				close(done)
			}()
			<-read

			var want string
			if name != "delete" {
				want, err = s.WriteConditional(ctx, "site", "meta.json", `{"v":2}`, "application/json", nil, oldTag)
			} else {
				err = s.Delete(ctx, "site", "meta.json")
			}
			if err != nil {
				t.Fatal(err)
			}
			close(gb.release)
			<-done

			got, err := s.Read(ctx, "site", "meta.json")
			if err != nil {
				t.Fatal(err)
			}
			if got.ETag != want {
				t.Fatalf("after a racing %s, Read gives ETag %q (%q), want %q", name, got.ETag, got.Content, want)
			}
		})
	}
}
