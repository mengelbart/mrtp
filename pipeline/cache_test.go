package pipeline

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mengelbart/mrtp"
)

// item is a cached value that records the ids the cache stamped on it.
type item struct {
	size          int
	key           bool
	group, object uint64
}

type itemPolicy struct{}

func (itemPolicy) StartsGroup(i *item) bool { return i.key }
func (itemPolicy) Size(i *item) int         { return i.size }

type stampPolicy struct{ itemPolicy }

func (stampPolicy) Stamp(i *item, group, object uint64) { i.group, i.object = group, object }

func newItemPool() *Pool[item] {
	return NewPool(func() *item { return &item{} }, func(i *item) { *i = item{} })
}

type cacheEnv struct {
	t     *testing.T
	pool  *Pool[item]
	cache *Cache[item]
}

func newCacheEnv(t *testing.T, cfg CacheConfig, p CachePolicy[item]) *cacheEnv {
	t.Helper()
	e := &cacheEnv{t: t, pool: newItemPool(), cache: NewCache(cfg, p)}
	t.Cleanup(func() {
		_ = e.cache.Close()
		if n := e.pool.Outstanding(); n != 0 {
			t.Errorf("%v packets outstanding after Close", n)
		}
	})
	return e
}

func (e *cacheEnv) packet(size int, key bool) mrtp.Packet[item] {
	p := e.pool.Get()
	*p.Value() = item{size: size, key: key}
	return p
}

// write writes a packet that starts a group if key is set.
func (e *cacheEnv) write(size int, key bool) {
	e.t.Helper()
	if err := e.cache.Write(e.packet(size, key)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *cacheEnv) append(group uint64, size int) {
	e.cache.Append(group, e.packet(size, false))
}

func nextEntry(t *testing.T, cur *CacheCursor[item]) (*item, CacheEntry) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	p, ent, err := cur.Next(ctx)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	v := *p.Value()
	p.Release()
	return &v, ent
}

func wantEntry(t *testing.T, cur *CacheCursor[item], g, obj uint64) *item {
	t.Helper()
	v, ent := nextEntry(t, cur)
	if ent.Group != g || ent.Object != obj {
		t.Fatalf("got object %v/%v, want %v/%v", ent.Group, ent.Object, g, obj)
	}
	return v
}

func TestCacheStartsAtNewestGroup(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{}, itemPolicy{})
	e.append(0, 1)
	e.append(1, 1)
	e.append(1, 1)
	cur := e.cache.Cursor()
	wantEntry(t, cur, 1, 0)
	wantEntry(t, cur, 1, 1)
}

func TestCacheCursorFresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newCacheEnv(t, CacheConfig{}, itemPolicy{})
		if g := e.cache.CursorFresh(time.Second).Group(); g != 0 {
			t.Fatalf("empty cache: group %v, want 0", g)
		}
		e.write(1, true)
		time.Sleep(time.Second)
		e.write(1, false)
		if g := e.cache.CursorFresh(time.Second).Group(); g != 0 {
			t.Fatalf("fresh group: group %v, want 0", g)
		}
		time.Sleep(time.Millisecond)
		if g := e.cache.CursorFresh(time.Second).Group(); g != 1 {
			t.Fatalf("stale group: group %v, want 1", g)
		}
	})
}

func TestCacheReadsAcrossGroups(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{}, itemPolicy{})
	cur := e.cache.Cursor()
	e.append(0, 1)
	e.append(0, 1)
	e.append(1, 1)
	wantEntry(t, cur, 0, 0)
	wantEntry(t, cur, 0, 1)
	wantEntry(t, cur, 1, 0)
}

func TestCacheWaitsForPackets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newCacheEnv(t, CacheConfig{}, itemPolicy{})
		cur := e.cache.Cursor()
		got := make(chan CacheEntry)
		go func() {
			p, ent, _ := cur.Next(t.Context())
			p.Release()
			got <- ent
		}()
		synctest.Wait()
		e.append(3, 1)
		if ent := <-got; ent.Group != 3 || ent.Object != 0 {
			t.Fatalf("got %v/%v, want 3/0", ent.Group, ent.Object)
		}
	})
}

func TestCacheEvictedCursorMovesOn(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{MaxGroups: 2}, itemPolicy{})
	cur := e.cache.Cursor()
	e.append(0, 1)
	wantEntry(t, cur, 0, 0)
	e.append(1, 1)
	e.append(2, 1)
	// Group 0 is evicted, and the cursor goes to the oldest kept group.
	wantEntry(t, cur, 1, 0)
	// Packets of evicted groups are ignored.
	e.append(0, 1)
	wantEntry(t, cur, 2, 0)
	if n := e.pool.Outstanding(); n != 2 {
		t.Fatalf("%v packets outstanding, want the 2 cached", n)
	}
}

func TestCacheMaxBytes(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{MaxGroups: 4, MaxBytes: 10}, itemPolicy{})
	e.append(0, 6)
	e.append(1, 6)
	if latest, _ := e.cache.Latest(); latest != 1 {
		t.Fatalf("latest group %v, want 1", latest)
	}
	cur := e.cache.CursorAt(0)
	wantEntry(t, cur, 1, 0)
	slow := e.cache.CursorAt(1)
	wantEntry(t, slow, 1, 0)
	unread := e.cache.CursorAt(1)

	// A group larger than the cap loses its oldest packets and keeps the
	// new ones.
	e.append(1, 6)
	e.append(1, 3)
	if latest, _ := e.cache.Latest(); latest != 1 {
		t.Fatalf("latest group %v, want the trimmed group 1", latest)
	}
	wantEntry(t, cur, 1, 1)
	wantEntry(t, cur, 1, 2)
	e.append(1, 4)
	// A reader behind the trimmed start skips to the oldest kept packet.
	wantEntry(t, slow, 1, 2)
	wantEntry(t, slow, 1, 3)
	wantEntry(t, cur, 1, 3)

	// New readers and readers that read nothing of the group wait for the
	// next one.
	if g := e.cache.Cursor().Group(); g != 2 {
		t.Fatalf("start group %v, want 2", g)
	}
	if p, _, _, err := unread.Poll(); p != nil || err != nil {
		t.Fatalf("Poll at the trimmed group = %v, %v, want nothing", p, err)
	}
	e.append(2, 1)
	wantEntry(t, unread, 2, 0)
	if n := e.pool.Outstanding(); n != 3 {
		t.Fatalf("%v packets outstanding, want 3", n)
	}
}

func TestCacheWritesAfterTrimmedGroup(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{MaxBytes: 4}, itemPolicy{})
	e.write(2, true)
	for range 4 {
		e.write(2, false)
	}
	cur := e.cache.CursorAt(0)
	if p, _, _, err := cur.Poll(); p != nil || err != nil {
		t.Fatalf("Poll at the trimmed group = %v, %v, want nothing", p, err)
	}
	e.write(2, true)
	wantEntry(t, cur, 1, 0)
}

func TestCacheSkip(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{}, itemPolicy{})
	e.append(0, 1)
	e.append(0, 1)
	cur := e.cache.Cursor()
	wantEntry(t, cur, 0, 0)
	if cur.Skip() {
		t.Fatal("Skip reported a group that does not exist yet")
	}
	e.append(0, 1)
	e.append(1, 1)
	wantEntry(t, cur, 1, 0)
}

func TestCacheEndOfStream(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{}, itemPolicy{})
	e.append(0, 1)
	cur := e.cache.Cursor()
	_ = e.cache.EndOfStream()
	_ = e.cache.EndOfStream()
	wantEntry(t, cur, 0, 0)
	if _, err := cur.Pull(context.Background()); err != io.EOF {
		t.Fatalf("Pull after end: %v, want io.EOF", err)
	}
	e.append(1, 1)
	if n := e.pool.Outstanding(); n != 1 {
		t.Fatalf("%v packets outstanding after a late append, want 1", n)
	}
}

func TestCacheCloseReleasesPackets(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{}, itemPolicy{})
	e.append(0, 1)
	e.append(1, 1)
	cur := e.cache.Cursor()
	_ = e.cache.Close()
	_ = e.cache.Close()
	if n := e.pool.Outstanding(); n != 0 {
		t.Fatalf("%v packets outstanding after Close, want 0", n)
	}
	if _, err := cur.Pull(context.Background()); err != io.EOF {
		t.Fatalf("Pull after Close: %v, want io.EOF", err)
	}
	if err := cur.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCacheWriteNumbersGroups(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{MaxGroups: 4}, stampPolicy{})
	e.write(1, false)
	e.write(1, false)
	e.write(1, true)
	e.write(1, false)
	cur := e.cache.CursorAt(0)
	for _, want := range [][2]uint64{{0, 0}, {0, 1}, {1, 0}, {1, 1}} {
		v := wantEntry(t, cur, want[0], want[1])
		if v.group != want[0] || v.object != want[1] {
			t.Fatalf("stamped %v/%v, want %v/%v", v.group, v.object, want[0], want[1])
		}
	}
	// A write after an Append continues after the newest group.
	e.append(7, 1)
	e.write(1, true)
	if g, _ := e.cache.Latest(); g != 8 {
		t.Fatalf("latest group %v, want 8", g)
	}
}

func TestCacheStoresArrival(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{}, itemPolicy{})
	before := time.Now()
	e.write(1, false)
	_, ent := nextEntry(t, e.cache.Cursor())
	if ent.Arrival.Before(before) || ent.Arrival.After(time.Now()) {
		t.Fatalf("arrival %v outside the write", ent.Arrival)
	}
}

func TestCacheFormatsPerGroup(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{MaxGroups: 4}, itemPolicy{})
	if err := e.cache.Negotiate(rawFormat); err != nil {
		t.Fatal(err)
	}
	e.write(1, false)
	e.write(1, false)
	// The format change starts group 1 although the packet is no keyframe.
	if err := e.cache.Negotiate(encodedFormat); err != nil {
		t.Fatal(err)
	}
	e.write(1, false)
	e.write(1, false)

	cur := e.cache.CursorAt(0)
	if f := cur.Format(); f != rawFormat {
		t.Fatalf("format %v, want %v", f, rawFormat)
	}
	wantEntry(t, cur, 0, 0)
	wantEntry(t, cur, 0, 1)
	for range 2 {
		_, err := cur.Pull(context.Background())
		var fc *FormatChangeError
		if !errors.Is(err, ErrFormatChanged) || !errors.As(err, &fc) || fc.Group != 1 || fc.Format != encodedFormat {
			t.Fatalf("Pull at the new format: %v", err)
		}
	}
	if g := cur.Group(); g != 1 {
		t.Fatalf("cursor at group %v, want 1", g)
	}

	next := e.cache.CursorAt(1)
	if f := next.Format(); f != encodedFormat {
		t.Fatalf("format %v, want %v", f, encodedFormat)
	}
	wantEntry(t, next, 1, 0)
	wantEntry(t, next, 1, 1)

	// A cursor for a group that is not there yet has the current format.
	if f := e.cache.CursorAt(9).Format(); f != encodedFormat {
		t.Fatalf("format %v, want %v", f, encodedFormat)
	}
}

type recorder struct {
	got []mrtp.ControlEvent
	err error
}

func (r *recorder) Control(e mrtp.ControlEvent) error {
	r.got = append(r.got, e)
	return r.err
}

func TestCacheCursorControl(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{}, itemPolicy{})
	cur := e.cache.Cursor()
	if err := cur.Control(mrtp.KeyFrameRequest{}); !errors.Is(err, mrtp.ErrUnsupportedControl) {
		t.Fatalf("Control without upstream: %v", err)
	}
	up := &recorder{}
	e.cache.LinkControl(up)
	if err := cur.Control(mrtp.KeyFrameRequest{}); err != nil || len(up.got) != 1 {
		t.Fatalf("Control to upstream: %v, %v events", err, len(up.got))
	}
	h := &recorder{}
	e.cache.HandleControl(h)
	if err := cur.Control(mrtp.KeyFrameRequest{}); err != nil || len(h.got) != 1 || len(up.got) != 1 {
		t.Fatalf("Control to handler: %v, %v/%v events", err, len(h.got), len(up.got))
	}
}

func TestCacheConcurrentCursors(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{MaxGroups: 3}, itemPolicy{})
	var wg sync.WaitGroup
	for range 4 {
		cur := e.cache.Cursor()
		wg.Go(func() {
			for {
				p, err := cur.Pull(context.Background())
				if err != nil {
					return
				}
				p.Release()
			}
		})
	}
	for i := range 500 {
		e.write(1, i%5 == 0)
	}
	_ = e.cache.Close()
	wg.Wait()
}

func TestCachePullReturnsContextCause(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{}, itemPolicy{})
	cause := errors.New("stop")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	if _, err := e.cache.Cursor().Pull(ctx); err != cause {
		t.Fatalf("Pull: %v, want %v", err, cause)
	}
}

func TestCacheOnGroup(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{}, itemPolicy{})
	var got []uint64
	e.cache.OnGroup(func(g uint64) {
		// The cache's lock is not held.
		e.cache.Latest()
		got = append(got, g)
	})
	e.write(1, true)
	e.write(1, false)
	e.write(1, true)
	e.append(2, 1)
	e.append(2, 1)
	e.append(1, 1)
	e.append(4, 1)
	want := []uint64{0, 1, 2, 4}
	if len(got) != len(want) {
		t.Fatalf("OnGroup groups = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("OnGroup groups = %v, want %v", got, want)
		}
	}
}

func TestCacheOnOversize(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{MaxGroups: 4, MaxBytes: 10}, itemPolicy{})
	var got []uint64
	e.cache.OnOversize(func(g uint64) {
		// The cache's lock is not held.
		e.cache.Latest()
		got = append(got, g)
	})
	e.write(6, true)
	e.write(1, true)
	e.write(4, false)
	e.write(6, false)
	e.write(1, false)
	e.write(1, true)
	// Group 0 is reported while it is the newest, group 1 once it holds more
	// than 5 bytes, also after it was trimmed.
	want := []uint64{0, 1, 1}
	if len(got) != len(want) {
		t.Fatalf("OnOversize groups = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("OnOversize groups = %v, want %v", got, want)
		}
	}
}

func TestCacheUpstreams(t *testing.T) {
	e := newCacheEnv(t, CacheConfig{}, itemPolicy{})
	if len(e.cache.Upstreams()) != 0 {
		t.Fatal("new cache has upstreams")
	}
	var up mrtp.Controllable = &fakeControl{}
	e.cache.LinkControl(up)
	if ups := e.cache.Upstreams(); len(ups) != 1 || ups[0] != up {
		t.Fatalf("Upstreams = %v", ups)
	}
}

type fakeControl struct{}

func (*fakeControl) Control(e mrtp.ControlEvent) error { return mrtp.UnsupportedControl(e) }
