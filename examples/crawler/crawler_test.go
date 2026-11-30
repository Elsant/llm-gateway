package crawler

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var errNotFound = errors.New("not found")

// fakeWeb is an in-memory Fetcher: url -> links. Each fetch sleeps for
// delay and records how many fetches were in flight at the peak.
type fakeWeb struct {
	pages map[string][]string
	delay time.Duration

	inFlight atomic.Int32
	peak     atomic.Int32

	mu      sync.Mutex
	fetched []string
}

func (w *fakeWeb) Fetch(ctx context.Context, url string) ([]string, error) {
	n := w.inFlight.Add(1)
	defer w.inFlight.Add(-1)
	for {
		p := w.peak.Load()
		if n <= p || w.peak.CompareAndSwap(p, n) {
			break
		}
	}

	w.mu.Lock()
	w.fetched = append(w.fetched, url)
	w.mu.Unlock()

	select {
	case <-time.After(w.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	links, ok := w.pages[url]
	if !ok {
		return nil, errNotFound
	}
	return links, nil
}

func urls(pages []Page) []string {
	out := make([]string, len(pages))
	for i, p := range pages {
		out[i] = p.URL
	}
	return out
}

var site = map[string][]string{
	"/":      {"/a", "/b", "/missing"},
	"/a":     {"/", "/a/1", "/b"}, // links back to / and to a sibling
	"/b":     {"/b/1"},
	"/a/1":   {"/deep"},
	"/b/1":   nil,
	"/deep":  nil,
	"/other": nil, // unreachable
}

func TestCrawl_BreadthFirstEachURLOnce(t *testing.T) {
	w := &fakeWeb{pages: site}
	pages, err := Crawl(context.Background(), w, "/", Options{MaxDepth: 10, Limit: 4})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"/", "/a", "/b", "/missing", "/a/1", "/b/1", "/deep"}
	if got := urls(pages); !slices.Equal(got, want) {
		t.Errorf("pages = %q, want %q", got, want)
	}
	if len(w.fetched) != len(want) {
		t.Errorf("fetched %d times, want %d: %q", len(w.fetched), len(want), w.fetched)
	}
	for _, p := range pages {
		if wantErr := p.URL == "/missing"; (p.Err != nil) != wantErr {
			t.Errorf("%s: err = %v", p.URL, p.Err)
		}
	}
}

func TestCrawl_MaxDepth(t *testing.T) {
	tests := []struct {
		depth int
		want  []string
	}{
		{0, []string{"/"}},
		{1, []string{"/", "/a", "/b", "/missing"}},
		{2, []string{"/", "/a", "/b", "/missing", "/a/1", "/b/1"}},
	}
	for _, tt := range tests {
		pages, err := Crawl(context.Background(), &fakeWeb{pages: site}, "/", Options{MaxDepth: tt.depth, Limit: 2})
		if err != nil {
			t.Fatal(err)
		}
		if got := urls(pages); !slices.Equal(got, tt.want) {
			t.Errorf("depth %d: pages = %q, want %q", tt.depth, got, tt.want)
		}
	}
}

func TestCrawl_LimitCapsParallelism(t *testing.T) {
	// One root linking to 20 pages: level 1 has 20 fetches to schedule.
	pages := map[string][]string{"/": nil}
	for i := range 20 {
		u := "/" + string(rune('a'+i))
		pages["/"] = append(pages["/"], u)
		pages[u] = nil
	}

	for _, limit := range []int{1, 3, 8} {
		w := &fakeWeb{pages: pages, delay: 5 * time.Millisecond}
		if _, err := Crawl(context.Background(), w, "/", Options{MaxDepth: 1, Limit: limit}); err != nil {
			t.Fatal(err)
		}
		if peak := w.peak.Load(); peak != int32(limit) {
			t.Errorf("limit %d: peak in flight = %d, want exactly %d", limit, peak, limit)
		}
	}
}

func TestCrawl_CancelStopsEarly(t *testing.T) {
	pages := map[string][]string{"/": nil}
	for i := range 50 {
		u := "/" + string(rune('A'+i))
		pages["/"] = append(pages["/"], u)
		pages[u] = nil
	}
	w := &fakeWeb{pages: pages, delay: 20 * time.Millisecond}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	start := time.Now()
	got, err := Crawl(ctx, w, "/", Options{MaxDepth: 1, Limit: 2})
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	// 50 pages at 2 in flight and 20ms each would take ~500ms.
	if elapsed > 200*time.Millisecond {
		t.Errorf("crawl took %s after the deadline, want it to stop promptly", elapsed)
	}
	if len(got) == 0 || len(got) > 10 {
		t.Errorf("got %d pages, want the few fetched before the deadline", len(got))
	}
}
