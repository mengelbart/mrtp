package moq

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mengelbart/mrtp/v2"
)

func obj(g, id uint64, size int) Object {
	return Object{Group: g, ID: id, Payload: make([]byte, size)}
}

func next(t *testing.T, c *Cache, cur *Cursor) Object {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	o, err := c.Next(ctx, cur)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	return o
}

func wantObj(t *testing.T, o Object, g, id uint64) {
	t.Helper()
	if o.Group != g || o.ID != id {
		t.Fatalf("got object %v/%v, want %v/%v", o.Group, o.ID, g, id)
	}
}

func TestCacheStartsAtNewestGroup(t *testing.T) {
	c := NewCache(CacheConfig{})
	c.Append(obj(0, 0, 1))
	c.Append(obj(1, 0, 1))
	c.Append(obj(1, 1, 1))
	cur := c.Start()
	wantObj(t, next(t, c, &cur), 1, 0)
	wantObj(t, next(t, c, &cur), 1, 1)
}

func TestCacheReadsAcrossGroups(t *testing.T) {
	c := NewCache(CacheConfig{})
	cur := c.Start()
	c.Append(obj(0, 0, 1))
	c.Append(obj(0, 1, 1))
	c.Append(obj(1, 0, 1))
	wantObj(t, next(t, c, &cur), 0, 0)
	wantObj(t, next(t, c, &cur), 0, 1)
	wantObj(t, next(t, c, &cur), 1, 0)
}

func TestCacheWaitsForObjects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewCache(CacheConfig{})
		cur := c.Start()
		got := make(chan Object)
		go func() {
			o, _ := c.Next(t.Context(), &cur)
			got <- o
		}()
		synctest.Wait()
		c.Append(obj(3, 0, 1))
		wantObj(t, <-got, 3, 0)
	})
}

func TestCacheEvictedCursorMovesOn(t *testing.T) {
	c := NewCache(CacheConfig{MaxGroups: 2})
	cur := c.Start()
	c.Append(obj(0, 0, 1))
	wantObj(t, next(t, c, &cur), 0, 0)
	c.Append(obj(1, 0, 1))
	c.Append(obj(2, 0, 1))
	// Group 0 is evicted, and the cursor goes to the oldest kept group.
	wantObj(t, next(t, c, &cur), 1, 0)
	// Objects of evicted groups are ignored.
	c.Append(obj(0, 1, 1))
	wantObj(t, next(t, c, &cur), 2, 0)
}

func TestCacheMaxBytes(t *testing.T) {
	c := NewCache(CacheConfig{MaxGroups: 4, MaxBytes: 10})
	c.Append(obj(0, 0, 6))
	c.Append(obj(1, 0, 6))
	if latest, _ := c.Latest(); latest != 1 {
		t.Fatalf("latest group %v, want 1", latest)
	}
	cur := Cursor{}
	wantObj(t, next(t, c, &cur), 1, 0)

	// A group larger than the cap is dropped, and so are its later objects.
	c.Append(obj(1, 1, 6))
	if _, ok := c.Latest(); ok {
		t.Fatal("oversized group kept")
	}
	c.Append(obj(1, 2, 1))
	if _, ok := c.Latest(); ok {
		t.Fatal("object of dropped group kept")
	}
	c.Append(obj(2, 0, 1))
	if cur := c.Start(); cur.Group() != 2 {
		t.Fatalf("start group %v, want 2", cur.Group())
	}
}

func TestCacheSkip(t *testing.T) {
	c := NewCache(CacheConfig{})
	c.Append(obj(0, 0, 1))
	c.Append(obj(0, 1, 1))
	cur := c.Start()
	wantObj(t, next(t, c, &cur), 0, 0)
	if c.Skip(&cur) {
		t.Fatal("Skip reported a group that does not exist yet")
	}
	c.Append(obj(0, 2, 1))
	c.Append(obj(1, 0, 1))
	wantObj(t, next(t, c, &cur), 1, 0)
}

func TestCacheClose(t *testing.T) {
	c := NewCache(CacheConfig{})
	c.Append(obj(0, 0, 1))
	cur := c.Start()
	c.Close()
	wantObj(t, next(t, c, &cur), 0, 0)
	if _, err := c.Next(context.Background(), &cur); !errors.Is(err, ErrTrackEnded) {
		t.Fatalf("Next after close: %v, want ErrTrackEnded", err)
	}
}

func TestFrameRoundTrip(t *testing.T) {
	sent := time.UnixMicro(1_700_000_000_123_456)
	in := mrtp.EncodedFrame{Data: []byte("frame"), PTS: 40 * time.Millisecond, Duration: 20 * time.Millisecond, Keyframe: true}
	h, err := parseFrame(appendFrame(nil, &in, sent))
	if err != nil {
		t.Fatal(err)
	}
	if !h.keyframe || h.pts != in.PTS || h.duration != in.Duration || !h.sent.Equal(sent) || string(h.data) != string(in.Data) {
		t.Fatalf("round trip mismatch: %+v", h)
	}
	if _, err := parseFrame([]byte{0, 0x80}); err == nil {
		t.Fatal("truncated header parsed")
	}
}
